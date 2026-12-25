// Package usd holds money as whole nano-dollars. Budgets are sums of many tiny
// amounts, so floating point is not used anywhere on the way.
package usd

import (
	"fmt"
	"math/big"
	"strings"
)

// Amount is a number of nano-dollars (1 USD = 1e9).
type Amount int64

const Dollar Amount = 1_000_000_000

// Parse reads a plain decimal number of dollars such as "10" or "0.0125".
func Parse(s string) (Amount, error) {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(s))
	if !ok || strings.ContainsAny(s, "/_xXpP") {
		return 0, fmt.Errorf("%q is not an amount in USD", s)
	}
	r.Mul(r, big.NewRat(int64(Dollar), 1))
	if !r.IsInt() {
		return 0, fmt.Errorf("%q has more than 9 decimal places", s)
	}
	if r.Sign() < 0 || !r.Num().IsInt64() {
		return 0, fmt.Errorf("%q is out of range", s)
	}
	return Amount(r.Num().Int64()), nil
}

// String prints dollars without trailing zeros: 12500000 is "0.0125".
func (a Amount) String() string {
	sign := ""
	if a < 0 {
		sign, a = "-", -a
	}
	s := fmt.Sprintf("%s%d.%09d", sign, a/Dollar, a%Dollar)
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

func (a Amount) MarshalJSON() ([]byte, error) { return []byte(a.String()), nil }

func (a *Amount) UnmarshalJSON(b []byte) (err error) {
	*a, err = Parse(string(b))
	return err
}

// UnmarshalText is what the YAML decoder calls.
func (a *Amount) UnmarshalText(b []byte) (err error) {
	*a, err = Parse(string(b))
	return err
}

// Price is what a provider charges per one million tokens.
type Price struct {
	Input       Amount  `yaml:"input"`
	CachedInput *Amount `yaml:"cached_input"` // nil: same as Input
	Output      Amount  `yaml:"output"`
}

// Cost of one request, rounded up to the next nano-dollar. cached is the part of
// prompt that the provider read from its own prompt cache.
func (p Price) Cost(prompt, cached, completion int) Amount {
	cached = min(cached, prompt)
	cachedRate := p.Input
	if p.CachedInput != nil {
		cachedRate = *p.CachedInput
	}
	total := new(big.Int)
	for _, part := range []struct {
		tokens int
		rate   Amount
	}{{prompt - cached, p.Input}, {cached, cachedRate}, {completion, p.Output}} {
		total.Add(total, new(big.Int).Mul(big.NewInt(int64(part.tokens)), big.NewInt(int64(part.rate))))
	}
	million := big.NewInt(1_000_000)
	total.Add(total, big.NewInt(999_999)).Quo(total, million)
	return Amount(total.Int64())
}
