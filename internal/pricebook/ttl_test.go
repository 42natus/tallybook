package pricebook

import (
	"context"
	"testing"
	"time"
)

// TestSource_TTL covers TTL across every way NewSource can arrive at the
// freshness window it reports. TTL has no error return; what it can get
// wrong is reporting a window other than the one the staleness check and
// Run's ticker actually use — the collector logs it as the refresh loop's
// interval at startup.
func TestSource_TTL(t *testing.T) {
	tests := []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{
			// Zero is the documented "not set" value.
			name: "zero means DefaultTTL",
			ttl:  0,
			want: DefaultTTL,
		},
		{
			// A negative TTL would make every cached catalog stale and
			// panic Run's time.NewTicker, so NewSource treats it as unset
			// rather than honouring it.
			name: "negative means DefaultTTL",
			ttl:  -time.Second,
			want: DefaultTTL,
		},
		{
			name: "a positive TTL is kept as given",
			ttl:  90 * time.Second,
			want: 90 * time.Second,
		},
		{
			name: "the smallest positive TTL is kept as given",
			ttl:  time.Nanosecond,
			want: time.Nanosecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source, err := NewSource(Config{
				Book:  newFakeBook(),
				Fetch: func(context.Context, string) ([]byte, error) { return nil, nil },
				TTL:   tt.ttl,
			})
			if err != nil {
				t.Fatalf("NewSource returned unexpected error: %v", err)
			}
			if got := source.TTL(); got != tt.want {
				t.Errorf("TTL() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestSource_TTL_DrivesStaleness pins that the window TTL reports is the
// one the cache actually honours: a catalog is fresh one tick before TTL
// has elapsed and stale from the moment it has.
func TestSource_TTL_DrivesStaleness(t *testing.T) {
	doc := scheduleDoc("1000")
	book := newFakeBook(published(1, 1000, doc, "https://example.com/schedule.json"))

	now := time.Unix(1_700_000_000, 0)
	source, err := NewSource(Config{
		Book:  book,
		Fetch: func(context.Context, string) ([]byte, error) { return doc, nil },
		TTL:   time.Minute,
		Now:   func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewSource returned unexpected error: %v", err)
	}
	if _, err := source.CatalogFor(context.Background(), testOperator); err != nil {
		t.Fatalf("CatalogFor returned unexpected error: %v", err)
	}
	entry := source.entryFor(testOperator)

	tests := []struct {
		name      string
		elapsed   time.Duration
		wantStale bool
	}{
		{name: "just loaded", elapsed: 0, wantStale: false},
		{name: "one nanosecond short of TTL", elapsed: source.TTL() - time.Nanosecond, wantStale: false},
		{name: "exactly TTL", elapsed: source.TTL(), wantStale: true},
		{name: "past TTL", elapsed: 2 * source.TTL(), wantStale: true},
	}
	loadedAt := now
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now = loadedAt.Add(tt.elapsed)
			if got := source.stale(entry); got != tt.wantStale {
				t.Errorf("stale after %v with TTL %v = %v, want %v", tt.elapsed, source.TTL(), got, tt.wantStale)
			}
		})
	}
}
