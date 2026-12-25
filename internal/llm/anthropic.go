package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
)

// AnthropicVersion is the API version this translation was written for. It
// rejects temperature, top_p and top_k on every model.
const AnthropicVersion = "2026-10-21"

// Anthropic translates chat completions to the Messages API and back.
type Anthropic struct{ http endpoint }

func NewAnthropic(baseURL, apiKey string, idle time.Duration) *Anthropic {
	h := http.Header{}
	h.Set("X-Api-Key", apiKey)
	h.Set("Anthropic-Version", AnthropicVersion)
	return &Anthropic{newEndpoint(baseURL, h, idle)}
}

type (
	turn struct {
		Role    string   `json:"role"`
		Content []object `json:"content"`
	}
	tool struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		InputSchema json.RawMessage `json:"input_schema"`
	}
	messagesRequest struct {
		Model      string   `json:"model"`
		MaxTokens  int      `json:"max_tokens"`
		System     string   `json:"system,omitempty"`
		Messages   []turn   `json:"messages"`
		Tools      []tool   `json:"tools,omitempty"`
		ToolChoice object   `json:"tool_choice,omitempty"`
		Stop       []string `json:"stop_sequences,omitempty"`
		Stream     bool     `json:"stream,omitempty"`
	}
)

// Parameters that are translated or have no effect on the answer.
var translated = []string{
	"model", "messages", "max_tokens", "max_completion_tokens", "stream", "stream_options",
	"tools", "tool_choice", "parallel_tool_calls", "stop", "n", "response_format", "logprobs",
}

// Dropped lists parameters that Anthropic has no counterpart for. None of them
// changes the shape of the answer; those that do are refused in translate.
func (p *Anthropic) Dropped(r Request) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(r.Params)) {
		if !slices.Contains(translated, name) && !isNull(r.Params[name]) {
			names = append(names, name)
		}
	}
	return names
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

func translate(r Request) (*messagesRequest, error) {
	var in struct {
		N              *int            `json:"n"`
		LogProbs       bool            `json:"logprobs"`
		Messages       []chatMessage   `json:"messages"`
		Stop           json.RawMessage `json:"stop"`
		ToolChoice     json.RawMessage `json:"tool_choice"`
		Parallel       *bool           `json:"parallel_tool_calls"`
		ResponseFormat struct {
			Type string `json:"type"`
		} `json:"response_format"`
		Tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	params := map[string]json.RawMessage{}
	for _, name := range translated { // by exact name; "Messages" is not "messages"
		if raw, ok := r.Params[name]; ok {
			params[name] = raw
		}
	}
	if err := json.Unmarshal(encode(params), &in); err != nil {
		return nil, &InvalidError{"", "invalid request: " + err.Error()}
	}
	switch {
	case in.N != nil && *in.N != 1:
		return nil, &InvalidError{"n", "this model gives one answer per request"}
	case in.LogProbs:
		return nil, &InvalidError{"logprobs", "this model does not return log probabilities"}
	case in.ResponseFormat.Type != "" && in.ResponseFormat.Type != "text":
		return nil, &InvalidError{"response_format", "response_format is not translated for this model"}
	}

	out := &messagesRequest{Model: r.Model, MaxTokens: r.MaxOutput}
	var system []string
	for i, m := range in.Messages {
		where := fmt.Sprintf("messages[%d]", i)
		blocks, err := contentBlocks(m.Content, where)
		if err != nil {
			return nil, err
		}
		role := m.Role
		switch m.Role {
		case "system", "developer":
			for _, b := range blocks {
				text, ok := b["text"].(string)
				if !ok {
					return nil, &InvalidError{where, "a system message can only contain text"}
				}
				system = append(system, text)
			}
			continue
		case "user":
		case "assistant":
			for _, call := range m.ToolCalls {
				input := json.RawMessage(call.Function.Arguments)
				if len(input) == 0 {
					input = json.RawMessage("{}")
				}
				if !json.Valid(input) || input[0] != '{' {
					return nil, &InvalidError{where + ".tool_calls", "function.arguments is not a JSON object"}
				}
				blocks = append(blocks, object{"type": "tool_use", "id": call.ID, "name": call.Function.Name, "input": input})
			}
		case "tool":
			role = "user"
			result := object{"type": "tool_result", "tool_use_id": m.ToolCallID}
			if len(blocks) > 0 { // a tool may have nothing to say
				result["content"] = blocks
			}
			blocks = []object{result}
		default:
			return nil, &InvalidError{where + ".role", fmt.Sprintf("role %q is not supported", m.Role)}
		}
		if len(blocks) == 0 {
			continue
		}
		// All results of parallel tool calls must arrive in one user turn.
		if n := len(out.Messages); n > 0 && out.Messages[n-1].Role == role {
			out.Messages[n-1].Content = append(out.Messages[n-1].Content, blocks...)
		} else {
			out.Messages = append(out.Messages, turn{role, blocks})
		}
	}
	out.System = strings.Join(system, "\n\n")

	if !isNull(in.Stop) {
		var one string
		if json.Unmarshal(in.Stop, &one) == nil {
			out.Stop = []string{one}
		} else if json.Unmarshal(in.Stop, &out.Stop) != nil {
			return nil, &InvalidError{"stop", "stop must be a string or a list of strings"}
		}
	}
	for i, t := range in.Tools {
		if t.Type != "function" {
			return nil, &InvalidError{fmt.Sprintf("tools[%d]", i), "only function tools are supported"}
		}
		schema := t.Function.Parameters
		if isNull(schema) {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, tool{t.Function.Name, t.Function.Description, schema})
	}
	if len(out.Tools) > 0 {
		choice, err := toolChoice(in.ToolChoice)
		if err != nil {
			return nil, err
		}
		if in.Parallel != nil && !*in.Parallel && choice["type"] != "none" {
			choice["disable_parallel_tool_use"] = true
		}
		out.ToolChoice = choice
	}
	return out, nil
}

func toolChoice(raw json.RawMessage) (object, error) {
	if isNull(raw) {
		return object{"type": "auto"}, nil
	}
	var name string
	if json.Unmarshal(raw, &name) == nil {
		switch name {
		case "auto", "none":
			return object{"type": name}, nil
		case "required":
			return object{"type": "any"}, nil
		}
	}
	var named struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &named) == nil && named.Function.Name != "" {
		return object{"type": "tool", "name": named.Function.Name}, nil
	}
	return nil, &InvalidError{"tool_choice", "tool_choice is not supported in this form"}
}

func contentBlocks(raw json.RawMessage, where string) ([]object, error) {
	if isNull(raw) {
		return nil, nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if text == "" {
			return nil, nil // Anthropic refuses empty text blocks
		}
		return []object{{"type": "text", "text": text}}, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return nil, &InvalidError{where + ".content", "content must be a string or a list of parts"}
	}
	var blocks []object
	for _, part := range parts {
		switch part.Type {
		case "text":
			if part.Text != "" {
				blocks = append(blocks, object{"type": "text", "text": part.Text})
			}
		case "image_url":
			source := object{"type": "url", "url": part.ImageURL.URL}
			if rest, inline := strings.CutPrefix(part.ImageURL.URL, "data:"); inline {
				media, data, ok := strings.Cut(rest, ";base64,")
				if !ok {
					return nil, &InvalidError{where + ".content", "an inline image must be a base64 data URL"}
				}
				source = object{"type": "base64", "media_type": media, "data": data}
			}
			blocks = append(blocks, object{"type": "image", "source": source})
		default:
			return nil, &InvalidError{where + ".content", fmt.Sprintf("content of type %q is not supported by this model", part.Type)}
		}
	}
	return blocks, nil
}

// Anthropic counts tokens of its prompt cache apart from input_tokens.
type anthropicUsage struct {
	Input      int `json:"input_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
	Output     int `json:"output_tokens"`
}

func (u anthropicUsage) usage() Usage {
	return Usage{Prompt: u.Input + u.CacheRead + u.CacheWrite, Cached: u.CacheRead, Completion: u.Output}
}

func finishReason(stop string) string {
	switch stop {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	}
	return "stop"
}

func (p *Anthropic) Complete(ctx context.Context, r Request) (Response, error) {
	req, err := translate(r)
	if err != nil {
		return Response{}, err
	}
	b, err := p.http.postJSON(ctx, "/v1/messages", encode(req))
	if err != nil {
		return Response{}, err
	}
	var in struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string         `json:"stop_reason"`
		Usage      anthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(b, &in); err != nil {
		return Response{}, fmt.Errorf("read answer: %w", err)
	}
	var (
		text  strings.Builder
		calls []object
	)
	for _, c := range in.Content {
		switch c.Type {
		case "text":
			text.WriteString(c.Text)
		case "tool_use":
			calls = append(calls, object{"id": c.ID, "type": "function",
				"function": object{"name": c.Name, "arguments": string(c.Input)}})
		}
	}
	message := object{"role": "assistant", "content": text.String()}
	if len(calls) > 0 {
		message["tool_calls"] = calls
		if text.Len() == 0 {
			message["content"] = nil
		}
	}
	u := in.Usage.usage()
	return Response{completion(in.ID, in.Model, message, finishReason(in.StopReason), u), &u}, nil
}

func (p *Anthropic) Stream(ctx context.Context, r Request, emit func(Chunk) error) (*Usage, error) {
	req, err := translate(r)
	if err != nil {
		return nil, err
	}
	req.Stream = true
	t := streamTranslator{emit: emit, created: time.Now().Unix(), includeUsage: r.IncludeUsage, toolIndex: map[int]int{}}
	err = p.http.postStream(ctx, "/v1/messages", encode(req), t.event)
	if !t.finished {
		// The output count comes with the last event but one. Before that only
		// the prompt is known, and an estimate of the whole is more honest.
		return nil, err
	}
	u := t.usage.usage()
	return &u, err
}

// streamTranslator turns Messages API events into chat.completion.chunk objects.
type streamTranslator struct {
	emit         func(Chunk) error
	id, model    string
	created      int64
	includeUsage bool
	usage        anthropicUsage
	finished     bool        // message_delta with the final usage was seen
	toolIndex    map[int]int // content block -> position in tool_calls
	emptyTool    bool        // the open tool call has no arguments so far
}

func (t *streamTranslator) event(data []byte) (done bool, err error) {
	var e struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string         `json:"id"`
			Model string         `json:"model"`
			Usage anthropicUsage `json:"usage"`
		} `json:"message"`
		ContentBlock struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage json.RawMessage `json:"usage"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return false, fmt.Errorf("read stream: %w", err)
	}

	switch e.Type {
	case "message_start":
		t.id, t.model, t.usage = e.Message.ID, e.Message.Model, e.Message.Usage
		return false, t.send(object{"role": "assistant", "content": ""}, nil, "")

	case "content_block_start":
		if e.ContentBlock.Type != "tool_use" {
			return false, nil
		}
		n := len(t.toolIndex)
		t.toolIndex[e.Index], t.emptyTool = n, true
		return false, t.send(object{"tool_calls": []object{{"index": n, "id": e.ContentBlock.ID, "type": "function",
			"function": object{"name": e.ContentBlock.Name, "arguments": ""}}}}, nil, e.ContentBlock.Name)

	case "content_block_delta":
		switch e.Delta.Type {
		case "text_delta":
			return false, t.send(object{"content": e.Delta.Text}, nil, e.Delta.Text)
		case "input_json_delta":
			if e.Delta.PartialJSON == "" {
				return false, nil
			}
			t.emptyTool = false
			return false, t.arguments(e.Index, e.Delta.PartialJSON)
		}

	case "content_block_stop":
		// A call without arguments streams none, but clients parse the string.
		if _, isTool := t.toolIndex[e.Index]; isTool && t.emptyTool {
			t.emptyTool = false
			return false, t.arguments(e.Index, "{}")
		}

	case "message_delta":
		// Counts are totals, and only those that are present replace earlier ones.
		if !isNull(e.Usage) {
			if err := json.Unmarshal(e.Usage, &t.usage); err != nil {
				return false, fmt.Errorf("read stream usage: %w", err)
			}
		}
		t.finished = true
		return false, t.send(object{}, finishReason(e.Delta.StopReason), "")

	case "message_stop":
		if t.includeUsage {
			return true, t.emit(Chunk{Data: usageChunk(t.id, t.model, t.created, t.usage.usage())})
		}
		return true, nil

	case "error":
		if t.id == "" { // nothing was generated yet: treat it like an error status
			return false, &StatusError{Status: http.StatusBadGateway, Message: e.Error.Message}
		}
		return false, &midStreamError{&StatusError{Status: http.StatusBadGateway, Message: e.Error.Message}}
	}
	return false, nil // ping, thinking and whatever is added later
}

func (t *streamTranslator) arguments(block int, part string) error {
	n, ok := t.toolIndex[block]
	if !ok {
		return errors.New("read stream: arguments for a tool call that never began")
	}
	return t.send(object{"tool_calls": []object{{"index": n, "function": object{"arguments": part}}}}, nil, part)
}

func (t *streamTranslator) send(delta object, finish any, text string) error {
	return t.emit(Chunk{newChunk(t.id, t.model, t.created, delta, finish), text})
}
