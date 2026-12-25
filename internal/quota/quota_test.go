package quota

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kasidit-wansudon/llm-gateway/internal/usd"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newLimiter(at string) (*Limiter, *clock, map[string]usd.Amount) {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		panic(err)
	}
	c, ledger := &clock{t}, map[string]usd.Amount{}
	return New(func(_ context.Context, _ int64, month time.Time) (usd.Amount, error) {
		return ledger[month.Format("2006-01")], nil
	}, c.now), c, ledger
}

func denied(t *testing.T, err error, want Reason) *Denied {
	t.Helper()
	var d *Denied
	if !errors.As(err, &d) || d.Reason != want {
		t.Fatalf("got %v, want a denial because of %s", err, want)
	}
	return d
}

func mustReserve(t *testing.T, l *Limiter, lim Limits, tokens int, cost usd.Amount) *Reservation {
	t.Helper()
	r, err := l.Reserve(t.Context(), 1, lim, tokens, cost)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParallelRequestsCannotShareTheLastDollar(t *testing.T) {
	l, _, _ := newLimiter("2026-04-10T12:00:00Z")
	budget := usd.Dollar
	var passed atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			r, err := l.Reserve(t.Context(), 1, Limits{Budget: &budget}, 10, usd.Dollar/10)
			if err != nil {
				return
			}
			passed.Add(1)
			r.Settle(10, usd.Dollar/10)
		})
	}
	wg.Wait()
	if n := passed.Load(); n != 10 {
		t.Fatalf("%d requests of $0.10 passed a budget of $1", n)
	}
}

func TestWindowSlides(t *testing.T) {
	l, c, _ := newLimiter("2026-04-10T12:00:50Z")
	lim := Limits{RPM: 2}
	mustReserve(t, l, lim, 0, 0)
	c.advance(20 * time.Second)
	mustReserve(t, l, lim, 0, 0)

	// A counter per clock minute would start again at 12:01:00 and let this in.
	c.advance(10 * time.Second)
	_, err := l.Reserve(t.Context(), 1, lim, 0, 0)
	if d := denied(t, err, Requests); d.RetryAfter != 30*time.Second {
		t.Fatalf("retry after %s, want 30s", d.RetryAfter)
	}
	c.advance(30 * time.Second)
	mustReserve(t, l, lim, 0, 0)
	_, err = l.Reserve(t.Context(), 1, lim, 0, 0)
	denied(t, err, Requests)
}

func TestTokensWaitForEnoughRoom(t *testing.T) {
	l, c, _ := newLimiter("2026-04-10T12:00:00Z")
	lim := Limits{TPM: 100}
	for _, tokens := range []int{10, 50, 40} {
		mustReserve(t, l, lim, tokens, 0)
		c.advance(10 * time.Second)
	}
	// At 12:00:30. The 10 tokens that expire first are not enough for 30 more;
	// the 50 after them are, and they expire at 12:01:10.
	_, err := l.Reserve(t.Context(), 1, lim, 30, 0)
	if d := denied(t, err, Tokens); d.RetryAfter != 40*time.Second {
		t.Fatalf("retry after %s, want 40s", d.RetryAfter)
	}
	_, err = l.Reserve(t.Context(), 1, lim, 101, 0)
	if d := denied(t, err, TooLarge); d.RetryAfter != 0 {
		t.Fatal("waiting never helps a request that is too large")
	}
}

func TestSettleGivesBackWhatWasNotUsed(t *testing.T) {
	l, _, _ := newLimiter("2026-04-10T12:00:00Z")
	budget := usd.Dollar
	lim := Limits{TPM: 100, Budget: &budget}
	r := mustReserve(t, l, lim, 100, usd.Dollar)
	r.Settle(30, usd.Dollar/4)
	r.Settle(0, 0) // a second call must not refund again
	mustReserve(t, l, lim, 70, usd.Dollar*3/4)
	_, err := l.Reserve(t.Context(), 1, lim, 1, 0)
	denied(t, err, Tokens)
}

func TestKeysDoNotShareLimits(t *testing.T) {
	l, _, _ := newLimiter("2026-04-10T12:00:00Z")
	mustReserve(t, l, Limits{RPM: 1}, 0, 0)
	if _, err := l.Reserve(t.Context(), 2, Limits{RPM: 1}, 0, 0); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetSurvivesRestartAndEndsWithTheMonth(t *testing.T) {
	l, c, ledger := newLimiter("2026-04-30T23:59:59Z")
	ledger["2026-04"] = usd.Dollar * 9 / 10 // spent before this process began
	budget := usd.Dollar
	lim := Limits{Budget: &budget}
	_, err := l.Reserve(t.Context(), 1, lim, 0, usd.Dollar/5)
	denied(t, err, Budget)

	late := mustReserve(t, l, lim, 0, usd.Dollar/10)
	c.advance(2 * time.Second) // May
	mustReserve(t, l, lim, 0, usd.Dollar*9/10)
	// April's request ends in May. It must neither cost May anything nor free
	// a reservation that May never had.
	late.Settle(0, usd.Dollar/20)
	mustReserve(t, l, lim, 0, usd.Dollar/10)
	_, err = l.Reserve(t.Context(), 1, lim, 0, 1)
	denied(t, err, Budget)
}

func TestUnreadableLedgerRefuses(t *testing.T) {
	broken := errors.New("disk gone")
	l := New(func(context.Context, int64, time.Time) (usd.Amount, error) { return 0, broken }, time.Now)
	for range 2 { // also the second time
		if _, err := l.Reserve(t.Context(), 1, Limits{}, 0, 0); !errors.Is(err, broken) {
			t.Fatalf("got %v", err)
		}
	}
}
