// Inventory service. Owns holds, allocations, and reservation contention
// (ADR-002). M1 implements bounded GA holds, lifecycle transitions, availability,
// idempotency, and catalog-driven slot projection.
package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"ticketing/services/inventory/internal/api"
	"ticketing/services/inventory/internal/consumer"
	"ticketing/services/inventory/internal/store"
	"ticketing/shared/cmdline"
	"ticketing/shared/httpx"
	"ticketing/shared/obs"
	"ticketing/shared/runtimecfg"
	"ticketing/shared/service"
)

const serviceName = "inventory"

// staffWriteTokenEnv carries the back office's inventory credential (TKT-244, ADR-057).
const staffWriteTokenEnv = "INVENTORY_STAFF_WRITE_TOKEN"

func main() {
	service.Exit(serviceName, execute(os.Args[1:], productionCommandCallbacks(), run))
}

// subcommands are the one-shot modes (the registry shape services/access uses). migrate is the
// out-of-band migration job (ADR-022); reprocess-quarantine applies, in this process, the
// quarantined future-schema events a newer binary now understands (TKT-68; in-process with no
// NATS publish since TKT-326) — deploy that binary first, run this, then restart;
// reconcile-pins reclaims catalog seat pins left behind by expired holds (TKT-112);
// check-claim-history-sequence guards the append_order sequence after a restore (TKT-295).
type commandCallbacks struct {
	migrate                            func() error
	healthcheck                        func() int
	reprocessQuarantine, reconcilePins func([]string) error
	checkClaimHistorySequence          func([]string) error
}

func productionCommandCallbacks() commandCallbacks {
	return commandCallbacks{
		migrate: service.Migrate(service.OpenDB, store.Migrate), healthcheck: service.Healthcheck("/readyz"),
		reprocessQuarantine: reprocessQuarantine, reconcilePins: reconcilePins,
		checkClaimHistorySequence: checkClaimHistorySequence,
	}
}

func execute(args []string, callbacks commandCallbacks, serve func() error) cmdline.Result {
	return cmdline.Dispatch(args, commandRegistry(callbacks), serve)
}

func commandRegistry(callbacks commandCallbacks) cmdline.Registry {
	return cmdline.Registry{
		"migrate":                      cmdline.WithoutArgs(callbacks.migrate),
		"healthcheck":                  cmdline.ExitStatus(callbacks.healthcheck),
		"reprocess-quarantine":         cmdline.WithArgs(callbacks.reprocessQuarantine),
		"reconcile-pins":               cmdline.WithArgs(callbacks.reconcilePins),
		"check-claim-history-sequence": cmdline.WithArgs(callbacks.checkClaimHistorySequence),
	}
}

func run() error {
	credential, err := runtimecfg.InternalTokenFromEnv()
	if err != nil {
		return err
	}
	// The back office's own inventory credential (TKT-244, ADR-057). Read here, before
	// any dependency is contacted, so a misconfiguration fails fast rather than after
	// the NATS connection — which retries forever by design.
	staffWriteToken, err := runtimecfg.RequiredCredential(staffWriteTokenEnv, "", runtimecfg.CredentialMinBytes)
	if err != nil {
		return err
	}
	// The whole point of a second credential is that it opens LESS than the first
	// (ADR-057: this one opens two operations, INTERNAL_SERVICE_TOKEN opens every
	// inventory operation). Set them to the same value and that separation silently
	// evaporates — a public-facing SSR process would be holding, under a different
	// name, the credential that unlocks operational holds, capacity adjustments and
	// the availability kill-switch. Nothing else in the system would notice: the back
	// office compares the credentials it holds, but it is never given this one.
	// Neither value is echoed.
	//
	// Comparing the RAW strings is sound because RequiredCredential has already refused
	// every value HTTP would NORMALIZE — specifically edge whitespace, which header
	// parsing strips, so " secret " and "secret" would be one credential on the wire
	// while differing here. The narrow claim is the true one: no two DISTINCT accepted
	// values arrive identical at a server, so `!=` here means "different on the wire".
	if staffWriteToken == credential {
		return errors.New("INVENTORY_STAFF_WRITE_TOKEN must not equal INTERNAL_SERVICE_TOKEN: " +
			"they exist to have different blast radii — one opens the channel-allocation " +
			"editor's two operations, the other opens every inventory operation — and " +
			"identical values collapse that boundary while looking configured")
	}
	config, err := service.ConfigFromEnv()
	if err != nil {
		return err
	}
	ctx, stop := service.SignalContext()
	defer stop()

	log, flush, err := service.Telemetry(ctx, serviceName)
	if err != nil {
		return err
	}
	defer flush()

	db, err := service.OpenDB(os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = db.Close() }()
	config.Database.Apply(db)
	// Migrations ran out-of-band before this process started (ADR-022).
	catalogURL := strings.TrimRight(os.Getenv("CATALOG_URL"), "/")
	if catalogURL == "" {
		return errors.New("CATALOG_URL required")
	}

	nc, err := nats.Connect(os.Getenv("NATS_URL"),
		nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats connect: %w", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}
	ttl := 10 * time.Minute
	if raw := os.Getenv("HOLD_TTL"); raw != "" {
		parsed, parseErr := time.ParseDuration(raw)
		if parseErr != nil || parsed <= 0 {
			return fmt.Errorf("invalid HOLD_TTL %q", raw)
		}
		ttl = parsed
	}
	st := store.New(db, ttl)
	// obs.ClientWithTimeout so the consumer's catalog lookups share the tuned
	// cross-service pool rather than carrying their own untuned one (TKT-308).
	catalog := consumer.NewCatalogResolver(catalogURL, credential, obs.ClientWithTimeout(5*time.Second))
	cons := consumer.New(js, st, catalog, log)
	consumers := service.Consumers(ctx, log, cons.Run)

	r := chi.NewRouter()
	r.Method(http.MethodGet, "/healthz", httpx.Healthz(serviceName,
		service.DBCheck(db),
		service.NATSCheck(nc.IsConnected),
	))
	r.Method(http.MethodGet, "/readyz", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !cons.Ready() {
			http.Error(w, "consumer not ready", http.StatusServiceUnavailable)
			return
		}
		httpx.Healthz(serviceName, service.DBCheck(db), service.NATSCheck(nc.IsConnected)).ServeHTTP(w, req)
	}))
	r.Mount("/", api.New(st, credential, catalog).
		WithStaffWriteCredential(staffWriteToken).
		Router(log, config.ValidateResponses))

	srv := service.NewServer(serviceName, config.HTTP, log, r)

	return service.Serve(ctx, log, srv, consumers)
}
