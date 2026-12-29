// Catalog service. Owns: organizers/tenants, venues, seat maps, events,
// performances, series/seasons, festival structure, rule definitions
// (ADR-002). US-002 (TKT-26): venues/events/performances/ticket types,
// publish + domain event, aggregated public reads (contract in api/openapi.yaml).
package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	_ "time/tzdata" // IANA zones inside distroless images (timezone validation)

	"github.com/go-chi/chi/v5"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/nats-io/nats.go"
	"go.opentelemetry.io/otel"

	"ticketing/services/catalog/internal/api"
	"ticketing/services/catalog/internal/emission"
	"ticketing/services/catalog/internal/events"
	"ticketing/services/catalog/internal/store"
	"ticketing/shared/cmdline"
	"ticketing/shared/httpx"
	"ticketing/shared/runtimecfg"
	"ticketing/shared/service"
)

const serviceName = "catalog"

func main() {
	service.Exit(serviceName, execute(os.Args[1:], productionCommandCallbacks(), run))
}

// subcommands are the one-shot modes (the registry shape services/access and
// services/inventory use). migrate is the out-of-band migration job (ADR-022).
type commandCallbacks struct {
	migrate                       func() error
	healthcheck                   func() int
	provisionStaff, validateRules func([]string) error
}

func productionCommandCallbacks() commandCallbacks {
	return commandCallbacks{
		migrate: service.Migrate(service.OpenDB, store.Migrate), healthcheck: service.Healthcheck("/healthz"),
		provisionStaff: provisionStaffCommand, validateRules: validateRulesCommand,
	}
}

func execute(args []string, callbacks commandCallbacks, serve func() error) cmdline.Result {
	return cmdline.Dispatch(args, commandRegistry(callbacks), serve)
}

func commandRegistry(callbacks commandCallbacks) cmdline.Registry {
	return cmdline.Registry{
		"migrate":         cmdline.WithoutArgs(callbacks.migrate),
		"healthcheck":     cmdline.ExitStatus(callbacks.healthcheck),
		"provision-staff": cmdline.WithArgs(callbacks.provisionStaff),
		"validate-rules":  cmdline.WithArgs(callbacks.validateRules),
	}
}

// staffWriteTokenEnv names the catalog-only staff-write credential (TKT-191).
const staffWriteTokenEnv = "CATALOG_STAFF_WRITE_TOKEN"

// organizerAssertionSigningKeyEnv names the Ed25519 seed catalog signs organizer
// assertions with (TKT-245, ADR-058; asymmetric since TKT-287). A signing key,
// not a credential anyone presents, and the ONLY private organizer-assertion
// material in the system: other services get the public key.
const organizerAssertionSigningKeyEnv = "CATALOG_ORGANIZER_ASSERTION_SIGNING_KEY"

// organizerAssertionKIDEnv names the key id stamped into every assertion, so a
// verifier can select the public key (`catalog-org/<id>`).
const organizerAssertionKIDEnv = "CATALOG_ORGANIZER_ASSERTION_KID"

func run() error {
	internalToken, err := runtimecfg.InternalTokenFromEnv()
	if err != nil {
		return err
	}
	// The back office's credential for catalog writes (TKT-191). Read before any
	// dependency so a misconfigured deployment fails fast rather than starting up
	// and refusing every write at runtime. Separate from INTERNAL_SERVICE_TOKEN
	// on purpose: that one opens every service, this one opens catalog writes.
	staffWriteToken, err := runtimecfg.RequiredCredential(staffWriteTokenEnv, "", runtimecfg.CredentialMinBytes)
	if err != nil {
		return err
	}
	// The whole point of a second credential is that it opens LESS than the first
	// (ADR-042: this one opens catalog writes, INTERNAL_SERVICE_TOKEN opens every
	// service's internal surface). Set them to the same value and that separation
	// silently evaporates — the back office would be holding, under a different
	// name, the credential that unlocks commerce's refunds and inventory's
	// operational holds. Nothing else in the system would notice, so refuse here.
	// Neither value is echoed.
	//
	// Comparing the RAW strings is sound because RequiredCredential has already
	// refused every value HTTP would NORMALIZE — specifically edge whitespace,
	// which header parsing strips, so " secret " and "secret" would be one
	// credential on the wire while differing here. Without
	// that refusal upstream, this comparison would report success while the
	// boundary it protects was already gone.
	//
	// The narrow claim is the true one: no two DISTINCT accepted values arrive
	// identical at a server, so `!=` here means "different on the wire". It is
	// NOT the broader claim that every accepted value is unproblematic — that is
	// a statement about transmissibility, which is RequiredCredential's job and
	// is tested there by an actual round-trip.
	if staffWriteToken == internalToken {
		return fmt.Errorf("%s must not equal INTERNAL_SERVICE_TOKEN: the separate credential exists "+
			"so the back office cannot reach other services' internal surfaces, and identical values "+
			"remove that boundary while looking configured", staffWriteTokenEnv)
	}
	// The organizer-assertion signing key (TKT-245). Required at startup for the
	// same reason as the credential above: a catalog running without it mints
	// nothing and verifies nothing, so every back-office write would 401 while the
	// service looked healthy.
	assertionSeed, err := runtimecfg.RequiredCredential(organizerAssertionSigningKeyEnv, "", runtimecfg.CredentialMinBytes)
	if err != nil {
		return err
	}
	// It must differ from BOTH other values, and the reasons are different.
	//
	// Against INTERNAL_SERVICE_TOKEN: the usual blast-radius argument — one value
	// opening every service's internal surface must not also be the thing catalog
	// trusts to name a tenant.
	//
	// Against CATALOG_STAFF_WRITE_TOKEN the argument is sharper. The assertion
	// exists so that holding the write credential does NOT let a caller choose an
	// organizer. If the signing seed were that same value, any holder could mint
	// their own assertion for any tenant, and the boundary would be exactly as
	// absent as before — while every test, header and log line said it was there.
	//
	// Compared as KEY MATERIAL, not as strings: a credential that differs from the
	// seed's string but decodes to the same 32 bytes (another base64 variant,
	// non-canonical trailing bits, or hex) gives its holder the seed all the same.
	seed, err := api.DecodeOrganizerAssertionSeed(assertionSeed)
	if err != nil {
		return fmt.Errorf("%s: %w", organizerAssertionSigningKeyEnv, err)
	}
	if api.EncodesOrganizerAssertionSeed(internalToken, seed) || api.EncodesOrganizerAssertionSeed(staffWriteToken, seed) {
		return fmt.Errorf("%s must differ from INTERNAL_SERVICE_TOKEN and %s: a signing key equal to "+
			"the write credential lets anyone who can write mint their own tenancy, which is the "+
			"boundary this key exists to create", organizerAssertionSigningKeyEnv, staffWriteTokenEnv)
	}
	assertionSigner, err := api.NewOrganizerAssertionSigner(assertionSeed, os.Getenv(organizerAssertionKIDEnv))
	if err != nil {
		// The constructor's errors name the variable's problem and never echo it.
		return fmt.Errorf("%s / %s: %w", organizerAssertionSigningKeyEnv, organizerAssertionKIDEnv, err)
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

	// Migrations ran out-of-band before this process started (ADR-022): the
	// `migrate` subcommand, as a one-shot job the service depends on.

	nc, err := nats.Connect(os.Getenv("NATS_URL"),
		nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1))
	if err != nil {
		return fmt.Errorf("nats connect: %w", err)
	}
	defer nc.Close()

	publisher, err := events.NewJetStream(nc)
	if err != nil {
		return fmt.Errorf("jetstream: %w", err)
	}

	// Abuse telemetry for the staff-login limiter (TKT-195). Built here, not
	// inside NewServer, because registering a counter needs the real meter that
	// obs.Setup above installed -- the same shape as access's scanner telemetry.
	//
	// A failure here is fatal rather than degraded: the limiter still refuses
	// without it, but a catalog running blind to credential-stuffing pressure is
	// a state an operator should be told about at boot rather than discover when
	// they go looking for a metric that was never registered.
	staffLoginTelemetry, err := api.NewStaffLoginTelemetry(log, otel.Meter("ticketing/catalog/staff"))
	if err != nil {
		return fmt.Errorf("staff login telemetry: %w", err)
	}

	st := store.NewPostgres(db)
	apiHandler, err := api.NewRouter(
		api.NewServer(st, publisher, log, internalToken, staffWriteToken).
			WithOrganizerAssertionSigner(assertionSigner).
			WithStaffLoginTelemetry(staffLoginTelemetry),
		config.ValidateResponses)
	if err != nil {
		return fmt.Errorf("api router: %w", err)
	}

	r := chi.NewRouter()
	r.Method(http.MethodGet, "/healthz", httpx.Healthz(serviceName,
		service.DBCheck(db),
		service.NATSCheck(nc.IsConnected),
	))
	r.Mount("/", apiHandler)

	srv := service.NewServer(serviceName, config.HTTP, log, r)

	// The relay sends the domain events that a handler left owed. It stops before db and nc close.
	relayCtx, stopRelay := context.WithCancel(ctx)
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		emission.NewRelay(st, emission.New(publisher, st, log), emission.RelayInterval, log).Run(relayCtx)
	}()
	defer func() {
		stopRelay()
		<-relayDone
	}()

	return service.Serve(ctx, log, srv, nil)
}
