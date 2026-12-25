package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/kasidit-wansudon/llm-gateway/internal/usd"
)

func TestUsageBelongsToOneKeyAndOneMonth(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "a file?name#with%signs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	may := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	june := may.AddDate(0, 1, 0)
	for _, name := range []string{"a", "b"} {
		if _, err := s.CreateKey(ctx, &Key{Name: name, CreatedAt: may}); err != nil {
			t.Fatal(err)
		}
	}
	for i, e := range []Entry{
		{KeyID: 1, At: may.Add(-time.Millisecond)}, // costs 1 nano-dollar, the next one 10 and so on
		{KeyID: 1, At: may},
		{KeyID: 1, At: june.Add(-time.Millisecond)},
		{KeyID: 1, At: june},
		{KeyID: 2, At: may},
	} {
		cost := usd.Amount([]int64{1, 10, 100, 1000, 10000}[i])
		e.Cost, e.Model = &cost, "m"
		if err := s.Log(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	if sum, err := s.Spent(ctx, 1, may); err != nil || sum != 1110 {
		t.Errorf("spent since May: %d, %v", sum, err)
	}
	rows, err := s.UsageBetween(ctx, 1, may, june)
	if err != nil || len(rows) != 1 || rows[0].Cost != 110 || rows[0].KeyName != "a" {
		t.Errorf("May of the first key: %+v, %v", rows, err)
	}
	if rows, _ := s.UsageBetween(ctx, 0, may, june); len(rows) != 2 || rows[1].Cost != 10000 {
		t.Errorf("May of all keys: %+v", rows)
	}
}

func TestARevokedKeyKeepsItsDate(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first := time.UnixMilli(1_800_000_000_000).UTC()
	secret, err := s.CreateKey(ctx, &Key{Name: "a", CreatedAt: first})
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []time.Time{first, first.Add(time.Hour)} {
		if err := s.RevokeKey(ctx, 1, at); err != nil {
			t.Fatal(err)
		}
	}
	if k, err := s.KeyBySecret(ctx, secret); err != nil || k.RevokedAt == nil || !k.RevokedAt.Equal(first) {
		t.Errorf("%+v, %v", k, err)
	}
}
