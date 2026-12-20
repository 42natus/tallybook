package settle

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestDefaultJitter pins defaultJitter, the +/-20% jitter RetryOptions
// resolves to when Jitter is left nil. Every other retry test overrides
// Jitter with identityJitter for deterministic delays, so nothing else
// exercises the real thing. It has no error return; its two branches are
// the non-positive short-circuit and the jittered result.
func TestDefaultJitter(t *testing.T) {
	tests := []struct {
		name string
		in   time.Duration
		// zero is true when the result must be exactly 0; otherwise it must
		// land within [0.8*in, 1.2*in].
		zero bool
	}{
		{name: "zero delay stays zero", in: 0, zero: true},
		{name: "negative delay clamps to zero", in: -5 * time.Second, zero: true},
		{name: "smallest positive delay", in: time.Nanosecond},
		{name: "initial default delay", in: 2 * time.Second},
		{name: "tightened default delay", in: 15 * time.Second},
		{name: "max default delay", in: 2 * time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// defaultJitter draws from math/rand, so sample it enough times
			// to make an out-of-bounds factor overwhelmingly likely to show.
			for i := 0; i < 1000; i++ {
				got := defaultJitter(tc.in)
				if tc.zero {
					if got != 0 {
						t.Fatalf("defaultJitter(%v) = %v, want 0", tc.in, got)
					}
					continue
				}
				lo := time.Duration(float64(tc.in) * 0.8)
				hi := time.Duration(float64(tc.in) * 1.2)
				if got < lo || got > hi {
					t.Fatalf("defaultJitter(%v) = %v, want within [%v, %v]", tc.in, got, lo, hi)
				}
			}
		})
	}

	t.Run("actually varies the delay", func(t *testing.T) {
		// A jitter that always returned its input would satisfy the bounds
		// above while defeating the point of jitter (§6: "exponential
		// backoff with jitter"). 1000 draws all equal is not plausible for
		// a real +/-20% spread over a 2-minute delay.
		first := defaultJitter(2 * time.Minute)
		for i := 0; i < 1000; i++ {
			if defaultJitter(2*time.Minute) != first {
				return
			}
		}
		t.Fatalf("defaultJitter(2m) returned %v on 1001 consecutive calls; want a jittered spread", first)
	})
}

// TestRealSleep pins realSleep, the context-aware sleep RetryOptions
// resolves to when Sleep is left nil. It must return nil once the delay
// elapses, and the context's own error — unwrapped, so callers can match
// it with errors.Is — the moment ctx is done, without waiting out the
// rest of the delay.
func TestRealSleep(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()

	tests := []struct {
		name string
		ctx  func(t *testing.T) context.Context
		d    time.Duration
		// minElapsed is the least time realSleep must have waited;
		// maxElapsed bounds how long a cancelled sleep may take to notice.
		minElapsed time.Duration
		maxElapsed time.Duration
		wantErr    error
	}{
		{
			name:       "timer elapses",
			ctx:        func(*testing.T) context.Context { return context.Background() },
			d:          20 * time.Millisecond,
			minElapsed: 20 * time.Millisecond,
			maxElapsed: 5 * time.Second,
		},
		{
			name:       "zero delay returns at once",
			ctx:        func(*testing.T) context.Context { return context.Background() },
			d:          0,
			maxElapsed: 5 * time.Second,
		},
		{
			name: "context already cancelled",
			ctx: func(*testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			d:          time.Hour,
			maxElapsed: 5 * time.Second,
			wantErr:    context.Canceled,
		},
		{
			name: "context cancelled mid-sleep",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				timer := time.AfterFunc(20*time.Millisecond, cancel)
				t.Cleanup(func() { timer.Stop(); cancel() })
				return ctx
			},
			d:          time.Hour,
			minElapsed: 20 * time.Millisecond,
			maxElapsed: 5 * time.Second,
			wantErr:    context.Canceled,
		},
		{
			name:       "context deadline already passed",
			ctx:        func(*testing.T) context.Context { return expired },
			d:          time.Hour,
			maxElapsed: 5 * time.Second,
			wantErr:    context.DeadlineExceeded,
		},
		{
			name: "context deadline passes mid-sleep",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				t.Cleanup(cancel)
				return ctx
			},
			d:          time.Hour,
			minElapsed: 20 * time.Millisecond,
			maxElapsed: 5 * time.Second,
			wantErr:    context.DeadlineExceeded,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := tc.ctx(t)
			start := time.Now()
			err := realSleep(ctx, tc.d)
			elapsed := time.Since(start)

			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("realSleep(%v) returned unexpected error: %v", tc.d, err)
				}
			} else if !errors.Is(err, tc.wantErr) {
				t.Fatalf("realSleep(%v) error = %v, want errors.Is %v", tc.d, err, tc.wantErr)
			}
			if elapsed < tc.minElapsed {
				t.Errorf("realSleep(%v) returned after %v, want at least %v", tc.d, elapsed, tc.minElapsed)
			}
			if elapsed > tc.maxElapsed {
				t.Errorf("realSleep(%v) returned after %v, want at most %v", tc.d, elapsed, tc.maxElapsed)
			}
		})
	}
}
