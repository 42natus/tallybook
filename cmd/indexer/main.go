// Command indexer runs Tallybook's chain indexer: it ingests Soroban
// events into Postgres so metered usage can be reconciled against what
// actually settled (CLAUDE.md §1).
//
// This file is composition only. internal/indexer's Ingestor already does
// everything — event classification, channel state tracking, cursor
// persistence, reconciliation queries — tested independently; this just
// constructs it from config and internal/stellar and runs its loop with
// graceful shutdown.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Tallybook-Org/tallybook/internal/config"
	"github.com/Tallybook-Org/tallybook/internal/httpserver"
	"github.com/Tallybook-Org/tallybook/internal/indexer"
	"github.com/Tallybook-Org/tallybook/internal/stellar"
	"github.com/Tallybook-Org/tallybook/internal/store"
)

// healthAddrDefault is the address the indexer falls back to when
// TB_INDEXER_ADDR is unset. §7 named no env var for it — TB_COLLECTOR_ADDR
// belongs to a different binary — so this binary shipped with a fixed
// value, which the variable now makes adjustable without changing what
// an existing deployment does. The poll interval it shipped with is
// config.DefaultIndexerTick, adjustable through TB_INDEXER_TICK.
const healthAddrDefault = config.DefaultIndexerAddr

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		slog.Error("indexer: fatal", "error", err)
		os.Exit(1)
	}
}

// run does the actual work, taking ctx rather than constructing its own
// signal-derived one internally — see cmd/collector's identical pattern
// and its own doc comment for why.
func run(ctx context.Context) error {
	return runWithDeps(ctx, defaultRunDeps())
}

type runDeps struct {
	loadConfig     func() (*config.Config, error)
	newPool        func(context.Context, string) (*pgxpool.Pool, error)
	closePool      func(*pgxpool.Pool)
	migrations     func() ([]store.Migration, error)
	migrate        func(context.Context, *pgxpool.Pool, []store.Migration) ([]store.Migration, error)
	newIngestor    func(indexer.Config) (*indexer.Ingestor, error)
	newHTTPServer  func(string, http.Handler, httpserver.Timeouts) (*http.Server, error)
	runIngestor    func(*indexer.Ingestor, context.Context, time.Duration)
	listenAndServe func(*http.Server) error
	shutdown       func(*http.Server, context.Context) error
}

func defaultRunDeps() runDeps {
	return runDeps{
		loadConfig: config.LoadEnv,
		newPool:    pgxpool.New,
		closePool: func(pool *pgxpool.Pool) {
			pool.Close()
		},
		migrations: store.Migrations,
		migrate:    store.Migrate,
		newIngestor: func(cfg indexer.Config) (*indexer.Ingestor, error) {
			return indexer.New(cfg)
		},
		newHTTPServer: httpserver.New,
		runIngestor: func(ix *indexer.Ingestor, ctx context.Context, tick time.Duration) {
			ix.Run(ctx, tick)
		},
		listenAndServe: func(server *http.Server) error {
			return server.ListenAndServe()
		},
		shutdown: func(server *http.Server, ctx context.Context) error {
			return server.Shutdown(ctx)
		},
	}
}

func runWithDeps(ctx context.Context, deps runDeps) error {
	cfg, err := deps.loadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	slog.SetLogLoggerLevel(cfg.LogLevel)
	slog.Info("indexer: starting", "config", cfg)

	pool, err := deps.newPool(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	defer deps.closePool(pool)

	migrations, err := deps.migrations()
	if err != nil {
		return fmt.Errorf("load migrations: %w", err)
	}
	applied, err := deps.migrate(ctx, pool, migrations)
	if err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	slog.Info("indexer: migrations applied", "count", len(applied))

	stellarClient := stellar.NewClient(cfg.StellarRPCURL, nil)
	ix, err := deps.newIngestor(indexer.Config{
		Client:              stellarClient,
		Pool:                pool,
		PriceBookID:         cfg.PriceBookID,
		StatementRegistryID: cfg.StatementRegistryID,
		OperatorAddress:     cfg.OperatorAddress,
		StartLedger:         cfg.IndexerStartLedger,
	})
	if err != nil {
		return fmt.Errorf("construct ingestor: %w", err)
	}

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", indexer.NewMetrics(ix))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			http.Error(w, "database not ready: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		if failures := ix.ConsecutiveTickFailures(); failures >= uint64(cfg.IndexerMaxConsecutiveFailures) {
			http.Error(w, fmt.Sprintf("indexer ingestion unhealthy: %d consecutive tick failures", failures), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv, err := deps.newHTTPServer(cfg.IndexerAddr, mux, httpserver.Timeouts{
		ReadHeader: cfg.HTTPReadHeaderTimeout,
		Read:       cfg.HTTPReadTimeout,
		Write:      cfg.HTTPWriteTimeout,
		Idle:       cfg.HTTPIdleTimeout,
	})
	if err != nil {
		return fmt.Errorf("construct HTTP server: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		slog.Info("indexer: ingestion loop starting", "tick", cfg.IndexerTick)
		deps.runIngestor(ix, ctx, cfg.IndexerTick)
		slog.Info("indexer: ingestion loop stopped")
	}()

	errCh := make(chan error, 1)
	go func() {
		slog.Info("indexer: health server listening", "addr", cfg.IndexerAddr)
		if err := deps.listenAndServe(srv); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("http server: %w", err)
		}
	}()

	select {
	case <-ctx.Done():
		slog.Info("indexer: shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		shutdownErr := deps.shutdown(srv, shutdownCtx)
		wg.Wait() // Ingestor.Run itself returns as soon as ctx is done
		return shutdownErr
	case err := <-errCh:
		return err
	}
}
