package usd

import (
	"encoding/json"
	"testing"
)

func amount(t *testing.T, s string) Amount {
	t.Helper()
	a, err := Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestTenCentsStayTenCents(t *testing.T) {
	var sum Amount
	for range 10 {
		sum += amount(t, "0.1")
	}
	if sum != Dollar { // 0.1 added ten times in float64 is 0.9999999999999999
		t.Fatalf("got %s", sum)
	}
}

func TestParseRefuses(t *testing.T) {
	for _, s := range []string{"", "-1", "1/3", "0x10", "ten", "1e30", "0.0000000001", `"5"`, "null"} {
		if a, err := Parse(s); err == nil {
			t.Errorf("%q was read as %s", s, a)
		}
	}
}

func TestJSONIsExact(t *testing.T) {
	var a Amount
	if err := json.Unmarshal([]byte("10.25"), &a); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]Amount{a, 1, 0, Dollar})
	if string(b) != "[10.25,0.000000001,0,1]" {
		t.Fatalf("got %s", b)
	}
}

func TestCost(t *testing.T) {
	cachedRate := amount(t, "0.10")
	p := Price{Input: amount(t, "2.00"), CachedInput: &cachedRate, Output: amount(t, "10.00")}
	// 600 * $2/M + 400 * $0.10/M + 50 * $10/M
	if got := p.Cost(1000, 400, 50); got.String() != "0.00174" {
		t.Errorf("with cached tokens: %s", got)
	}
	p.CachedInput = nil
	if got := p.Cost(1000, 400, 50); got.String() != "0.0025" {
		t.Errorf("without a cached price: %s", got)
	}
	// One token at $0.0001 per million is a tenth of a nano-dollar. Rounding down
	// would make any number of such requests free.
	tiny := Price{Input: amount(t, "0.0001")}
	if got := tiny.Cost(1, 0, 0); got != 1 {
		t.Errorf("rounded to %d", got)
	}
	// 10 million tokens at $1000 per million overflow a plain int64 product.
	huge := Price{Output: 1000 * Dollar}
	if got := huge.Cost(0, 0, 10_000_000); got != 10_000*Dollar {
		t.Errorf("huge: %s", got)
	}
}
