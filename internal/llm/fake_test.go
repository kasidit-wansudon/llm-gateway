package llm

import "testing"

func TestFakeKeepsToTheLimit(t *testing.T) {
	r := Request{MaxOutput: 3, Params: params(t, `{"messages":[{"role":"user","content":"one two three"}]}`)}
	text, finish, u := Fake{}.answer(r)
	if text != "You said: one " || finish != "length" || u.Completion != 3 {
		t.Errorf("%q, %s, %+v", text, finish, u)
	}
	r.MaxOutput = 5
	if text, finish, _ := (Fake{}).answer(r); text != "You said: one two three" || finish != "stop" {
		t.Errorf("%q, %s", text, finish)
	}
}
