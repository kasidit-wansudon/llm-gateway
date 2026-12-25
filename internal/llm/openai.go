package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"time"
)

// OpenAI speaks to every server with an OpenAI-compatible API: OpenAI itself,
// Groq, Ollama and others. Requests and answers pass through nearly untouched.
type OpenAI struct {
	http endpoint
	// The parameter that limits the output. OpenAI wants max_completion_tokens,
	// Ollama only knows max_tokens.
	maxTokensParam string
}

func NewOpenAI(baseURL, apiKey, maxTokensParam string, idle time.Duration) *OpenAI {
	h := http.Header{}
	if apiKey != "" {
		h.Set("Authorization", "Bearer "+apiKey)
	}
	return &OpenAI{newEndpoint(baseURL, h, idle), maxTokensParam}
}

type openAIUsage struct {
	Prompt     int `json:"prompt_tokens"`
	Completion int `json:"completion_tokens"`
	Details    struct {
		Cached int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *openAIUsage) usage() *Usage {
	if u == nil {
		return nil
	}
	return &Usage{Prompt: u.Prompt, Cached: u.Details.Cached, Completion: u.Completion}
}

func (p *OpenAI) body(r Request) map[string]json.RawMessage {
	body := map[string]json.RawMessage{}
	maps.Copy(body, r.Params)
	body["model"] = encode(r.Model)
	if r.MaxOutput > 0 {
		// Under the name this server obeys, whichever one the client has used.
		delete(body, "max_tokens")
		delete(body, "max_completion_tokens")
		body[p.maxTokensParam] = encode(r.MaxOutput)
	}
	return body
}

func isNull(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

func (p *OpenAI) Complete(ctx context.Context, r Request) (Response, error) {
	return p.call(ctx, "/chat/completions", p.body(r))
}

func (p *OpenAI) Embed(ctx context.Context, r Request) (Response, error) {
	return p.call(ctx, "/embeddings", p.body(r))
}

func (p *OpenAI) call(ctx context.Context, path string, body map[string]json.RawMessage) (Response, error) {
	b, err := p.http.postJSON(ctx, path, encode(body))
	if err != nil {
		return Response{}, err
	}
	var answer struct {
		Usage *openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal(b, &answer); err != nil {
		return Response{}, fmt.Errorf("read answer: %w", err)
	}
	return Response{b, answer.Usage.usage()}, nil
}

func (p *OpenAI) Stream(ctx context.Context, r Request, emit func(Chunk) error) (*Usage, error) {
	body := p.body(r)
	// The gateway always needs the usage. If the client did not ask for it, the
	// extra chunk is held back below.
	options := map[string]json.RawMessage{}
	if raw := body["stream_options"]; !isNull(raw) {
		if err := json.Unmarshal(raw, &options); err != nil {
			return nil, &InvalidError{"stream_options", "stream_options must be an object"}
		}
	}
	options["include_usage"] = json.RawMessage("true")
	body["stream_options"] = encode(options)
	body["stream"] = json.RawMessage("true")

	var usage *Usage
	err := p.http.postStream(ctx, "/chat/completions", encode(body), func(data []byte) (bool, error) {
		if string(data) == "[DONE]" {
			return true, nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Function struct {
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *openAIUsage `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			return false, fmt.Errorf("read stream: %w", err)
		}
		if chunk.Error != nil {
			return false, &midStreamError{&StatusError{Status: http.StatusBadGateway, Message: chunk.Error.Message}}
		}
		if chunk.Usage != nil {
			usage = chunk.Usage.usage()
			if len(chunk.Choices) == 0 && !r.IncludeUsage {
				return false, nil
			}
		}
		var text strings.Builder
		for _, c := range chunk.Choices {
			text.WriteString(c.Delta.Content)
			for _, t := range c.Delta.ToolCalls {
				text.WriteString(t.Function.Arguments)
			}
		}
		return false, emit(Chunk{data, text.String()})
	})
	return usage, err
}

// midStreamError is an error the provider reports after it began to answer. It
// hides the StatusError from NothingBilled, because work was done.
type midStreamError struct{ cause *StatusError }

func (e *midStreamError) Error() string { return "stream broke off: " + e.cause.Message }
