// Package service has the start and the stop of a Go service: the parts that are the same in each binary.
//
// It is not a framework (ADR-091). A service keeps its own run function, which reads its credentials, connects its
// dependencies and builds its routes in the order that it needs. The functions here do one step each and call nothing of
// the service, except the function that the caller gives.
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"ticketing/shared/cmdline"
	"ticketing/shared/httpx"
	"ticketing/shared/obs"
	"ticketing/shared/runtimecfg"
)

// Exit prints the error of a command and ends the process with its status. main calls it last.
func Exit(name string, result cmdline.Result) {
	report(os.Stderr, name, result)
	os.Exit(result.ExitCode)
}

func report(w io.Writer, name string, result cmdline.Result) {
	if result.Err == nil {
		return
	}
	if result.Name != "" {
		name += " " + result.Name
	}
	_, _ = fmt.Fprintf(w, "%s: %v\n", name, result.Err)
}

// Addr is the listen address: PORT, or 8080.
func Addr() string { return ":" + port() }

func port() string {
	if p := os.Getenv("PORT"); p != "" {
		return p
	}
	return "8080"
}

// Healthcheck is the container health probe of the given path. A distroless image has no shell and no curl, so the binary
// probes itself.
func Healthcheck(path string) func() int {
	return func() int {
		client := &http.Client{Timeout: 2 * time.Second}
		resp, err := client.Get("http://localhost:" + port() + path)
		if err != nil {
			return 1
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return 1
		}
		return 0
	}
}

// OpenDB opens a PostgreSQL pool. The service imports the pgx driver.
func OpenDB(dsn string) (*sql.DB, error) { return sql.Open("pgx", dsn) }

// Migrate is the one-shot job that applies the migrations of a service (ADR-022). It must end before the service starts,
// because the server never migrates. It fails fast, after 30 seconds (ADR-008).
func Migrate(open func(dsn string) (*sql.DB, error), migrate func(context.Context, *sql.DB) error) func() error {
	return func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		db, err := open(os.Getenv("DATABASE_URL"))
		if err != nil {
			return fmt.Errorf("open db: %w", err)
		}
		defer func() { _ = db.Close() }()
		if err := migrate(ctx, db); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
		return nil
	}
}

// Config is the runtime configuration that each service with a database has.
type Config struct {
	HTTP              runtimecfg.HTTP
	ValidateResponses bool
	Database          runtimecfg.Database
}

// ConfigFromEnv reads the configuration. It contacts nothing.
func ConfigFromEnv() (Config, error) {
	var c Config
	var err error
	if c.HTTP, err = runtimecfg.HTTPFromEnv(); err != nil {
		return Config{}, fmt.Errorf("http configuration: %w", err)
	}
	if c.ValidateResponses, err = runtimecfg.ResponseValidationFromEnv(); err != nil {
		return Config{}, fmt.Errorf("response validation configuration: %w", err)
	}
	if c.Database, err = runtimecfg.DatabaseFromEnv(); err != nil {
		return Config{}, fmt.Errorf("database configuration: %w", err)
	}
	return c, nil
}

// SignalContext ends at the first interrupt or SIGTERM.
func SignalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// Telemetry starts the logs, the traces and the metrics. The caller defers flush, which sends what is left.
func Telemetry(ctx context.Context, name string) (log *slog.Logger, flush func(), err error) {
	log, shutdown, err := obs.Setup(ctx, name)
	if err != nil {
		return nil, nil, fmt.Errorf("otel setup: %w", err)
	}
	return log, func() {
		// The signal context has ended by now.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdown(ctx)
	}, nil
}

// DBCheck is the health check of a database.
func DBCheck(db interface{ PingContext(context.Context) error }) httpx.NamedCheck {
	return httpx.Check("db", func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return db.PingContext(ctx)
	})
}

// NATSCheck is the health check of a NATS connection, from its IsConnected method.
func NATSCheck(connected func() bool) httpx.NamedCheck {
	return httpx.Check("nats", func() error {
		if !connected() {
			return errors.New("not connected")
		}
		return nil
	})
}

// NewServer builds the HTTP server of a service, with the telemetry and the limits of each request.
func NewServer(name string, config runtimecfg.HTTP, log *slog.Logger, handler http.Handler) *http.Server {
	server := &http.Server{Addr: Addr(), Handler: obs.Middleware(name, obs.RequestLogger(log, handler))}
	config.Apply(server)
	return server
}
