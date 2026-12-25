package server

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kasidit-wansudon/llm-gateway/internal/quota"
	"github.com/kasidit-wansudon/llm-gateway/internal/store"
	"github.com/kasidit-wansudon/llm-gateway/internal/usd"
)

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) error {
	keys, err := s.store.Keys(r.Context())
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, map[string]any{"data": keys})
	return nil
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Name          string      `json:"name"`
		Team          string      `json:"team"`
		AllowedModels []string    `json:"allowed_models"`
		RPM           *int        `json:"rate_limit_rpm"`
		TPM           *int        `json:"rate_limit_tpm"`
		MonthlyBudget *usd.Amount `json:"monthly_budget"`
		ExpiresAt     *time.Time  `json:"expires_at"`
	}
	if err := readJSON(w, r, &in); err != nil {
		return err
	}
	now := s.now().UTC()
	key := &store.Key{Name: strings.TrimSpace(in.Name), Team: in.Team, AllowedModels: in.AllowedModels,
		RPM: 60, TPM: 100_000, MonthlyBudget: in.MonthlyBudget, CreatedAt: now, ExpiresAt: in.ExpiresAt}
	if in.RPM != nil {
		key.RPM = *in.RPM
	}
	if in.TPM != nil {
		key.TPM = *in.TPM
	}
	switch {
	case key.Name == "":
		return invalid("name", "name is missing")
	case key.RPM < 0 || key.TPM < 0:
		return invalid("rate_limit_rpm", "limits cannot be negative; 0 means unlimited")
	case key.ExpiresAt != nil && !key.ExpiresAt.After(now):
		return invalid("expires_at", "expires_at is in the past")
	}
	for _, model := range key.AllowedModels {
		if _, ok := s.routes[model]; !ok {
			return invalid("allowed_models", fmt.Sprintf("there is no route for model %q", model))
		}
	}
	secret, err := s.store.CreateKey(r.Context(), key)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	reply(w, http.StatusCreated, struct {
		Secret string `json:"key"` // shown this one time
		*store.Key
	}{secret, key})
	return nil
}

func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	if err := s.store.RevokeKey(r.Context(), id, s.now()); errors.Is(err, store.ErrNotFound) {
		return notFound()
	} else if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// usage answers for one calendar month, the current one unless ?month=2026-04.
func (s *Server) usage(w http.ResponseWriter, r *http.Request) error {
	var id int64
	if r.PathValue("id") != "" {
		var err error
		if id, err = pathID(r); err != nil {
			return err
		}
	}
	from := quota.MonthStart(s.now())
	if m := r.URL.Query().Get("month"); m != "" {
		var err error
		if from, err = time.Parse("2006-01", m); err != nil {
			return invalid("month", "month must look like 2026-04")
		}
	}
	rows, err := s.store.UsageBetween(r.Context(), id, from, from.AddDate(0, 1, 0))
	if err != nil {
		return err
	}
	reply(w, http.StatusOK, map[string]any{"month": from.Format("2006-01"), "data": rows})
	return nil
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return 0, notFound()
	}
	return id, nil
}

func notFound() *apiError {
	return &apiError{status: http.StatusNotFound, kind: "invalid_request_error", code: "key_not_found", message: "there is no such key"}
}
