package config

import (
	"os"
	"strings"
	"testing"
)

func noEnv(string) (string, bool) { return "", false }

func TestShippedFilesAreValid(t *testing.T) {
	for _, name := range []string{"gateway.demo.yaml", "gateway.example.yaml"} {
		data, err := os.ReadFile("../../" + name)
		if err != nil {
			t.Fatal(err)
		}
		c, err := Parse(data, func(string) (string, bool) { return "a-value-from-the-environment", true })
		if err != nil {
			t.Errorf("%s: %v", name, err)
		} else if c.Routing[0].Price == nil || c.Routing[0].Price.Output == 0 {
			t.Errorf("%s: the price was not read", name)
		}
	}
}

func TestMistakesAreFoundAtStart(t *testing.T) {
	const good = `
server: { admin_token: "0123456789abcdef" }
providers: { p: { type: openai, api_key: "x" } }
routing: [ { model: m, provider: p } ]
`
	if _, err := Parse([]byte(good), noEnv); err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]struct{ old, new, want string }{
		"a misspelt field":    {"provider: p }", "provider: p, prize: { input: 1 } }", "prize"},
		"a missing secret":    {`api_key: "x"`, `api_key: "${NOT_SET}"`, "NOT_SET"},
		"no admin token":      {"0123456789abcdef", "", "admin_token"},
		"an unknown provider": {"provider: p }", "provider: q }", `"q"`},
		"a model listed twice": {"[ { model: m, provider: p } ]",
			"[ { model: m, provider: p }, { model: m, provider: p } ]", "twice"},
		"a negative price": {"provider: p }", "provider: p, price: { input: -1, output: 1 } }", "range"},
	} {
		_, err := Parse([]byte(strings.Replace(good, c.old, c.new, 1)), noEnv)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got error %v, want it to mention %s", what, err, c.want)
		}
	}
}
