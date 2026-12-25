package llm

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// Fake answers without a network: it repeats the last user message. It exists to
// try out keys, limits and budgets for free.
type Fake struct{ Delay time.Duration } // pause before every word of a stream

func (f Fake) answer(r Request) (string, string, Usage) {
	var messages []struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	json.Unmarshal(r.Params["messages"], &messages)
	text := "You said nothing."
	for _, m := range messages {
		if s, ok := m.Content.(string); ok && m.Role == "user" {
			text = "You said: " + s
		}
	}
	finish := "stop"
	words := strings.SplitAfter(text, " ")
	if r.MaxOutput > 0 && len(words) > r.MaxOutput {
		text, finish = strings.Join(words[:r.MaxOutput], ""), "length"
	}
	// One word is one token here, so that numbers are easy to check by hand.
	return text, finish, Usage{Prompt: EstimateTokens(r.Params["messages"]), Completion: len(strings.Fields(text))}
}

func (f Fake) Complete(ctx context.Context, r Request) (Response, error) {
	text, finish, u := f.answer(r)
	return Response{completion("fake", r.Model, object{"role": "assistant", "content": text}, finish, u), &u}, ctx.Err()
}

func (f Fake) Stream(ctx context.Context, r Request, emit func(Chunk) error) (*Usage, error) {
	text, finish, u := f.answer(r)
	now := time.Now().Unix()
	for _, word := range strings.SplitAfter(text, " ") {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.Delay):
		}
		if err := emit(Chunk{newChunk("fake", r.Model, now, object{"content": word}, nil), word}); err != nil {
			return nil, err
		}
	}
	if err := emit(Chunk{Data: newChunk("fake", r.Model, now, object{}, finish)}); err != nil {
		return &u, err
	}
	if r.IncludeUsage {
		return &u, emit(Chunk{Data: usageChunk("fake", r.Model, now, u)})
	}
	return &u, nil
}
