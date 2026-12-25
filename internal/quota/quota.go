// Package quota decides whether a key may send one more request.
//
// The size of an answer is known only when it is over, so every request first
// reserves the most it could use and later settles for what it did use. Without
// the reservation, twenty parallel requests would all see the same "1 cent left"
// and all pass.
package quota

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/kasidit-wansudon/llm-gateway/internal/usd"
)

const window = time.Minute

// Limits of one key. Zero RPM or TPM means unlimited, a nil Budget likewise.
type Limits struct {
	RPM    int
	TPM    int
	Budget *usd.Amount // per calendar month, UTC
}

// Reason says which limit refused a request.
type Reason string

const (
	Requests Reason = "requests per minute"
	Tokens   Reason = "tokens per minute"
	TooLarge Reason = "request larger than the tokens-per-minute limit"
	Budget   Reason = "monthly budget"
)

// Denied is the error of a refused request.
type Denied struct {
	Reason     Reason
	RetryAfter time.Duration // 0: waiting a few seconds does not help
}

func (d *Denied) Error() string { return "limit reached: " + string(d.Reason) }

// SpentFunc returns what a key has spent since the given start of a month. It is
// asked once per key and month; after that the Limiter keeps count itself.
type SpentFunc func(ctx context.Context, keyID int64, monthStart time.Time) (usd.Amount, error)

// Limiter is safe for concurrent use. Its state lives in this process.
type Limiter struct {
	now   func() time.Time
	spent SpentFunc

	mu   sync.Mutex
	keys map[int64]*account
}

type account struct {
	recent   []*entry // of the last minute, oldest first
	month    time.Time
	spent    usd.Amount
	reserved usd.Amount
}

type entry struct {
	at     time.Time
	tokens int
}

func New(spent SpentFunc, now func() time.Time) *Limiter {
	return &Limiter{now: now, spent: spent, keys: map[int64]*account{}}
}

// Reservation must be settled exactly once; further calls do nothing.
type Reservation struct {
	At time.Time

	limiter *Limiter
	account *account
	entry   *entry
	month   time.Time
	cost    usd.Amount
	settled bool
}

// Reserve books one request with up to tokens tokens and up to cost dollars, or
// returns *Denied. A refused request does not count towards any limit.
func (l *Limiter) Reserve(ctx context.Context, keyID int64, lim Limits, tokens int, cost usd.Amount) (*Reservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()

	acc := l.keys[keyID]
	if acc == nil {
		acc = &account{}
		l.keys[keyID] = acc
	}
	acc.forget(now.Add(-window))

	if n := len(acc.recent); lim.RPM > 0 && n >= lim.RPM {
		return nil, &Denied{Requests, acc.recent[n-lim.RPM].at.Add(window).Sub(now)}
	}
	if lim.TPM > 0 {
		if tokens > lim.TPM {
			return nil, &Denied{Reason: TooLarge}
		}
		used := 0
		for _, e := range acc.recent {
			used += e.tokens
		}
		if used+tokens > lim.TPM {
			// Walk forward to the entry whose expiry makes enough room.
			for _, e := range acc.recent {
				if used -= e.tokens; used+tokens <= lim.TPM {
					return nil, &Denied{Tokens, e.at.Add(window).Sub(now)}
				}
			}
		}
	}

	month := MonthStart(now)
	if !acc.month.Equal(month) {
		spent, err := l.spent(ctx, keyID, month)
		if err != nil {
			return nil, fmt.Errorf("read spending of key %d: %w", keyID, err)
		}
		acc.month, acc.spent, acc.reserved = month, spent, 0
	}
	if lim.Budget != nil && acc.spent+acc.reserved+cost > *lim.Budget {
		return nil, &Denied{Reason: Budget}
	}

	e := &entry{at: now, tokens: tokens}
	acc.recent = append(acc.recent, e)
	acc.reserved += cost
	return &Reservation{At: now, limiter: l, account: acc, entry: e, month: month, cost: cost}, nil
}

// Settle replaces the reserved amounts by the real ones.
func (r *Reservation) Settle(tokens int, cost usd.Amount) {
	r.limiter.mu.Lock()
	defer r.limiter.mu.Unlock()
	if r.settled {
		return
	}
	r.settled = true
	r.entry.tokens = tokens
	// A request that began last month is paid from last month's budget.
	if r.account.month.Equal(r.month) {
		r.account.reserved -= r.cost
		r.account.spent += cost
	}
}

func (a *account) forget(before time.Time) {
	i := 0
	for i < len(a.recent) && !a.recent[i].at.After(before) {
		i++
	}
	if i > 0 {
		a.recent = append(a.recent[:0:0], a.recent[i:]...)
	}
}

// MonthStart is midnight UTC on the first day of t's month.
func MonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}
