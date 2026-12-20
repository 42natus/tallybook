package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Tallybook-Org/tallybook/internal/config"
	"github.com/Tallybook-Org/tallybook/internal/httpserver"
	"github.com/Tallybook-Org/tallybook/internal/indexer"
	"github.com/Tallybook-Org/tallybook/internal/store"
)

// setSmokeTestEnv sets a complete, valid environment for run() using
// t.Setenv (automatically restored when the test ends), pointed at the
// same local docker-compose Postgres every other package's own
// integration tests use.
func setSmokeTestEnv(t *testing.T) {
	t.Helper()
	env := map[string]string{
		"TB_DATABASE_URL":           "postgres://tallybook:tallybook@localhost:5433/tallybook?sslmode=disable",
		"TB_STELLAR_RPC_URL":        "https://soroban-testnet.stellar.org",
		"TB_NETWORK_PASSPHRASE":     "Test SDF Network ; September 2015",
		"TB_PRICE_BOOK_ID":          "CB2IEP4SQ2GC5747HFHNMXEYWEULC5Z5TTTLET2QA4CAA5SYCWAXFKAW",
		"TB_STATEMENT_REGISTRY_ID":  "CB75TTWGP3TLKEDGA2WOLEVCNKLUX6X5KS47GMWGBHUAVES7J55LY25M",
		"TB_OPERATOR_ADDRESS":       "GDOLCHAOYP63BEHGAUJJS5IVQNUXLPBWCHO2HZRBTZRU52XBMW2TRJLM",
		"TB_OPERATOR_SECRET_SOURCE": "env",
		"TB_OPERATOR_SECRET":        "S" + strings.Repeat("E", 55),
		"TB_SAFETY_MARGIN_LEDGERS":  "1440",
		"TB_MAX_EXPOSURE":           "10000000",
		"TB_MAX_EXPOSURE_AGE":       "24h",
		"TB_PERIOD_DURATION":        "720h",
		"TB_SETTLER_TICK":           "30s",
		"TB_INDEXER_START_LEDGER":   "4590000",
		"TB_COLLECTOR_ADDR":         ":8080",
		"TB_INDEXER_ADDR":           healthAddrDefault,
		"TB_INDEXER_TICK":           "1m",
		"TB_LOG_LEVEL":              "info",
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
}

func testRunConfig() *config.Config {
	return &config.Config{
		DatabaseURL:                   "postgres://tallybook:tallybook@localhost:5433/tallybook",
		LogLevel:                      slog.LevelInfo,
		IndexerAddr:                   healthAddrDefault,
		IndexerTick:                   time.Minute,
		HTTPReadHeaderTimeout:         5 * time.Second,
		HTTPReadTimeout:               2 * time.Minute,
		HTTPWriteTimeout:              5 * time.Minute,
		HTTPIdleTimeout:               2 * time.Minute,
		IndexerMaxConsecutiveFailures: 3,
		PriceBookID:                   "CB2IEP4SQ2GC5747HFHNMXEYWEULC5Z5TTTLET2QA4CAA5SYCWAXFKAW",
		StatementRegistryID:           "CB75TTWGP3TLKEDGA2WOLEVCNKLUX6X5KS47GMWGBHUAVES7J55LY25M",
		OperatorAddress:               "GDOLCHAOYP63BEHGAUJJS5IVQNUXLPBWCHO2HZRBTZRU52XBMW2TRJLM",
		IndexerStartLedger:            4590000,
	}
}

func testRunDeps(cfg *config.Config) runDeps {
	return runDeps{
		loadConfig: func() (*config.Config, error) {
			return cfg, nil
		},
		newPool: func(context.Context, string) (*pgxpool.Pool, error) {
			return nil, nil
		},
		closePool: func(*pgxpool.Pool) {},
		migrations: func() ([]store.Migration, error) {
			return nil, nil
		},
		migrate: func(context.Context, *pgxpool.Pool, []store.Migration) ([]store.Migration, error) {
			return nil, nil
		},
		newIngestor: func(indexer.Config) (*indexer.Ingestor, error) {
			return &indexer.Ingestor{}, nil
		},
		newHTTPServer: func(string, http.Handler, httpserver.Timeouts) (*http.Server, error) {
			return &http.Server{}, nil
		},
		runIngestor: func(*indexer.Ingestor, context.Context, time.Duration) {},
		listenAndServe: func(*http.Server) error {
			return nil
		},
		shutdown: func(*http.Server, context.Context) error {
			return nil
		},
	}
}

func TestRunWithDeps_ErrorBranches(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*runDeps, error)
		cancel  bool
		wantErr bool
	}{
		{
			name: "load config",
			mutate: func(deps *runDeps, sentinel error) {
				deps.loadConfig = func() (*config.Config, error) {
					return nil, sentinel
				}
			},
			wantErr: true,
		},
		{
			name: "connect to database",
			mutate: func(deps *runDeps, sentinel error) {
				deps.newPool = func(context.Context, string) (*pgxpool.Pool, error) {
					return nil, sentinel
				}
			},
			wantErr: true,
		},
		{
			name: "load migrations",
			mutate: func(deps *runDeps, sentinel error) {
				deps.migrations = func() ([]store.Migration, error) {
					return nil, sentinel
				}
			},
			wantErr: true,
		},
		{
			name: "apply migrations",
			mutate: func(deps *runDeps, sentinel error) {
				deps.migrate = func(context.Context, *pgxpool.Pool, []store.Migration) ([]store.Migration, error) {
					return nil, sentinel
				}
			},
			wantErr: true,
		},
		{
			name: "construct ingestor",
			mutate: func(deps *runDeps, sentinel error) {
				deps.newIngestor = func(indexer.Config) (*indexer.Ingestor, error) {
					return nil, sentinel
				}
			},
			wantErr: true,
		},
		{
			name: "construct HTTP server",
			mutate: func(deps *runDeps, sentinel error) {
				deps.newHTTPServer = func(string, http.Handler, httpserver.Timeouts) (*http.Server, error) {
					return nil, sentinel
				}
			},
			wantErr: true,
		},
		{
			name: "listen",
			mutate: func(deps *runDeps, sentinel error) {
				deps.listenAndServe = func(*http.Server) error {
					return sentinel
				}
			},
			wantErr: true,
		},
		{
			name: "shutdown",
			mutate: func(deps *runDeps, sentinel error) {
				deps.shutdown = func(*http.Server, context.Context) error {
					return sentinel
				}
			},
			cancel:  true,
			wantErr: true,
		},
		{
			name: "cancel",
			mutate: func(deps *runDeps, _ error) {
				deps.listenAndServe = func(*http.Server) error {
					return http.ErrServerClosed
				}
			},
			cancel: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testRunConfig()
			deps := testRunDeps(cfg)
			wantErr := errors.New(tt.name)
			tt.mutate(&deps, wantErr)

			ctx := context.Background()
			if tt.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}

			err := runWithDeps(ctx, deps)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("runWithDeps returned unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("runWithDeps returned nil error, want error")
			}
			if !errors.Is(err, wantErr) {
				t.Errorf("error = %v, want errors.Is(..., %v)", err, wantErr)
			}
		})
	}
}

// TestRun_StartsAndStaysUpUntilCancelled is the smoke test: run() against
// real local Postgres must not exit on its own — the ingestion loop and
// the health server both come up, /healthz answers, and everything shuts
// down cleanly once the context is cancelled. TB_INDEXER_TICK is set well
// beyond the length of this test, so the ingestion loop's first real
// getEvents call never happens during it and no live network round trip
// is required for the test to pass.
func TestRun_StartsAndStaysUpUntilCancelled(t *testing.T) {
	setSmokeTestEnv(t)

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- run(ctx) }()

	var lastErr error
	up := false
	for i := 0; i < 50; i++ {
		resp, err := http.Get("http://localhost" + healthAddrDefault + "/healthz")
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
		t.Fatalf("indexer never became healthy: %v", lastErr)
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
