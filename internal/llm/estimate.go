package llm

import (
	"encoding/json"
	"unicode/utf8"
)

// A picture, sound or file inside a prompt counts as this many tokens. Its
// base64 text says nothing about what the provider will charge.
const attachmentTokens = 1500

// EstimateTokens guesses the size of a prompt from its JSON. It is no tokenizer:
// four ASCII characters or one other character per token, plus a little for
// every message. It is used for reservations and when a provider reports nothing.
func EstimateTokens(fields ...json.RawMessage) int {
	n := 0
	for _, raw := range fields {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			n += weigh(v)
		}
	}
	return n
}

func weigh(v any) (n int) {
	switch v := v.(type) {
	case string:
		return TextTokens(v)
	case float64:
		return 1 // embeddings accept lists of token numbers
	case []any:
		for _, item := range v {
			n += weigh(item)
		}
	case map[string]any:
		if _, isMessage := v["role"]; isMessage {
			n += 4
		}
		for name, item := range v {
			switch name {
			case "image_url", "input_audio", "file":
				n += attachmentTokens
			default:
				n += weigh(item)
			}
		}
	}
	return n
}

// TextTokens is the same guess for plain text.
func TextTokens(s string) int {
	ascii, other := 0, 0
	for _, r := range s {
		if r < utf8.RuneSelf {
			ascii++
		} else {
			other++
		}
	}
	return (ascii+3)/4 + other
}
