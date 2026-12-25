// Package server is the HTTP side of the gateway: the OpenAI-compatible API for
// holders of a virtual key and the admin API for the operator.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kasidit-wansudon/llm-gateway/internal/config"
	"github.com/kasidit-wansudon/llm-gateway/internal/llm"
	"github.com/kasidit-wansudon/llm-gateway/internal/quota"
	"github.com/kasidit-wansudon/llm-gateway/internal/store"
)

const maxBody = 20 << 20

type route struct {
	config.Route
	provider llm.Provider
	timeout  time.Duration
}

type Server struct {
	store      *store.Store
	limiter    *quota.Limiter
	cache      *cache // nil: off
	models     []string
	routes     map[string]route
	adminToken [sha256.Size]byte
	now        func() time.Time
	log        *slog.Logger
	mux        *http.ServeMux
}

func New(c *config.Config, st *store.Store, log *slog.Logger, now func() time.Time) *Server {
	s := &Server{
		store: st, limiter: quota.New(st.Spent, now), routes: map[string]route{},
		adminToken: sha256.Sum256([]byte(c.Server.AdminToken)), now: now, log: log, mux: http.NewServeMux(),
	}
	if c.Cache.Enabled {
		s.cache = newCache(c.Cache.Entries, time.Duration(c.Cache.TTL)*time.Second, now)
	}
	providers := map[string]llm.Provider{}
	for name, p := range c.Providers {
		switch p.Type {
		case "openai":
			providers[name] = llm.NewOpenAI(p.BaseURL, p.APIKey, p.MaxTokensParam, p.StreamIdleTimeout)
		case "anthropic":
			providers[name] = llm.NewAnthropic(p.BaseURL, p.APIKey, p.StreamIdleTimeout)
		case "fake":
			providers[name] = llm.Fake{Delay: 40 * time.Millisecond}
		}
	}
	for _, r := range c.Routing {
		s.models = append(s.models, r.Model)
		s.routes[r.Model] = route{r, providers[r.Provider], c.Providers[r.Provider].Timeout}
	}

	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	s.mux.HandleFunc("POST /v1/chat/completions", s.client(s.chat))
	s.mux.HandleFunc("POST /v1/embeddings", s.client(s.embeddings))
	s.mux.HandleFunc("GET /v1/models", s.client(s.listModels))
	s.mux.HandleFunc("GET /admin/keys", s.admin(s.listKeys))
	s.mux.HandleFunc("POST /admin/keys", s.admin(s.createKey))
	s.mux.HandleFunc("DELETE /admin/keys/{id}", s.admin(s.revokeKey))
	s.mux.HandleFunc("GET /admin/usage", s.admin(s.usage))
	s.mux.HandleFunc("GET /admin/usage/{id}", s.admin(s.usage))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// apiError is written in the format of the OpenAI API, so that its SDKs raise
// their usual exceptions.
type apiError struct {
	status     int
	kind       string // error.type
	code       string
	message    string
	param      string
	retryAfter string
}

func (e *apiError) Error() string { return e.message }

func invalid(param, message string) *apiError {
	return &apiError{status: http.StatusBadRequest, kind: "invalid_request_error", code: "invalid_request", message: message, param: param}
}

func (e *apiError) body() map[string]any {
	var param any
	if e.param != "" {
		param = e.param
	}
	return map[string]any{"error": map[string]any{"message": e.message, "type": e.kind, "param": param, "code": e.code}}
}

func reply(w http.ResponseWriter, status int, body any) {
	// net/http clears it again before the next request on the connection.
	http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	var e *apiError
	if !errors.As(err, &e) {
		s.log.Error("internal error", "err", err)
		e = &apiError{status: http.StatusInternalServerError, kind: "server_error", code: "internal_error", message: "internal error of the gateway"}
	}
	if e.retryAfter != "" {
		w.Header().Set("Retry-After", e.retryAfter)
	}
	reply(w, e.status, e.body())
}

func bearer(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func (s *Server) admin(next func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		given := sha256.Sum256([]byte(bearer(r)))
		if subtle.ConstantTimeCompare(given[:], s.adminToken[:]) != 1 {
			s.fail(w, &apiError{status: http.StatusUnauthorized, kind: "invalid_request_error", code: "invalid_admin_token", message: "this needs the admin token"})
			return
		}
		if err := next(w, r); err != nil {
			s.fail(w, err)
		}
	}
}

func (s *Server) client(next func(http.ResponseWriter, *http.Request, *store.Key) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := s.authenticate(r.Context(), bearer(r))
		if err == nil {
			err = next(w, r, key)
		}
		if err != nil {
			s.fail(w, err)
		}
	}
}

func (s *Server) authenticate(ctx context.Context, secret string) (*store.Key, error) {
	key, err := s.store.KeyBySecret(ctx, secret)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if err != nil || !key.Usable(s.now()) {
		// Whether a key is unknown, revoked or expired is the operator's business.
		return nil, &apiError{status: http.StatusUnauthorized, kind: "invalid_request_error", code: "invalid_api_key", message: "this virtual key is not valid"}
	}
	return key, nil
}

func readJSON(w http.ResponseWriter, r *http.Request, into any) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields() // for keys: a misspelt "monthly_budget" must not become "no budget"
	err := dec.Decode(into)
	if err == nil {
		// Read to the very end. Before that net/http does not watch the
		// connection, and a client that leaves would go unnoticed.
		if err = dec.Decode(new(json.RawMessage)); err == nil {
			err = errors.New("something follows after the object")
		} else if err == io.EOF {
			err = nil
		}
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return &apiError{status: http.StatusRequestEntityTooLarge, kind: "invalid_request_error", code: "request_too_large", message: "the request body is larger than 20 MiB"}
	}
	if err != nil {
		return invalid("", "the body is not the expected JSON: "+err.Error())
	}
	return nil
}
