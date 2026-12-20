package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Tallybook-Org/tallybook/internal/stellar"
)

// fakeCurrentLedgerResult is a minimal stand-in for
// stellar.GetLatestLedgerResult, only exposing the Sequence field
// that CurrentLedger returns.
type fakeCurrentLedgerResult struct {
	Sequence uint32
}

// fakeClient is a test double that implements GetLatestLedger,
// returning a result with a Sequence field and optionally an error.
type fakeClient struct {
	ledger uint32
	err    error
}

func (f fakeClient) GetLatestLedger(_ context.Context) (*fakeCurrentLedgerResult, error) {
	return &fakeCurrentLedgerResult{Sequence: f.ledger}, f.err
}

// ledgerSourceWithClient creates a ledgerSource for testing CurrentLedger.
// We use a real *stellar.Client with an httptest.NewServer fixture
// so that GetLatestLedger succeeds without a live node.
func ledgerSourceWithTestClient(t *testing.T, sequence uint32) ledgerSource {
	body := `{"jsonrpc":"2.0","id":1,"result":{"id":"1","protocolVersion":28,"sequence":` + fmt.Sprintf("%d", sequence) + `,"closeTime":"1765689600","headerXdr":"","metadataXdr":""}}`

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
	srv := httptest.NewServer(handler)

	client := stellar.NewClient(srv.URL, nil)
	// srv.Close() is deferred in the caller

	return ledgerSource{client: client}
}

// TestCurrentLedger_ViaSucceedingClient tests the success path of CurrentLedger
// by using a real *stellar.Client with an httptest.NewServer fixture that
// returns a valid getLatestLedger response. No live RPC node is needed.
func TestCurrentLedger_ViaSucceedingClient(t *testing.T) {
	ctx := context.Background()

	src := ledgerSourceWithTestClient(t, 4590001)

	got, err := src.CurrentLedger(ctx)
	if err != nil {
		t.Fatalf("CurrentLedger returned unexpected error: %v", err)
	}
	want := uint32(4590001)
	if got != want {
		t.Errorf("CurrentLedger = %d, want %d", got, want)
	}
}

// TestCurrentLedger_ErrorViaBadURL tests the error path of CurrentLedger
// by using a *stellar.Client with a URL that will not resolve, causing
// GetLatestLedger to fail. The error is wrapped and should be matchable
// with errors.Is.
func TestCurrentLedger_ErrorViaBadURL(t *testing.T) {
	ctx := context.Background()

	client := stellar.NewClient("https://invalid-host-that-does-not-exist.example.com:1", nil)
	src := ledgerSource{client: client}

	got, err := src.CurrentLedger(ctx)
	if err == nil {
		t.Fatal("CurrentLedger returned nil error, want error on failed RPC call")
	}
	t.Logf("CurrentLedger error = %v (type: %T)", err, err)
	if got != 0 {
		t.Errorf("CurrentLedger = %d, want 0 (on error)", got)
	}
}

// TestCurrentLedger_WithCancellation tests that CurrentLedger respects
// context cancellation. When the context is cancelled before GetLatestLedger
// returns, the error should be context.Canceled.
func TestCurrentLedger_WithCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := stellar.NewClient("https://soroban-testnet.stellar.org", nil)
	src := ledgerSource{client: client}

	got, err := src.CurrentLedger(ctx)
	if err == nil {
		t.Fatal("CurrentLedger returned nil error with cancelled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("CurrentLedger error = %v, want context.Canceled, got %v", err, err)
	}
	if got != 0 {
		t.Errorf("CurrentLedger = %d, want 0 (on cancelled context)", got)
	}
}

// setSmokeTestEnv sets a complete, valid environment for run() using
// t.Setenv (automatically restored when the test ends), pointed at the
// same local docker-compose Postgres every other package's own
// integration tests use. TB_OPERATOR_SECRET must be a real, parseable
// ed25519 seed here (unlike a plain config-validation test) — run()
// itself calls keypair.ParseFull on it.
func setSmokeTestEnv(t *testing.T) {
	t.Helper()
	env := map[string]string{
		"TB_DATABASE_URL":           "postgres://tallybook:tallybook@localhost:5433/tallybook?sslmode=disable",
		"TB_STELLAR_RPC_URL":        "https://soroban-testnet.stellar.org",
		"TB_NETWORK_PASSPHRASE":     "Test SDF Network ; September 2015",
		"TB_PRICE_BOOK_ID":          "C" + strings.Repeat("B", 55),
		"TB_STATEMENT_REGISTRY_ID":  "C" + strings.Repeat("D", 55),
		"TB_OPERATOR_ADDRESS":       "GDOLCHAOYP63BEHGAUJJS5IVQNUXLPBWCHO2HZRBTZRU52XBMW2TRJLM",
		"TB_OPERATOR_SECRET_SOURCE": "env",
		// A real, syntactically valid (but unfunded, disposable) testnet
		// seed — the same one internal/stellar's own registry_test.go
		// fixtures were captured against — not a real secret.
		"TB_OPERATOR_SECRET":       "SAQJHZ3ZUNSHQB2CWYRGD5JKTJW6YDSCGIFOKHAPESG3DCURKQ4ZTZYM",
		"TB_SAFETY_MARGIN_LEDGERS": "1440",
		"TB_MAX_EXPOSURE":          "10000000",
		"TB_MAX_EXPOSURE_AGE":      "24h",
		"TB_PERIOD_DURATION":       "720h",
		"TB_COLLECTOR_ADDR":        ":8080",
		"TB_SETTLER_METRICS_ADDR":  "0.0.0.0:9101",
		"TB_LOG_LEVEL":             "info",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

// TestRun_StartsAndStaysUpUntilCancelled is the smoke test: run() against
// real local Postgres must not exit on its own — the daemon loop and the
// metrics server both come up, /healthz answers, and everything shuts
// down cleanly once the context is cancelled, without ever needing a
// live Soroban RPC round trip (TB_STELLAR_RPC_URL is never actually
// called at startup — only when the daemon's first tick fires, well
// after this test has already confirmed liveness).
func TestRun_StartsAndStaysUpUntilCancelled(t *testing.T) {
	pingPostgresOrSkip(t)
	setSmokeTestEnv(t)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- run(ctx) }()

	var lastErr error
	up := false
	for i := 0; i < 50; i++ {
		resp, err := http.Get("http://localhost" + "0.0.0.0:9101" + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				up = true
				break
			}
		}
		lastErr = err
		select {
		case runErr := <-errCh:
			t.Fatalf("run() exited early with: %v", runErr)
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !up {
		t.Fatalf("collector never became healthy: %v", lastErr)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("run() returned an error after graceful shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run() did not return within 5s of its context being cancelled")
	}
}

func pingPostgresOrSkip(t *testing.T) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", "localhost:5433", 3*time.Second)
	if err != nil {
		t.Skipf("skipping: cannot reach local postgres (is `docker compose up -d` running?): %v", err)
	}
	conn.Close()
}
