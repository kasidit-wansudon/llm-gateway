package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The shapes in this file follow the public documentation of the Messages API.
// Nothing here was recorded from the real service.

func same(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%v in %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestTranslateToolConversation(t *testing.T) {
	out, err := translate(Request{Model: "claude-x", MaxOutput: 900, Params: params(t, `{
		"model": "claude", "temperature": 0.2, "stop": "END", "parallel_tool_calls": false, "tool_choice": "required",
		"messages": [
			{"role": "system", "content": "Be brief."},
			{"role": "user", "content": [
				{"type": "text", "text": "Weather here?"},
				{"type": "image_url", "image_url": {"url": "data:image/png;base64,AAAA"}},
				{"type": "image_url", "image_url": {"url": "https://example.com/a.png"}}]},
			{"role": "assistant", "content": null, "tool_calls": [
				{"id": "a", "type": "function", "function": {"name": "weather", "arguments": "{\"city\":\"Bangkok\"}"}},
				{"id": "b", "type": "function", "function": {"name": "now", "arguments": ""}}]},
			{"role": "tool", "tool_call_id": "a", "content": "31 degrees"},
			{"role": "tool", "tool_call_id": "b", "content": "noon"},
			{"role": "user", "content": "And?"}
		],
		"tools": [
			{"type": "function", "function": {"name": "weather", "description": "d", "parameters": {"type": "object"}, "strict": true}},
			{"type": "function", "function": {"name": "now"}}]
	}`)})
	if err != nil {
		t.Fatal(err)
	}
	same(t, encode(out), `{
		"model": "claude-x", "max_tokens": 900, "system": "Be brief.", "stop_sequences": ["END"],
		"tool_choice": {"type": "any", "disable_parallel_tool_use": true},
		"messages": [
			{"role": "user", "content": [
				{"type": "text", "text": "Weather here?"},
				{"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": "AAAA"}},
				{"type": "image", "source": {"type": "url", "url": "https://example.com/a.png"}}]},
			{"role": "assistant", "content": [
				{"type": "tool_use", "id": "a", "name": "weather", "input": {"city": "Bangkok"}},
				{"type": "tool_use", "id": "b", "name": "now", "input": {}}]},
			{"role": "user", "content": [
				{"type": "tool_result", "tool_use_id": "a", "content": [{"type": "text", "text": "31 degrees"}]},
				{"type": "tool_result", "tool_use_id": "b", "content": [{"type": "text", "text": "noon"}]},
				{"type": "text", "text": "And?"}]}
		],
		"tools": [
			{"name": "weather", "description": "d", "input_schema": {"type": "object"}},
			{"name": "now", "input_schema": {"type": "object", "properties": {}}}]
	}`)
}

func TestToolThatReturnsNothing(t *testing.T) {
	out, err := translate(Request{Params: params(t, `{"messages":[{"role":"tool","tool_call_id":"a","content":""}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	same(t, encode(out.Messages), `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"a"}]}]`) // not "content": null
}

func TestTranslateRefusesWhatItWouldGetWrong(t *testing.T) {
	const user = `"messages":[{"role":"user","content":"x"}]`
	for param, body := range map[string]string{
		"n":                      `{"n":2,` + user + `}`,
		"response_format":        `{"response_format":{"type":"json_schema"},` + user + `}`,
		"logprobs":               `{"logprobs":true,` + user + `}`,
		"tool_choice":            `{"tool_choice":"maybe","tools":[{"type":"function","function":{"name":"f"}}],` + user + `}`,
		"messages[0].content":    `{"messages":[{"role":"user","content":[{"type":"input_audio"}]}]}`,
		"messages[0].role":       `{"messages":[{"role":"function","content":"x"}]}`,
		"messages[0].tool_calls": `{"messages":[{"role":"assistant","tool_calls":[{"function":{"arguments":"{broken"}}]}]}`,
	} {
		_, err := translate(Request{Params: params(t, body)})
		var bad *InvalidError
		if !errors.As(err, &bad) || bad.Param != param {
			t.Errorf("%s: got %v", param, err)
		}
	}
}

func TestDroppedParametersAreNamed(t *testing.T) {
	p := NewAnthropic("http://unused", "", time.Minute)
	got := p.Dropped(Request{Params: params(t, `{"model":"m","messages":[],"top_p":0.5,"temperature":0,"seed":null,"stream":true}`)})
	if strings.Join(got, ",") != "temperature,top_p" {
		t.Fatalf("got %v", got)
	}
}

func anthropicServer(t *testing.T, body string) *Anthropic {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "real-key" || r.Header.Get("Anthropic-Version") == "" {
			http.Error(w, "wrong request", http.StatusTeapot)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return NewAnthropic(srv.URL, "real-key", time.Minute)
}

func TestAnthropicAnswer(t *testing.T) {
	p := anthropicServer(t, `{"id":"msg_1","model":"claude-x","stop_reason":"tool_use",
		"content":[{"type":"thinking","thinking":""},{"type":"text","text":"Let me see."},
			{"type":"tool_use","id":"a","name":"weather","input":{"city":"Bangkok"}}],
		"usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5,"output_tokens":20}}`)
	res, err := p.Complete(t.Context(), Request{Params: params(t, `{"messages":[{"role":"user","content":"x"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	if *res.Usage != (Usage{Prompt: 115, Cached: 100, Completion: 20}) {
		t.Errorf("usage %+v", *res.Usage)
	}
	var out struct{ Choices json.RawMessage }
	json.Unmarshal(res.Body, &out)
	same(t, out.Choices, `[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"Let me see.",
		"tool_calls":[{"id":"a","type":"function","function":{"name":"weather","arguments":"{\"city\":\"Bangkok\"}"}}]}}]`)
}

func TestFinishReasons(t *testing.T) {
	for stop, want := range map[string]string{
		"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "model_context_window_exceeded": "length",
		"tool_use": "tool_calls", "refusal": "content_filter",
	} {
		if got := finishReason(stop); got != want {
			t.Errorf("%s became %s, want %s", stop, got, want)
		}
	}
}

const anthropicStream = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","model":"claude-x","usage":{"input_tokens":25,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"a","name":"weather","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\":"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"BKK\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"b","name":"now","input":{}}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

`
const anthropicEnd = `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":40}}

event: message_stop
data: {"type":"message_stop"}

`

func TestAnthropicStream(t *testing.T) {
	p := anthropicServer(t, anthropicStream+anthropicEnd)
	var deltas, finish, last []string
	args := map[int]string{}
	usage, err := p.Stream(t.Context(), Request{IncludeUsage: true, Params: params(t, `{"messages":[]}`)}, func(c Chunk) error {
		var chunk struct {
			ID      string
			Choices []struct {
				Delta struct {
					Content   string
					ToolCalls []struct {
						Index    int
						ID       string
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
				FinishReason string `json:"finish_reason"`
			}
		}
		if err := json.Unmarshal(c.Data, &chunk); err != nil || chunk.ID != "msg_1" {
			t.Fatalf("%v in %s", err, c.Data)
		}
		last = []string{string(c.Data)}
		for _, choice := range chunk.Choices {
			deltas, finish = append(deltas, choice.Delta.Content), append(finish, choice.FinishReason)
			for _, call := range choice.Delta.ToolCalls {
				args[call.Index] += call.ID + call.Function.Name + call.Function.Arguments
			}
		}
		return nil
	})
	if err != nil || *usage != (Usage{Prompt: 25, Completion: 40}) {
		t.Fatalf("usage %v, error %v", usage, err)
	}
	if strings.Join(deltas, "") != "Hi" || strings.Join(finish, "") != "tool_calls" {
		t.Errorf("text %q, finish %q", deltas, finish)
	}
	// Block numbers 1 and 2 become call numbers 0 and 1, and a call without
	// arguments still gets a string that can be parsed.
	if want := map[int]string{0: `aweather{"city":"BKK"}`, 1: `bnow{}`}; !reflect.DeepEqual(args, want) {
		t.Errorf("tool calls %v, want %v", args, want)
	}
	if !strings.Contains(last[0], `"total_tokens":65`) {
		t.Errorf("the usage chunk is not the last one: %s", last[0])
	}
}

func TestAnthropicStreamThatBreaksOff(t *testing.T) {
	run := func(body string) (*Usage, error) {
		return anthropicServer(t, body).Stream(t.Context(), Request{Params: params(t, `{"messages":[]}`)}, func(Chunk) error { return nil })
	}
	const overloaded = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n"

	// message_start already reports output_tokens: 1. Taking that for the usage
	// of the whole answer would nearly give it away.
	if usage, err := run(anthropicStream); err == nil || usage != nil {
		t.Errorf("cut off: usage %v, error %v", usage, err)
	}
	if usage, err := run(anthropicStream + overloaded); err == nil || usage != nil || NothingBilled(err) {
		t.Errorf("error after output: usage %v, error %v", usage, err)
	}
	if _, err := run(overloaded); err == nil || !NothingBilled(err) {
		t.Errorf("error before output: %v", err)
	}
}
