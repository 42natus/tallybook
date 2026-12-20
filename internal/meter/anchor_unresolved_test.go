package meter

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// insertAnchorAttempt records an anchor_attempts row for periodID with the
// given status. A confirmed attempt carries the statement_seq and
// confirmed_at that anchor_attempts_confirmed_requires_fields demands.
func insertAnchorAttempt(t *testing.T, pool *pgxpool.Pool, periodID int64, status string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO anchor_attempts (period_id, status, statement_seq, confirmed_at)
		VALUES ($1, $2,
		        CASE WHEN $2 = 'confirmed' THEN 1 ELSE NULL END,
		        CASE WHEN $2 = 'confirmed' THEN now() ELSE NULL END)`,
		periodID, status,
	)
	if err != nil {
		t.Fatalf("insert %s anchor attempt for period %d: %v", status, periodID, err)
	}
}

// TestAnchorer_UnresolvedAttempts covers every return in UnresolvedAttempts:
// the empty and populated success paths, and the three ways reading the
// in-flight attempts can fail — the query itself, scanning a row, and an
// error the server raises part-way through the result set.
func TestAnchorer_UnresolvedAttempts(t *testing.T) {
	tests := []struct {
		name string
		// seed prepares the database and returns the period IDs the call
		// must produce, in order.
		seed func(t *testing.T, pool *pgxpool.Pool) []int64
		// cancelFirst cancels the call's context before it is made.
		cancelFirst bool

		wantErrPrefix string // empty: no error expected
		wantCanceled  bool   // the error must match context.Canceled
		wantPgCode    string // SQLSTATE the error must wrap, if any
	}{
		{
			// The restart loop reads an empty, error-free result as
			// "nothing to reconcile", so it must not be an error.
			name: "no anchor attempts at all returns no periods",
			seed: func(*testing.T, *pgxpool.Pool) []int64 { return nil },
		},
		{
			// Only 'submitting' is unresolved: a confirmed attempt already
			// landed, and a failed one does not block a fresh attempt, so
			// reconciling either would be wasted chain reads at best.
			name: "only submitting attempts are returned, in ascending period order",
			seed: func(t *testing.T, pool *pgxpool.Pool) []int64 {
				first := insertClosedPeriod(t, pool, "x402", 1, 1000, 1999)
				confirmed := insertClosedPeriod(t, pool, "x402", 1, 2000, 2999)
				failed := insertClosedPeriod(t, pool, "x402", 1, 3000, 3999)
				last := insertClosedPeriod(t, pool, "x402", 1, 4000, 4999)

				// Inserted out of period order, so ORDER BY period_id is
				// what puts them back in order, not insertion order.
				insertAnchorAttempt(t, pool, last, "submitting")
				insertAnchorAttempt(t, pool, confirmed, "confirmed")
				insertAnchorAttempt(t, pool, failed, "failed")
				insertAnchorAttempt(t, pool, first, "submitting")
				return []int64{first, last}
			},
		},
		{
			// A failed earlier attempt followed by a retry that is still in
			// flight: the period is reported once, because of the retry.
			name: "a period with a failed attempt and a submitting retry is reported once",
			seed: func(t *testing.T, pool *pgxpool.Pool) []int64 {
				id := insertClosedPeriod(t, pool, "x402", 1, 1000, 1999)
				insertAnchorAttempt(t, pool, id, "failed")
				insertAnchorAttempt(t, pool, id, "submitting")
				return []int64{id}
			},
		},
		{
			// anchor_attempts_one_active_per_period normally makes a second
			// submitting row impossible; dropping it here shows DISTINCT
			// still hands ReconcileAnchoring each period exactly once.
			name: "duplicate submitting attempts for one period are collapsed",
			seed: func(t *testing.T, pool *pgxpool.Pool) []int64 {
				id := insertClosedPeriod(t, pool, "x402", 1, 1000, 1999)
				mustExec(t, pool, `DROP INDEX anchor_attempts_one_active_per_period`)
				insertAnchorAttempt(t, pool, id, "submitting")
				insertAnchorAttempt(t, pool, id, "submitting")
				return []int64{id}
			},
		},
		{
			name: "every attempt resolved returns no periods",
			seed: func(t *testing.T, pool *pgxpool.Pool) []int64 {
				insertAnchorAttempt(t, pool, insertClosedPeriod(t, pool, "x402", 1, 1000, 1999), "confirmed")
				insertAnchorAttempt(t, pool, insertClosedPeriod(t, pool, "x402", 1, 2000, 2999), "failed")
				return nil
			},
		},
		{
			name: "a canceled context fails the query",
			seed: func(t *testing.T, pool *pgxpool.Pool) []int64 {
				insertAnchorAttempt(t, pool, insertClosedPeriod(t, pool, "x402", 1, 1000, 1999), "submitting")
				return nil
			},
			cancelFirst:   true,
			wantErrPrefix: "meter: anchor: find unresolved attempts: ",
			wantCanceled:  true,
		},
		{
			// period_id is NOT NULL (and a foreign key) in the real schema;
			// relaxing both in this test's own database is the only way to
			// hand Scan a row it cannot decode into an int64.
			name: "a row that cannot be scanned fails with the scan error",
			seed: func(t *testing.T, pool *pgxpool.Pool) []int64 {
				mustExec(t, pool, `ALTER TABLE anchor_attempts ALTER COLUMN period_id DROP NOT NULL`)
				mustExec(t, pool, `INSERT INTO anchor_attempts (period_id, status) VALUES (NULL, 'submitting')`)
				return nil
			},
			wantErrPrefix: "meter: anchor: find unresolved attempts: scan: ",
		},
		{
			// Swapping anchor_attempts for a view whose period_id divides
			// by zero makes the server fail while it is producing rows,
			// after Query has already returned: the error only surfaces
			// through rows.Err.
			name: "an error raised while reading rows is returned",
			seed: func(t *testing.T, pool *pgxpool.Pool) []int64 {
				insertAnchorAttempt(t, pool, insertClosedPeriod(t, pool, "x402", 1, 1000, 1999), "submitting")
				mustExec(t, pool, `ALTER TABLE anchor_attempts RENAME TO anchor_attempts_base`)
				mustExec(t, pool, `
					CREATE VIEW anchor_attempts AS
					SELECT period_id / (period_id - period_id) AS period_id, status
					FROM anchor_attempts_base`)
				return nil
			},
			wantErrPrefix: "meter: anchor: find unresolved attempts: ",
			wantPgCode:    "22012", // division_by_zero
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool := testMeterPool(t)
			want := tt.seed(t, pool)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelFirst {
				cancel()
			}

			got, err := NewAnchorer(pool).UnresolvedAttempts(ctx)

			if tt.wantErrPrefix == "" {
				if err != nil {
					t.Fatalf("UnresolvedAttempts returned unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("UnresolvedAttempts = %v, want %v", got, want)
				}
				return
			}

			if err == nil {
				t.Fatalf("UnresolvedAttempts returned %v, want an error", got)
			}
			if got != nil {
				t.Errorf("UnresolvedAttempts returned %v alongside its error, want nil", got)
			}
			if !strings.HasPrefix(err.Error(), tt.wantErrPrefix) {
				t.Errorf("error = %q, want prefix %q", err, tt.wantErrPrefix)
			}
			if tt.wantCanceled && !errors.Is(err, context.Canceled) {
				t.Errorf("error = %v, want it to wrap context.Canceled", err)
			}
			if tt.wantPgCode != "" {
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != tt.wantPgCode {
					t.Errorf("error = %v, want it to wrap SQLSTATE %s", err, tt.wantPgCode)
				}
			}
		})
	}
}
