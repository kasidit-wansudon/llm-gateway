// Package llm talks to model providers. Every provider takes a request in the
// format of the OpenAI API and answers in it, whatever it speaks itself.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// Request is the client's JSON body, one entry per top-level field, so that
// fields this package does not know reach an OpenAI-compatible provider intact.
type Request struct {
	Model        string // the provider's name for the model
	Params       map[string]json.RawMessage
	MaxOutput    int  // most output tokens per answer; 0 only for embeddings
	IncludeUsage bool // the client wants the usage chunk at the end of a stream
}

// Usage is what the provider will bill. Cached is part of Prompt.
type Usage struct {
	Prompt, Cached, Completion int
}

// Response is a finished answer. Usage is nil if the provider sent none.
type Response struct {
	Body  json.RawMessage
	Usage *Usage
}

// Chunk is one chat.completion.chunk object. Text is the output it carries, for
// estimating the size of a stream that ends before its usage arrives.
type Chunk struct {
	Data json.RawMessage
	Text string
}

// Provider must be safe for concurrent use.
type Provider interface {
	Complete(ctx context.Context, r Request) (Response, error)

	// Stream calls emit for every chunk, in order, and stops when emit fails.
	// Usage is returned also together with an error if it is known by then.
	Stream(ctx context.Context, r Request, emit func(Chunk) error) (*Usage, error)
}

// Embedder is implemented by providers that have an embeddings endpoint.
type Embedder interface {
	Embed(ctx context.Context, r Request) (Response, error)
}

// Dropper is implemented by providers that cannot use every parameter. The
// names it returns are left out of the request; the client is told.
type Dropper interface {
	Dropped(r Request) []string
}

// StatusError means the provider refused or failed, and says so itself.
type StatusError struct {
	Status     int
	Message    string
	RetryAfter string
}

func (e *StatusError) Error() string { return fmt.Sprintf("provider: %d %s", e.Status, e.Message) }

// InvalidError means the request cannot be expressed for this provider. It was
// never sent.
type InvalidError struct{ Param, Message string }

func (e *InvalidError) Error() string { return e.Message }

// NothingBilled reports whether err proves that the provider did no work: it was
// not reached, or it answered with an error status. After a timeout or a broken
// connection nobody knows, and the answer is false.
func NothingBilled(err error) bool {
	var (
		status  *StatusError
		invalid *InvalidError
		network *net.OpError
	)
	return errors.As(err, &status) || errors.As(err, &invalid) ||
		errors.As(err, &network) && network.Op == "dial"
}

type object = map[string]any

func encode(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only maps, strings and numbers built in this package
	}
	return b
}

func newChunk(id, model string, created int64, delta object, finish any) json.RawMessage {
	return encode(object{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []object{{"index": 0, "delta": delta, "finish_reason": finish}},
	})
}

func usageChunk(id, model string, created int64, u Usage) json.RawMessage {
	return encode(object{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
		"choices": []object{}, "usage": u.object(),
	})
}

func (u Usage) object() object {
	return object{
		"prompt_tokens": u.Prompt, "completion_tokens": u.Completion, "total_tokens": u.Prompt + u.Completion,
		"prompt_tokens_details": object{"cached_tokens": u.Cached},
	}
}

func completion(id, model string, message object, finish string, u Usage) json.RawMessage {
	return encode(object{
		"id": id, "object": "chat.completion", "created": time.Now().Unix(), "model": model,
		"choices": []object{{"index": 0, "message": message, "finish_reason": finish}},
		"usage":   u.object(),
	})
}
