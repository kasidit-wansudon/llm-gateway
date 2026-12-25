package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kasidit-wansudon/llm-gateway/internal/llm"
	"github.com/kasidit-wansudon/llm-gateway/internal/quota"
	"github.com/kasidit-wansudon/llm-gateway/internal/store"
	"github.com/kasidit-wansudon/llm-gateway/internal/usd"
)

const statusClientGone = 499 // only in the log, as nginx does it

// call is one request on its way through the gateway.
type call struct {
	key   *store.Key
	route route
	req   llm.Request

	promptEstimate int
	maxOutput      int // all answers together
	start          time.Time
	reservation    *quota.Reservation
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request, key *store.Key) error {
	c, stream, err := s.prepare(w, r, key, true)
	if err != nil {
		return err
	}
	if d, ok := c.route.provider.(llm.Dropper); ok {
		if names := d.Dropped(c.req); len(names) > 0 {
			w.Header().Set("X-Gateway-Dropped-Params", strings.Join(names, ", "))
		}
	}
	if stream {
		return s.stream(w, r, c)
	}
	// Providers sample; only a client that asks for temperature 0 expects the
	// same answer twice.
	var temperature *float64 // Python clients write 0.0
	json.Unmarshal(c.req.Params["temperature"], &temperature)
	repeatable := temperature != nil && *temperature == 0
	return s.complete(w, r, c, "chat", repeatable, c.route.provider.Complete)
}

func (s *Server) embeddings(w http.ResponseWriter, r *http.Request, key *store.Key) error {
	c, _, err := s.prepare(w, r, key, false)
	if err != nil {
		return err
	}
	embedder, ok := c.route.provider.(llm.Embedder)
	if !ok {
		return invalid("model", fmt.Sprintf("model %q has no embeddings", c.route.Model))
	}
	return s.complete(w, r, c, "embeddings", true, embedder.Embed)
}

// prepare reads the request and works out the most it can use.
func (s *Server) prepare(w http.ResponseWriter, r *http.Request, key *store.Key, chat bool) (c *call, stream bool, err error) {
	c = &call{key: key, start: s.now()}
	if err := readJSON(w, r, &c.req.Params); err != nil {
		return nil, false, err
	}
	var (
		model               string
		wantsStream         bool
		maxTokens, maxCompl *int
		n                   *int
		streamOptions       struct {
			IncludeUsage bool `json:"include_usage"`
		}
	)
	// Read by exact name. Decoding into a struct would also accept "MAX_TOKENS",
	// which the provider ignores, and reserve for a limit that is not in force.
	for name, into := range map[string]any{
		"model": &model, "stream": &wantsStream, "stream_options": &streamOptions,
		"max_tokens": &maxTokens, "max_completion_tokens": &maxCompl, "n": &n,
	} {
		if raw, ok := c.req.Params[name]; ok && json.Unmarshal(raw, into) != nil {
			return nil, false, invalid(name, name+" has the wrong type")
		}
	}

	var known bool
	c.route, known = s.routes[model]
	if !known || !key.Allows(model) {
		return nil, false, &apiError{status: http.StatusNotFound, kind: "invalid_request_error", code: "model_not_found", param: "model",
			message: fmt.Sprintf("model %q does not exist here or this key may not use it", model)}
	}
	if key.MonthlyBudget != nil && c.route.Price == nil {
		return nil, false, &apiError{status: http.StatusForbidden, kind: "invalid_request_error", code: "model_without_price", param: "model",
			message: fmt.Sprintf("model %q has no price in the gateway, so a key with a budget cannot use it", model)}
	}
	c.req.Model, c.req.IncludeUsage = c.route.UpstreamModel, streamOptions.IncludeUsage

	if !chat {
		input := c.req.Params["input"]
		if len(input) == 0 {
			return nil, false, invalid("input", "input is missing")
		}
		c.promptEstimate = llm.EstimateTokens(input)
		return c, false, nil
	}
	messages := c.req.Params["messages"]
	if len(messages) == 0 || messages[0] != '[' || string(messages) == "[]" {
		return nil, false, invalid("messages", "messages must be a list with at least one message")
	}
	// The bounds matter: a negative or overflowing value would lower the
	// reservation instead of raising it.
	perAnswer, answers := c.route.DefaultMaxTokens, 1
	for name, v := range map[string]*int{"max_tokens": maxTokens, "max_completion_tokens": maxCompl} {
		if v != nil {
			if *v < 1 || *v > 10_000_000 {
				return nil, false, invalid(name, name+" is out of range")
			}
			perAnswer = *v
		}
	}
	if maxTokens != nil && maxCompl != nil {
		return nil, false, invalid("max_tokens", "use max_tokens or max_completion_tokens, not both")
	}
	if n != nil {
		if *n < 1 || *n > 128 {
			return nil, false, invalid("n", "n is out of range")
		}
		answers = *n
	}
	c.req.MaxOutput, c.maxOutput = perAnswer, perAnswer*answers
	c.promptEstimate = llm.EstimateTokens(messages, c.req.Params["tools"], c.req.Params["functions"], c.req.Params["response_format"])
	return c, wantsStream, nil
}

func (c *call) cost(u llm.Usage) usd.Amount {
	if c.route.Price == nil {
		return 0
	}
	return c.route.Price.Cost(u.Prompt, u.Cached, u.Completion)
}

func (s *Server) reserve(ctx context.Context, c *call, most llm.Usage) error {
	limits := quota.Limits{RPM: c.key.RPM, TPM: c.key.TPM, Budget: c.key.MonthlyBudget}
	var err error
	c.reservation, err = s.limiter.Reserve(ctx, c.key.ID, limits, most.Prompt+most.Completion, c.cost(most))
	var denied *quota.Denied
	if !errors.As(err, &denied) {
		return err
	}
	e := &apiError{status: http.StatusTooManyRequests, kind: "requests", code: "rate_limit_exceeded", message: denied.Error()}
	switch denied.Reason {
	case quota.Budget:
		e.kind, e.code = "insufficient_quota", "insufficient_quota"
		e.message = "the monthly budget of this key does not cover this request; a smaller max_tokens may still fit"
	case quota.TooLarge:
		e.status, e.kind = http.StatusBadRequest, "invalid_request_error"
		e.message = fmt.Sprintf("prompt and max_tokens together (%d) exceed the %d tokens per minute of this key", most.Prompt+most.Completion, c.key.TPM)
	case quota.Tokens:
		e.kind = "tokens"
	}
	if denied.RetryAfter > 0 {
		e.retryAfter = strconv.Itoa(int(math.Ceil(denied.RetryAfter.Seconds())))
	}
	return e
}

// settle closes the reservation and writes the log line. It runs also when the
// client is gone.
func (s *Server) settle(ctx context.Context, c *call, u llm.Usage, line store.Entry) {
	line.KeyID, line.Provider, line.Model = c.key.ID, c.route.Provider, c.route.Model
	line.PromptTokens, line.CompletionTokens = u.Prompt, u.Completion
	line.At, line.Latency = c.reservation.At, s.now().Sub(c.start)
	cost := c.cost(u)
	if c.route.Price != nil {
		line.Cost = &cost
	}
	c.reservation.Settle(u.Prompt+u.Completion, cost)
	if err := s.store.Log(context.WithoutCancel(ctx), line); err != nil {
		s.log.Error("request log not written", "err", err, "key", c.key.ID, "model", line.Model,
			"prompt_tokens", u.Prompt, "completion_tokens", u.Completion, "cost_usd", cost)
	}
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request, c *call, kind string, repeatable bool,
	ask func(context.Context, llm.Request) (llm.Response, error)) error {

	var cacheKey cacheKey
	useCache := s.cache != nil && repeatable
	if useCache {
		cacheKey = newCacheKey(c.key.ID, kind, c.req.Params)
		if body, ok := s.cache.get(cacheKey); ok {
			// Costs nothing, but still is one request per minute.
			if err := s.reserve(r.Context(), c, llm.Usage{}); err != nil {
				return err
			}
			s.settle(r.Context(), c, llm.Usage{}, store.Entry{Status: http.StatusOK, Cached: true})
			w.Header().Set("X-Gateway-Cache", "hit")
			reply(w, http.StatusOK, body)
			return nil
		}
		w.Header().Set("X-Gateway-Cache", "miss")
	}

	most := llm.Usage{Prompt: c.promptEstimate, Completion: c.maxOutput}
	if err := s.reserve(r.Context(), c, most); err != nil {
		return err
	}
	// Providers finish and bill an answer even if nobody waits for it, so the
	// call outlives the client and its real usage is recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), c.route.timeout)
	defer cancel()
	res, err := ask(ctx, c.req)
	if err != nil {
		e := s.explain(err, c)
		used := most
		if llm.NothingBilled(err) {
			used = llm.Usage{}
		}
		s.settle(r.Context(), c, used, store.Entry{Status: e.status, Error: e.code, Estimated: used != llm.Usage{}})
		return e
	}
	used, estimated := llm.Usage{Prompt: c.promptEstimate}, true
	if res.Usage != nil {
		used, estimated = *res.Usage, false
	} else if c.maxOutput > 0 {
		used.Completion = min(c.maxOutput, llm.EstimateTokens(res.Body))
	}
	s.settle(r.Context(), c, used, store.Entry{Status: http.StatusOK, Estimated: estimated})
	if useCache {
		s.cache.put(cacheKey, res.Body)
	}
	reply(w, http.StatusOK, res.Body)
	return nil
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, c *call) error {
	most := llm.Usage{Prompt: c.promptEstimate, Completion: c.maxOutput}
	if err := s.reserve(r.Context(), c, most); err != nil {
		return err
	}
	conn := http.NewResponseController(w)
	started, clientGone := false, false
	send := func(data []byte) error {
		if !started {
			h := w.Header()
			h.Set("Content-Type", "text/event-stream")
			h.Set("Cache-Control", "no-cache")
			h.Set("X-Accel-Buffering", "no")
			started = true
		}
		// A client that stops reading must not hold the provider's stream open.
		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		_, err := fmt.Fprintf(w, "data: %s\n\n", data)
		if err == nil {
			err = conn.Flush()
		}
		clientGone = clientGone || err != nil
		return err
	}

	// Unlike above, the client's leaving cancels the call: a provider stops
	// generating when its stream is closed.
	output := 0
	usage, err := c.route.provider.Stream(r.Context(), c.req, func(chunk llm.Chunk) error {
		output += llm.TextTokens(chunk.Text)
		return send(chunk.Data)
	})
	clientGone = clientGone || r.Context().Err() != nil

	used, estimated := llm.Usage{Prompt: c.promptEstimate, Completion: output}, true
	switch {
	case usage != nil:
		used, estimated = *usage, false
	case err != nil && !started && llm.NothingBilled(err):
		used, estimated = llm.Usage{}, false
	}
	line := store.Entry{Status: http.StatusOK, Streamed: true, Estimated: estimated}
	var e *apiError
	if clientGone {
		line.Status, line.Error = statusClientGone, "client_closed_request"
	} else if err != nil {
		e = s.explain(err, c)
		line.Status, line.Error = e.status, e.code
	}
	// Settle first: a client that reads [DONE] may ask for its usage at once.
	s.settle(r.Context(), c, used, line)

	switch {
	case clientGone:
	case err == nil:
		send([]byte("[DONE]"))
	case !started:
		return e
	default:
		// The status line is out; the OpenAI SDKs raise on an error object. No
		// [DONE] follows, so nobody takes the answer for complete.
		b, _ := json.Marshal(e.body())
		send(b)
	}
	return nil
}

// explain turns a provider's failure into what the client may know about it.
func (s *Server) explain(err error, c *call) *apiError {
	upstream := func(status int, code, message string) *apiError {
		return &apiError{status: status, kind: "upstream_error", code: code, message: message}
	}
	var (
		bad    *llm.InvalidError
		status *llm.StatusError
	)
	switch {
	case errors.As(err, &bad):
		return invalid(bad.Param, bad.Message)
	case errors.As(err, &status):
		s.log.Warn("provider refused", "provider", c.route.Provider, "model", c.route.Model, "status", status.Status)
		switch status.Status {
		case 401, 402, 403:
			// It is about the gateway's own account, and such messages can quote
			// a part of the provider key.
			return upstream(http.StatusBadGateway, "provider_account_error", "the provider refused the gateway's account")
		case 429:
			e := upstream(http.StatusTooManyRequests, "provider_rate_limit", "the provider is limiting the gateway")
			e.retryAfter = status.RetryAfter
			return e
		case 400, 404, 413, 422:
			e := invalid("", status.Message)
			e.status, e.code = status.Status, "provider_rejected_request"
			return e
		}
		return upstream(http.StatusBadGateway, "provider_error", "the provider failed to answer")
	case errors.Is(err, context.DeadlineExceeded):
		return upstream(http.StatusGatewayTimeout, "provider_timeout", "the provider took too long")
	}
	s.log.Warn("provider failed", "provider", c.route.Provider, "model", c.route.Model, "err", err)
	return upstream(http.StatusBadGateway, "provider_error", "the connection to the provider failed")
}

func (s *Server) listModels(w http.ResponseWriter, _ *http.Request, key *store.Key) error {
	data := []map[string]any{}
	for _, name := range s.models {
		if key.Allows(name) {
			data = append(data, map[string]any{"id": name, "object": "model", "created": 0, "owned_by": s.routes[name].Provider})
		}
	}
	reply(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	return nil
}
