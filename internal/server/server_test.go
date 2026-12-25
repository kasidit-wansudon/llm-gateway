package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasidit-wansudon/llm-gateway/internal/config"
	"github.com/kasidit-wansudon/llm-gateway/internal/store"
)

const adminToken = "test-admin-token"

// rig is a gateway in front of a scripted provider. Everything goes over HTTP.
type rig struct {
	*testing.T
	url   string
	store *store.Store
	db    string
	skip  atomic.Int64 // added to the clock

	handler http.Handler
	restart func() // a new gateway on the same database
}

func newRig(t *testing.T, provider http.HandlerFunc) *rig {
	t.Helper()
	upstream := httptest.NewServer(provider)
	t.Cleanup(upstream.Close)
	cfg, err := config.Parse(fmt.Appendf(nil, `
server: { admin_token: %s }
providers:
  up: { type: openai, base_url: %q, api_key: sk-real, timeout: 5s }
  hasty: { type: openai, base_url: %q, timeout: 100ms }
routing:
  - { model: chat, provider: up, upstream_model: chat-2026, default_max_tokens: 100, price: { input: 1, output: 10 } }
  - { model: unpriced, provider: up }
  - { model: hasty, provider: hasty, default_max_tokens: 100, price: { input: 1, output: 10 } }
cache: { enabled: true, ttl: 60 }
`, adminToken, upstream.URL, upstream.URL), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{T: t, db: filepath.Join(t.TempDir(), "g.db")}
	if r.store, err = store.Open(r.db); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.store.Close() })
	now := func() time.Time { return time.Now().Add(time.Duration(r.skip.Load())) }
	r.restart = func() {
		r.handler = New(cfg, r.store, slog.New(slog.DiscardHandler), now)
		gateway := httptest.NewServer(r.handler)
		t.Cleanup(gateway.Close)
		r.url = gateway.URL
	}
	r.restart()
	return r
}

func (r *rig) send(ctx context.Context, method, path, token, body string) *http.Response {
	r.Helper()
	req, _ := http.NewRequestWithContext(ctx, method, r.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Error(err)
		return &http.Response{Body: http.NoBody, Header: http.Header{}}
	}
	return res
}

func (r *rig) call(method, path, token, body string) (int, http.Header, string) {
	r.Helper()
	res := r.send(r.Context(), method, path, token, body)
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, res.Header, string(b)
}

func (r *rig) key(body string) string {
	r.Helper()
	status, _, text := r.call("POST", "/admin/keys", adminToken, body)
	var k struct{ Key string }
	json.Unmarshal([]byte(text), &k)
	if status != http.StatusCreated || k.Key == "" {
		r.Fatalf("create key: %d %s", status, text)
	}
	return k.Key
}

func (r *rig) usage() store.Usage {
	r.Helper()
	_, _, text := r.call("GET", "/admin/usage", adminToken, "")
	var u struct{ Data []store.Usage }
	if err := json.Unmarshal([]byte(text), &u); err != nil || len(u.Data) != 1 {
		r.Fatalf("usage: %v in %s", err, text)
	}
	return u.Data[0]
}

func code(body string) string {
	var e struct{ Error struct{ Code string } }
	json.Unmarshal([]byte(body), &e)
	return e.Error.Code
}

const (
	question = `{"model":"chat","messages":[{"role":"user","content":"hi"}]}`
	answer   = `{"choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":10,"completion_tokens":50}}` // $0.00051
)

func say(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, text) }
}

func TestSecretsStayInTheGateway(t *testing.T) {
	var sent http.Header
	var body string
	r := newRig(t, func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		sent, body = req.Header, string(b)
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"Incorrect API key provided: sk-real"}}`)
	})
	key := r.key(`{"name":"a"}`)
	status, _, text := r.call("POST", "/v1/chat/completions", key, question)

	if sent.Get("Authorization") != "Bearer sk-real" || !strings.Contains(body, `"chat-2026"`) {
		t.Errorf("provider got %q and %s", sent.Get("Authorization"), body)
	}
	// 401 would tell the client that its own key is wrong.
	if status != http.StatusBadGateway || code(text) != "provider_account_error" || strings.Contains(text, "sk-real") {
		t.Errorf("client got %d %s", status, text)
	}
	if u := r.usage(); u.Cost != 0 || u.Errors != 1 {
		t.Errorf("a refused request was charged: %+v", u)
	}
	_, _, list := r.call("GET", "/admin/keys", adminToken, "")
	files, _ := filepath.Glob(r.db + "*")
	for _, name := range files {
		b, _ := os.ReadFile(name)
		if bytes.Contains(b, []byte(key)) {
			t.Errorf("the virtual key is readable in %s", filepath.Base(name))
		}
	}
	if len(files) == 0 || strings.Contains(list, key) || !strings.Contains(list, key[:9]) {
		t.Errorf("key list: %s", list)
	}
}

func TestWhoMayDoWhat(t *testing.T) {
	r := newRig(t, say(answer))
	key := r.key(`{"name":"a","allowed_models":["chat"]}`)
	brief := r.key(`{"name":"b","expires_at":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`)

	try := func(what, method, path, token, body string, want int) {
		t.Helper()
		if got, _, text := r.call(method, path, token, body); got != want {
			t.Errorf("%s: %d %s, want %d", what, got, text, want)
		}
	}
	try("no key", "POST", "/v1/chat/completions", "", question, 401)
	try("the admin token is no key", "POST", "/v1/chat/completions", adminToken, question, 401)
	try("a key is no admin token", "GET", "/admin/keys", key, "", 401)
	try("empty admin token", "GET", "/admin/usage", "", "", 401)
	try("a model that is not allowed", "POST", "/v1/chat/completions", key, strings.Replace(question, "chat", "unpriced", 1), 404)
	try("the allowed one", "POST", "/v1/chat/completions", key, question, 200)
	if _, _, models := r.call("GET", "/v1/models", key, ""); strings.Contains(models, "unpriced") {
		t.Errorf("a model that is not allowed is listed: %s", models)
	}
	try("revoke", "DELETE", "/admin/keys/1", adminToken, "", 204)
	try("a revoked key", "POST", "/v1/chat/completions", key, question, 401)
	try("before expiry", "POST", "/v1/chat/completions", brief, question, 200)
	r.skip.Store(int64(2 * time.Hour))
	try("after expiry", "POST", "/v1/chat/completions", brief, question, 401)
	try("revoke nobody", "DELETE", "/admin/keys/99", adminToken, "", 404)
	try("budget without a price", "POST", "/v1/chat/completions", r.key(`{"name":"c","monthly_budget":1}`),
		strings.Replace(question, "chat", "unpriced", 1), 403)
	try("a typo in a model name", "POST", "/admin/keys", adminToken, `{"name":"d","allowed_models":["chta"]}`, 400)
	try("a typo that would lift the budget", "POST", "/admin/keys", adminToken, `{"name":"d","monthly_buget":1}`, 400)
	try("two objects in one body", "POST", "/v1/chat/completions", r.key(`{"name":"e"}`), question+question, 400)
}

func TestParallelRequestsStayWithinBudget(t *testing.T) {
	var running, most atomic.Int32
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		most.Store(max(most.Load(), running.Add(1)))
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		io.WriteString(w, answer)
	})
	// Each request costs $0.00051 but reserves about twice as much.
	key := r.key(`{"name":"a","monthly_budget":0.003,"rate_limit_rpm":0}`)
	var ok, refused atomic.Int32
	for range 4 {
		var wg sync.WaitGroup
		for range 15 {
			wg.Go(func() {
				switch status, h, text := r.call("POST", "/v1/chat/completions", key, question); {
				case status == 200:
					ok.Add(1)
				case status == 429 && code(text) == "insufficient_quota" && h.Get("Retry-After") == "":
					refused.Add(1)
				default:
					t.Errorf("%d %s", status, text)
				}
			})
		}
		wg.Wait()
	}
	u := r.usage()
	if u.Cost > 3_000_000 || int32(u.Requests) != ok.Load() {
		t.Errorf("spent %s of 0.003 with %d requests, %d answered", u.Cost, u.Requests, ok.Load())
	}
	if ok.Load() < 3 || refused.Load() == 0 || most.Load() > 2 {
		t.Errorf("%d passed, %d refused, %d at the same time", ok.Load(), refused.Load(), most.Load())
	}
}

func TestRestartDoesNotRefillTheBudget(t *testing.T) {
	r := newRig(t, say(answer))
	key := r.key(`{"name":"a","monthly_budget":0.0015}`)
	r.call("POST", "/v1/chat/completions", key, question)
	r.restart()
	if status, _, text := r.call("POST", "/v1/chat/completions", key, question); status != 429 {
		t.Fatalf("%d %s", status, text)
	}
}

func TestLimitsCannotBeTricked(t *testing.T) {
	var body map[string]json.RawMessage
	r := newRig(t, func(w http.ResponseWriter, req *http.Request) {
		body = nil
		json.NewDecoder(req.Body).Decode(&body)
		io.WriteString(w, answer)
	})
	key := r.key(`{"name":"a","rate_limit_tpm":1000}`)
	with := func(extra string) (int, string) {
		status, _, text := r.call("POST", "/v1/chat/completions", key, question[:len(question)-1]+","+extra+"}")
		return status, text
	}
	for _, extra := range []string{
		`"max_tokens":-100000`, `"max_tokens":0`, `"n":-1`, `"max_tokens":9223372036854775807,"n":2`,
		`"max_tokens":1,"max_completion_tokens":5000`, `"max_tokens":"1"`,
		`"max_tokens":5000`, `"max_tokens":500,"n":2`,
	} {
		if status, text := with(extra); status != 400 {
			t.Errorf("%s: %d %s", extra, status, text)
		}
	}
	// The provider knows no "MAX_TOKENS", so the default limit must be in force.
	if status, _ := with(`"MAX_TOKENS":1`); status != 200 || string(body["max_completion_tokens"]) != "100" {
		t.Errorf("%d, provider got %s", status, body)
	}
}

func TestRequestsPerMinute(t *testing.T) {
	r := newRig(t, say(answer))
	key := r.key(`{"name":"a","rate_limit_rpm":2}`)
	r.call("POST", "/v1/chat/completions", key, question)
	r.call("POST", "/v1/chat/completions", key, question)
	status, h, text := r.call("POST", "/v1/chat/completions", key, question)
	if wait := h.Get("Retry-After"); status != 429 || code(text) != "rate_limit_exceeded" || wait != "60" {
		t.Fatalf("%d, retry after %q, %s", status, wait, text)
	}
	r.skip.Store(int64(61 * time.Second))
	if status, _, _ := r.call("POST", "/v1/chat/completions", key, question); status != 200 {
		t.Fatalf("a minute later: %d", status)
	}
}

func sse(w http.ResponseWriter, events ...string) {
	for _, e := range events {
		fmt.Fprintf(w, "data: %s\n\n", e)
		w.(http.Flusher).Flush()
	}
}

const (
	word       = `{"choices":[{"delta":{"content":"four"}}]}`
	finalUsage = `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":50}}`
	streamed   = `{"model":"chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`
)

func TestStreamArrivesPieceByPiece(t *testing.T) {
	next := make(chan bool)
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		sse(w, word)
		<-next // the provider goes on only after the client has seen the first word
		sse(w, word, finalUsage, "[DONE]")
	})
	res := r.send(t.Context(), "POST", "/v1/chat/completions", r.key(`{"name":"a"}`), streamed)
	defer res.Body.Close()
	in := bufio.NewReader(res.Body)
	if first, err := in.ReadString('\n'); err != nil || first != "data: "+word+"\n" {
		t.Fatalf("first line %q, %v", first, err)
	}
	next <- true
	rest, _ := io.ReadAll(in)
	if string(rest) != "\ndata: "+word+"\n\ndata: [DONE]\n\n" { // no usage: it was not asked for
		t.Errorf("rest: %q", rest)
	}
	if u := r.usage(); u.Cost.String() != "0.00051" || u.Estimated != 0 {
		t.Errorf("usage %+v", u)
	}
}

func TestClientLeavesAStream(t *testing.T) {
	stopped := make(chan bool, 1)
	r := newRig(t, func(w http.ResponseWriter, req *http.Request) {
		if b, _ := io.ReadAll(req.Body); !bytes.Contains(b, []byte(`"stream":true`)) {
			io.WriteString(w, answer)
			return
		}
		sse(w, word, word, word)
		<-req.Context().Done()
		stopped <- true
	})
	key := r.key(`{"name":"a","monthly_budget":0.0011}`) // room for one reservation
	ctx, leave := context.WithCancel(t.Context())
	res := r.send(ctx, "POST", "/v1/chat/completions", key, streamed)
	in := bufio.NewReader(res.Body)
	for range 5 {
		in.ReadString('\n')
	}
	leave()
	res.Body.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider goes on writing for nobody")
	}
	// The log line is written after the client is gone.
	var rows []store.Usage
	for until := time.Now().Add(5 * time.Second); len(rows) == 0 && time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
		rows, _ = r.store.UsageBetween(t.Context(), 0, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	}
	if len(rows) != 1 || rows[0].Estimated != 1 || rows[0].CompletionTokens != 3 || rows[0].Cost == 0 {
		t.Fatalf("three words were not charged: %+v", rows)
	}
	if status, _, text := r.call("POST", "/v1/chat/completions", key, strings.Replace(question, "{", `{"max_tokens":50,`, 1)); status != 200 {
		t.Errorf("the reservation of the aborted stream is still held: %d %s", status, text)
	}
}

// A model may think for long before its first word. Nothing is written in that
// time, so only the connection itself shows that the client is gone. The body is
// sent in chunks, whose end does not come together with the last byte of JSON.
func TestClientLeavesBeforeTheFirstWord(t *testing.T) {
	asked, stopped := make(chan bool), make(chan bool, 1)
	r := newRig(t, func(_ http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		asked <- true
		<-req.Context().Done()
		stopped <- true
	})
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n",
		r.key(`{"name":"a"}`), len(streamed), streamed)
	time.Sleep(20 * time.Millisecond)
	io.WriteString(conn, "0\r\n\r\n")
	<-asked
	conn.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider goes on thinking for nobody")
	}
}

func TestReadTimeoutDoesNotCutOffASlowAnswer(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(600 * time.Millisecond)
		sse(w, word, finalUsage, "[DONE]")
	})
	srv := httptest.NewUnstartedServer(r.handler)
	srv.Config.ReadTimeout = 300 * time.Millisecond // as in cmd/gateway, only shorter
	srv.Start()
	defer srv.Close()
	r.url = srv.URL
	if status, _, text := r.call("POST", "/v1/chat/completions", r.key(`{"name":"a"}`), streamed); status != 200 || !strings.Contains(text, "[DONE]") {
		t.Errorf("%d %s", status, text)
	}
}

func TestClientLeavesAnAnswer(t *testing.T) {
	asked, goOn := make(chan bool), make(chan bool)
	r := newRig(t, func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		asked <- true
		<-goOn
		if req.Context().Err() == nil {
			io.WriteString(w, answer)
		}
	})
	key := r.key(`{"name":"a"}`)
	ctx, leave := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, "POST", r.url+"/v1/chat/completions", strings.NewReader(question))
	req.Header.Set("Authorization", "Bearer "+key)
	done := make(chan bool)
	go func() { http.DefaultClient.Do(req); close(done) }()
	<-asked
	leave()
	<-done
	time.Sleep(50 * time.Millisecond) // let the gateway notice
	goOn <- true
	for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
		if spent, _ := r.store.Spent(t.Context(), 1, time.Time{}); spent == 510_000 {
			return // the real usage, although nobody was waiting for it
		}
	}
	t.Fatal("the provider's bill was not recorded")
}

func TestStreamBreaksOff(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		sse(w, word, `{"error":{"message":"secret internals"}}`)
	})
	status, _, text := r.call("POST", "/v1/chat/completions", r.key(`{"name":"a"}`), streamed)
	if status != 200 || !strings.Contains(text, `"code":"provider_error"`) ||
		strings.Contains(text, "[DONE]") || strings.Contains(text, "secret internals") {
		t.Errorf("%d %s", status, text)
	}
	if u := r.usage(); u.Errors != 1 || u.Estimated != 1 || u.CompletionTokens != 1 {
		t.Errorf("usage %+v", u)
	}
}

func TestStreamRefusedAtOnceIsAnOrdinaryError(t *testing.T) {
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	status, h, text := r.call("POST", "/v1/chat/completions", r.key(`{"name":"a"}`), streamed)
	if status != 429 || h.Get("Retry-After") != "7" || code(text) != "provider_rate_limit" {
		t.Errorf("%d %v %s", status, h, text)
	}
	if u := r.usage(); u.Cost != 0 || u.PromptTokens != 0 || u.Errors != 1 {
		t.Errorf("a refused stream was charged: %+v", u)
	}
}

// After a timeout or a broken connection nobody knows what the provider bills.
func TestUnknownOutcomeCostsTheWholeReservation(t *testing.T) {
	for model, c := range map[string]struct {
		provider http.HandlerFunc
		status   int
	}{
		"hasty": {func(_ http.ResponseWriter, req *http.Request) { io.Copy(io.Discard, req.Body); <-req.Context().Done() }, 504},
		"chat":  {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, 502},
	} {
		r := newRig(t, c.provider)
		status, _, text := r.call("POST", "/v1/chat/completions", r.key(`{"name":"a"}`), strings.Replace(question, "chat", model, 1))
		if status != c.status {
			t.Errorf("%s: %d %s", model, status, text)
		}
		if u := r.usage(); u.PromptTokens == 0 || u.CompletionTokens != 100 || u.Estimated != 1 || u.Cost < 1_000_000 {
			t.Errorf("%s: usage %+v", model, u)
		}
	}
}

func TestCacheAnswersOnlyTheSameQuestionOfTheSameKey(t *testing.T) {
	var calls atomic.Int32
	r := newRig(t, func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); io.WriteString(w, answer) })
	a, b := r.key(`{"name":"a"}`), r.key(`{"name":"b"}`)
	const cold = `{"model":"chat","temperature":0,"messages":[{"role":"user","content":"hi"}]}`
	ask := func(key, body string, want int32) {
		t.Helper()
		if status, _, text := r.call("POST", "/v1/chat/completions", key, body); status != 200 || strings.TrimSpace(text) != answer {
			t.Errorf("%d %s", status, text)
		}
		if n := calls.Load(); n != want {
			t.Errorf("%d calls, want %d", n, want)
		}
	}
	ask(a, cold, 1)
	ask(a, ` { "temperature": 0, "messages": [{"role":"user", "content":"hi"}], "model":"chat"}`, 1) // same, written differently
	ask(b, cold, 2)                                                                                  // must not learn that a has asked this
	ask(a, strings.Replace(cold, `"temperature":0`, `"temperature":0,"seed":1`, 1), 3)
	python := strings.Replace(cold, `"temperature":0`, `"temperature":0.0`, 1)
	ask(b, python, 4)
	ask(b, python, 4)
	ask(a, question, 5) // without temperature 0 the client expects a fresh answer
	ask(a, question, 6)
	r.skip.Store(int64(61 * time.Second))
	ask(a, cold, 7)
	if rows, _ := r.store.UsageBetween(t.Context(), 1, time.Time{}, time.Now().Add(time.Hour)); rows[0].CacheHits != 1 || rows[0].Cost != 5*510_000 {
		t.Errorf("usage %+v", rows)
	}
}

func TestCacheForgetsTheOldestFirst(t *testing.T) {
	if newCacheKey(1, "chat", nil) == newCacheKey(1, "embeddings", nil) {
		t.Error("two endpoints share an answer")
	}
	c := newCache(2, time.Hour, time.Now)
	c.put(cacheKey{1}, []byte("1"))
	c.put(cacheKey{2}, []byte("2"))
	c.get(cacheKey{1})
	c.put(cacheKey{3}, []byte("3"))
	_, one := c.get(cacheKey{1})
	_, two := c.get(cacheKey{2})
	if !one || two || len(c.byKey) != 2 {
		t.Fatalf("1: %v, 2: %v, %d entries", one, two, len(c.byKey))
	}
}

func TestEmbeddingsWithoutReportedUsage(t *testing.T) {
	r := newRig(t, say(`{"data":[{"embedding":[0.1,0.2,0.3,0.4]}]}`))
	status, _, text := r.call("POST", "/v1/embeddings", r.key(`{"name":"a"}`), `{"model":"chat","input":["12345678","1234"]}`)
	if u := r.usage(); status != 200 || u.PromptTokens != 3 || u.CompletionTokens != 0 || u.Estimated != 1 {
		t.Errorf("%d %s, usage %+v", status, text, u)
	}
}

func TestBodyTooLarge(t *testing.T) {
	r := newRig(t, say(answer))
	status, _, text := r.call("POST", "/v1/chat/completions", r.key(`{"name":"a"}`), `{"x":"`+strings.Repeat("x", maxBody)+`"}`)
	if status != http.StatusRequestEntityTooLarge {
		t.Errorf("%d %s", status, text)
	}
}
