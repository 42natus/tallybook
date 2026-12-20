package meter

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// cancelAfterUniqueViolation is a pgx.QueryTracer that, once a query on its
// pool ends in a unique violation (23505), hands the next query a context
// that is already cancelled. recordAttempt's race-loser branch looks the
// competing attempt up straight after its INSERT collides; this is how a
// test makes exactly that lookup fail, against real Postgres, without
// touching the INSERT that precedes it.
type cancelAfterUniqueViolation struct {
	armed atomic.Bool
}

func (c *cancelAfterUniqueViolation) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	if c.armed.CompareAndSwap(true, false) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return cancelled
	}
	return ctx
}

func (c *cancelAfterUniqueViolation) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	var pgErr *pgconn.PgError
	if errors.As(data.Err, &pgErr) && pgErr.Code == "23505" {
		c.armed.Store(true)
	}
}

// insertAttemptRow seeds an anchor_attempts row for periodID directly, the
// way a concurrent or earlier AnchorPeriod would have left it.
func insertAttemptRow(t *testing.T, pool *pgxpool.Pool, periodID int64, status string) int64 {
	t.Helper()
	var id int64
	var err error
	switch status {
	case "confirmed":
		err = pool.QueryRow(context.Background(),
			`INSERT INTO anchor_attempts (period_id, status, statement_seq, confirmed_at)
			 VALUES ($1, 'confirmed', 7, now()) RETURNING id`, periodID).Scan(&id)
	default:
		err = pool.QueryRow(context.Background(),
			`INSERT INTO anchor_attempts (period_id, status) VALUES ($1, $2) RETURNING id`,
			periodID, status).Scan(&id)
	}
	if err != nil {
		t.Fatalf("insert %s anchor attempt for period %d: %v", status, periodID, err)
	}
	return id
}

// TestRecordAttempt covers every return of recordAttempt: the fresh insert,
// the race-loser branch's three outcomes (the competing attempt is still
// active, it was resolved before the lookup, or the lookup itself failed),
// and an INSERT that fails for a reason other than the one-active-attempt
// unique index.
func TestRecordAttempt(t *testing.T) {
	tests := []struct {
		name string
		// setup seeds the database and returns the period to record an
		// attempt for, plus the pool recordAttempt should run on (nil
		// means the untraced test pool).
		setup func(t *testing.T, pool *pgxpool.Pool) (periodID int64, run *pgxpool.Pool)
		// cancelled runs recordAttempt with an already-cancelled context.
		cancelled bool
		// checkErr asserts the returned error; nil means success is expected.
		checkErr func(t *testing.T, err error, periodID int64)
		// wantAttempts is how many anchor_attempts rows the period must have
		// afterwards, and wantLatest the status of the newest one.
		wantAttempts int
		wantLatest   string
	}{
		{
			name: "fresh period records a submitting attempt",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				return insertPeriodWithThreeRequests(t, pool), nil
			},
			wantAttempts: 1,
			wantLatest:   "submitting",
		},
		{
			// The unique index only covers submitting/confirmed rows, so a
			// failed attempt must never block its own retry.
			name: "earlier failed attempt does not block a new one",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				periodID := insertPeriodWithThreeRequests(t, pool)
				insertAttemptRow(t, pool, periodID, "failed")
				return periodID, nil
			},
			wantAttempts: 2,
			wantLatest:   "submitting",
		},
		{
			name: "competing submitting attempt is in flight",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				periodID := insertPeriodWithThreeRequests(t, pool)
				insertAttemptRow(t, pool, periodID, "submitting")
				return periodID, nil
			},
			checkErr: func(t *testing.T, err error, periodID int64) {
				t.Helper()
				if !errors.Is(err, ErrAnchorInFlight) {
					t.Fatalf("error = %v, want errors.Is ErrAnchorInFlight", err)
				}
			},
			wantAttempts: 1,
			wantLatest:   "submitting",
		},
		{
			// A confirmed attempt holds the same unique slot: the period is
			// already anchored on chain, so a second attempt must refuse
			// rather than risk a duplicate statement.
			name: "competing attempt already confirmed",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				periodID := insertPeriodWithThreeRequests(t, pool)
				insertAttemptRow(t, pool, periodID, "confirmed")
				return periodID, nil
			},
			checkErr: func(t *testing.T, err error, periodID int64) {
				t.Helper()
				if !errors.Is(err, ErrAnchorInFlight) {
					t.Fatalf("error = %v, want errors.Is ErrAnchorInFlight", err)
				}
			},
			wantAttempts: 1,
			wantLatest:   "confirmed",
		},
		{
			// The competitor that won the INSERT race marks its attempt
			// failed between our collision and our lookup. The lookup then
			// finds nothing active, so there is no in-flight attempt to
			// report — recordAttempt must return the collision itself rather
			// than ErrAnchorInFlight, and the caller's next try succeeds.
			name: "competing attempt resolved before the lookup",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				periodID := insertPeriodWithThreeRequests(t, pool)
				competitor := insertAttemptRow(t, pool, periodID, "submitting")
				hook := &uniqueViolationHook{fire: func(ctx context.Context) {
					if _, err := pool.Exec(ctx,
						`UPDATE anchor_attempts SET status = 'failed', failure_reason = 'lost race test' WHERE id = $1`,
						competitor); err != nil {
						t.Errorf("resolve competing attempt %d: %v", competitor, err)
					}
				}}
				return periodID, tracedPool(t, pool, hook)
			},
			checkErr: func(t *testing.T, err error, periodID int64) {
				t.Helper()
				if errors.Is(err, ErrAnchorInFlight) {
					t.Fatalf("error = %v, want the unique violation, not ErrAnchorInFlight", err)
				}
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
					t.Fatalf("error = %v, want a wrapped unique violation (23505)", err)
				}
				if !strings.Contains(err.Error(), "meter: anchor: record attempt for period") {
					t.Errorf("error = %q, want it to name the record-attempt step", err)
				}
			},
			wantAttempts: 1,
			wantLatest:   "failed",
		},
		{
			// The collision is detected, but looking up the competing
			// attempt fails. recordAttempt cannot tell whether an attempt is
			// in flight, so it must surface the lookup failure, never guess
			// ErrAnchorInFlight or report success.
			name: "lookup of the competing attempt fails",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				periodID := insertPeriodWithThreeRequests(t, pool)
				insertAttemptRow(t, pool, periodID, "submitting")
				return periodID, tracedPool(t, pool, &cancelAfterUniqueViolation{})
			},
			checkErr: func(t *testing.T, err error, periodID int64) {
				t.Helper()
				if errors.Is(err, ErrAnchorInFlight) {
					t.Fatalf("error = %v, want the lookup failure, not ErrAnchorInFlight", err)
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("error = %v, want errors.Is context.Canceled from the cancelled lookup", err)
				}
				if !strings.Contains(err.Error(), "meter: anchor: find active attempt for period") {
					t.Errorf("error = %q, want it to name the find-active-attempt step", err)
				}
			},
			wantAttempts: 1,
			wantLatest:   "submitting",
		},
		{
			// Any failure other than the one-active-attempt collision is
			// returned wrapped, without a lookup: here, a period that does
			// not exist trips anchor_attempts' foreign key.
			name: "period does not exist",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				return 987654321, nil
			},
			checkErr: func(t *testing.T, err error, periodID int64) {
				t.Helper()
				if errors.Is(err, ErrAnchorInFlight) {
					t.Fatalf("error = %v, want the foreign key violation, not ErrAnchorInFlight", err)
				}
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
					t.Fatalf("error = %v, want a wrapped foreign key violation (23503)", err)
				}
				if !strings.Contains(err.Error(), "meter: anchor: record attempt for period 987654321") {
					t.Errorf("error = %q, want it to name the period", err)
				}
			},
			wantAttempts: 0,
		},
		{
			name: "cancelled context",
			setup: func(t *testing.T, pool *pgxpool.Pool) (int64, *pgxpool.Pool) {
				return insertPeriodWithThreeRequests(t, pool), nil
			},
			cancelled: true,
			checkErr: func(t *testing.T, err error, periodID int64) {
				t.Helper()
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("error = %v, want errors.Is context.Canceled", err)
				}
				if !strings.Contains(err.Error(), "meter: anchor: record attempt for period") {
					t.Errorf("error = %q, want it to name the record-attempt step", err)
				}
			},
			wantAttempts: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := testMeterPool(t)
			periodID, run := tc.setup(t, pool)
			if run == nil {
				run = pool
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			id, err := NewAnchorer(run).recordAttempt(ctx, periodID)
			if tc.checkErr == nil {
				if err != nil {
					t.Fatalf("recordAttempt returned unexpected error: %v", err)
				}
				var status string
				var gotPeriod int64
				if err := pool.QueryRow(context.Background(),
					`SELECT period_id, status FROM anchor_attempts WHERE id = $1`, id).Scan(&gotPeriod, &status); err != nil {
					t.Fatalf("look up recorded attempt %d: %v", id, err)
				}
				if gotPeriod != periodID || status != "submitting" {
					t.Errorf("recorded attempt %d = (period %d, %s), want (period %d, submitting)", id, gotPeriod, status, periodID)
				}
			} else {
				if err == nil {
					t.Fatalf("recordAttempt returned id %d and nil error, want an error", id)
				}
				if id != 0 {
					t.Errorf("recordAttempt returned id %d alongside an error, want 0", id)
				}
				tc.checkErr(t, err, periodID)
			}

			latest, count := attemptStatus(t, pool, periodID)
			if count != tc.wantAttempts {
				t.Errorf("anchor_attempts rows for period %d = %d, want %d", periodID, count, tc.wantAttempts)
			}
			if latest != tc.wantLatest {
				t.Errorf("latest anchor_attempts status = %q, want %q", latest, tc.wantLatest)
			}
		})
	}
}
