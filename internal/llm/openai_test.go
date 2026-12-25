package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func params(t *testing.T, body string) map[string]json.RawMessage {
	t.Helper()
	var p map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEventReader(t *testing.T) {
	in := ": comment\r\nevent: x\r\ndata: one\r\n\r\n\n\ndata:two\ndata: lines\n\ndata: cut off"
	// One byte per read: nothing may depend on how the network splits the stream.
	r := newEventReader(iotest.OneByteReader(strings.NewReader(in)))
	for _, want := range []string{"one", "two\nlines"} {
		got, err := r.next()
		if err != nil || string(got) != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	if got, err := r.next(); err != io.EOF {
		t.Fatalf("an unfinished event was returned: %q, %v", got, err)
	}

	long := strings.Repeat("x", 100<<10)
	if got, err := newEventReader(strings.NewReader("data: " + long + "\n\n")).next(); err != nil || string(got) != long {
		t.Fatalf("a line longer than the buffer: %d bytes, %v", len(got), err)
	}
	if _, err := newEventReader(strings.NewReader("data: " + strings.Repeat("x", maxEvent+1))).next(); err == nil || err == io.EOF {
		t.Fatalf("an endless line was accepted: %v", err)
	}
}

const (
	hello     = `{"choices":[{"delta":{"content":"hel"}}]}`
	lo        = `{"choices":[{"delta":{"content":"lo"}}]}`
	usageOnly = `{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":3}}}`
)

func openAIServer(t *testing.T, events ...string) (*OpenAI, *map[string]json.RawMessage) {
	t.Helper()
	got := new(map[string]json.RawMessage)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(got)
		for _, e := range events {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
	}))
	t.Cleanup(srv.Close)
	return NewOpenAI(srv.URL, "real-key", "max_tokens", time.Minute), got
}

func TestOpenAIStreamAlwaysAsksForUsage(t *testing.T) {
	for _, wanted := range []bool{false, true} {
		p, sent := openAIServer(t, hello, lo, usageOnly, "[DONE]")
		var chunks []string
		text := ""
		usage, err := p.Stream(t.Context(), Request{Model: "up", MaxOutput: 50, IncludeUsage: wanted,
			Params: params(t, `{"model":"m","max_completion_tokens":50,"seed":12345678901234567890,"stream_options":{"other":1}}`),
		}, func(c Chunk) error {
			chunks, text = append(chunks, string(c.Data)), text+c.Text
			return nil
		})
		if err != nil || usage == nil || *usage != (Usage{7, 3, 2}) || text != "hello" {
			t.Fatalf("usage %v, text %q, error %v", usage, text, err)
		}
		if shown := chunks[len(chunks)-1] == usageOnly; shown != wanted {
			t.Errorf("client wants usage: %v, usage chunk forwarded: %v", wanted, shown)
		}
		b, _ := json.Marshal(*sent)
		want := `{"max_tokens":50,"model":"up","seed":12345678901234567890,"stream":true,"stream_options":{"include_usage":true,"other":1}}`
		if string(b) != want {
			t.Errorf("sent %s\nwant %s", b, want)
		}
	}
}

func TestOpenAIStreamThatBreaksOff(t *testing.T) {
	nothing := func(Chunk) error { return nil }

	p, _ := openAIServer(t, hello) // ends without [DONE]
	if _, err := p.Stream(t.Context(), Request{}, nothing); !errors.Is(err, io.ErrUnexpectedEOF) || NothingBilled(err) {
		t.Errorf("a cut-off stream: %v", err)
	}
	p, _ = openAIServer(t, hello, `{"error":{"message":"overloaded"}}`)
	if _, err := p.Stream(t.Context(), Request{}, nothing); err == nil || NothingBilled(err) {
		t.Errorf("an error inside the stream: %v", err)
	}
	gone := errors.New("client gone")
	p, _ = openAIServer(t, hello, lo, "[DONE]")
	calls := 0
	if _, err := p.Stream(t.Context(), Request{}, func(Chunk) error { calls++; return gone }); err != gone || calls != 1 {
		t.Errorf("emit failed, then %d calls and %v", calls, err)
	}
}

func TestSilentStreamIsGivenUp(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "data: %s\n\n", hello)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer srv.Close()
	defer close(release)
	p := NewOpenAI(srv.URL, "", "max_tokens", 50*time.Millisecond)
	if _, err := p.Stream(t.Context(), Request{}, func(Chunk) error { return nil }); !errors.Is(err, errIdle) {
		t.Fatalf("got %v", err)
	}
}

func TestSlowClientIsNotASilentProvider(t *testing.T) {
	busy, more := make(chan bool), make(chan bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "data: %s\n\n", hello)
		w.(http.Flusher).Flush()
		<-more
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", usageOnly)
	}))
	defer srv.Close()
	go func() { <-busy; time.Sleep(400 * time.Millisecond); more <- true }()
	usage, err := NewOpenAI(srv.URL, "", "max_tokens", 200*time.Millisecond).Stream(t.Context(), Request{}, func(Chunk) error {
		busy <- true
		time.Sleep(400 * time.Millisecond)
		return nil
	})
	if err != nil || usage == nil {
		t.Fatalf("usage %v, error %v", usage, err)
	}
}

func TestProviderKeyDoesNotFollowRedirects(t *testing.T) {
	leaked := ""
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { leaked = r.Header.Get("X-Api-Key") }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	_, err := NewAnthropic(srv.URL, "real-key", time.Minute).Complete(t.Context(), Request{Params: params(t, `{"messages":[]}`)})
	var status *StatusError
	if leaked != "" || !errors.As(err, &status) || status.Status != http.StatusTemporaryRedirect {
		t.Fatalf("leaked %q, error %v", leaked, err)
	}
}

func TestNothingBilled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, _, _ := w.(http.Hijacker).Hijack() // read the request, then drop the line
		c.Close()
	}))
	_, err := NewOpenAI(srv.URL, "", "max_tokens", time.Minute).Complete(t.Context(), Request{})
	if err == nil || NothingBilled(err) {
		t.Errorf("a dropped connection proves nothing, got %v", err)
	}
	srv.Close()
	if _, err = NewOpenAI(srv.URL, "", "max_tokens", time.Minute).Complete(t.Context(), Request{}); !NothingBilled(err) {
		t.Errorf("nobody was listening, got %v", err)
	}
}

func TestEstimate(t *testing.T) {
	for want, body := range map[int]string{
		4 + 2:            `[{"role":"user","content":"12345678"}]`, // role, user and content are 4
		4 + 6:            `[{"role":"user","content":"สวัสดี"}]`,   // not a quarter token per letter
		4:                `[1,2,3,4]`,                              // token numbers
		1 + 3 + 3 + 1500: `[{"type":"image_url","image_url":{"url":"data:image/png;base64,` + strings.Repeat("A", 1<<20) + `"}}]`,
		// A parameter that is called like an attachment, and a long name: both are text.
		3 + 1 + 250 + 1: `{"properties":{"file":{"` + strings.Repeat("x", 1000) + `":"abc"}}}`,
	} {
		if got := EstimateTokens(json.RawMessage(body)); got != want {
			t.Errorf("%.60s: %d tokens, want %d", body, got, want)
		}
	}
}
