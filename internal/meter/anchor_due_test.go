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

// insertDuePeriod inserts a periods row with the given status and channel
// and returns its id. closed_at and period_end are set for anything that
// is not open, since periods_closed_fields requires both once a period has
// left 'open'.
func insertDuePeriod(t *testing.T, pool *pgxpool.Pool, status, protocol string, channel *string, priceVersion, periodStart, periodEnd uint32) int64 {
	t.Helper()
	var id int64
	err := pool.QueryRow(context.Background(), `
		INSERT INTO periods (operator, consumer, protocol, channel, price_version, period_start, period_end, status, closed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $8 = 'open' THEN NULL ELSE now() END)
		RETURNING id`,
		testOperator, testConsumer, protocol, channel, priceVersion, periodStart, periodEnd, status,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert %s period: %v", status, err)
	}
	return id
}

// TestAnchorer_DueForAnchoring covers every return in DueForAnchoring: the
// empty and populated success paths, and the three ways reading the
// closed periods can fail — the query itself, scanning a row, and an
// error the server raises part-way through the result set.
func TestAnchorer_DueForAnchoring(t *testing.T) {
	channel := "CCHANNELADDRESSFORTHEDUEFORANCHORINGTEST"

	tests := []struct {
		name string
		// seed prepares the database and returns the candidates the call
		// must produce, in order.
		seed func(t *testing.T, pool *pgxpool.Pool) []AnchorCandidate
		// cancelFirst cancels the call's context before it is made.
		cancelFirst bool

		wantErrPrefix string // empty: no error expected
		wantCanceled  bool   // the error must match context.Canceled
		wantPgCode    string // SQLSTATE the error must wrap, if any
	}{
		{
			name: "no periods at all returns no candidates",
			seed: func(*testing.T, *pgxpool.Pool) []AnchorCandidate { return nil },
		},
		{
			// The doc comment's own definition: a period is a candidate
			// from the moment it closes until the moment it is anchored,
			// so open and anchored periods are both left out.
			name: "only closed periods are returned, oldest first",
			seed: func(t *testing.T, pool *pgxpool.Pool) []AnchorCandidate {
				first := insertDuePeriod(t, pool, "closed", "x402", nil, 3, 1000, 1999)
				insertDuePeriod(t, pool, "anchored", "x402", nil, 3, 2000, 2999)
				insertDuePeriod(t, pool, "open", "mpp_charge", nil, 3, 3000, 3000)
				second := insertDuePeriod(t, pool, "closed", "mpp_session", &channel, 4, 4000, 4999)
				third := insertDuePeriod(t, pool, "closed", "mpp_charge", nil, 5, 5000, 5999)
				return []AnchorCandidate{
					{PeriodID: first, Operator: testOperator, Consumer: testConsumer, Protocol: "x402", PeriodStart: 1000, PeriodEnd: 1999, PriceVersion: 3},
					// Channel is carried through only for the session
					// period: the caller resolves its settled amount from
					// the channel, which is why the field exists at all.
					{PeriodID: second, Operator: testOperator, Consumer: testConsumer, Protocol: "mpp_session", Channel: channel, PeriodStart: 4000, PeriodEnd: 4999, PriceVersion: 4},
					{PeriodID: third, Operator: testOperator, Consumer: testConsumer, Protocol: "mpp_charge", PeriodStart: 5000, PeriodEnd: 5999, PriceVersion: 5},
				}
			},
		},
		{
			name: "every period already anchored returns no candidates",
			seed: func(t *testing.T, pool *pgxpool.Pool) []AnchorCandidate {
				insertDuePeriod(t, pool, "anchored", "x402", nil, 1, 1000, 1999)
				return nil
			},
		},
		{
			name: "a canceled context fails the query",
			seed: func(t *testing.T, pool *pgxpool.Pool) []AnchorCandidate {
				insertDuePeriod(t, pool, "closed", "x402", nil, 1, 1000, 1999)
				return nil
			},
			cancelFirst:   true,
			wantErrPrefix: "meter: anchor: find periods due for anchoring: ",
			wantCanceled:  true,
		},
		{
			// operator is NOT NULL in the real schema; dropping that in
			// this test's own database is the only way to hand Scan a row
			// it cannot decode into a string.
			name: "a row that cannot be scanned fails with the scan error",
			seed: func(t *testing.T, pool *pgxpool.Pool) []AnchorCandidate {
				id := insertDuePeriod(t, pool, "closed", "x402", nil, 1, 1000, 1999)
				mustExec(t, pool, `ALTER TABLE periods ALTER COLUMN operator DROP NOT NULL`)
				mustExec(t, pool, `UPDATE periods SET operator = NULL WHERE id = $1`, id)
				return nil
			},
			wantErrPrefix: "meter: anchor: find periods due for anchoring: scan: ",
		},
		{
			// Swapping periods for a view whose price_version divides by
			// zero makes the server fail while it is producing rows, after
			// Query has already returned: the error only surfaces through
			// rows.Err.
			name: "an error raised while reading rows is returned",
			seed: func(t *testing.T, pool *pgxpool.Pool) []AnchorCandidate {
				insertDuePeriod(t, pool, "closed", "x402", nil, 1, 1000, 1999)
				mustExec(t, pool, `ALTER TABLE periods RENAME TO periods_base`)
				mustExec(t, pool, `
					CREATE VIEW periods AS
					SELECT id, operator, consumer, protocol, channel,
					       price_version / (price_version - price_version) AS price_version,
					       period_start, period_end, status
					FROM periods_base`)
				return nil
			},
			wantErrPrefix: "meter: anchor: find periods due for anchoring: ",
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

			got, err := NewAnchorer(pool).DueForAnchoring(ctx)

			if tt.wantErrPrefix == "" {
				if err != nil {
					t.Fatalf("DueForAnchoring returned unexpected error: %v", err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("DueForAnchoring = %+v, want %+v", got, want)
				}
				return
			}

			if err == nil {
				t.Fatalf("DueForAnchoring returned %+v, want an error", got)
			}
			if got != nil {
				t.Errorf("DueForAnchoring returned %+v alongside its error, want nil", got)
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

// mustExec runs a statement a test needs to set up its database, failing
// the test if it errors.
func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}
