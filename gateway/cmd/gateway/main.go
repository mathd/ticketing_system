// API gateway (US-001): the single public entry point (ADR-002).
// Scaffold-only behavior: an explicit route table proxies /api/<service>/*
// to registered services and / to the storefront — real public contracts
// arrive with US-002's OpenAPI work and must be registered here explicitly.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"ticketing/shared/cmdline"
	"ticketing/shared/httpx"
	"ticketing/shared/obs"
	"ticketing/shared/runtimecfg"
)

const serviceName = "gateway"

// routes is the explicit registration table: public prefix -> upstream env var.
var routes = map[string]string{
	"/api/catalog/":   "CATALOG_URL",
	"/api/inventory/": "INVENTORY_URL",
	"/api/commerce/":  "COMMERCE_URL",
	"/api/payments/":  "PAYMENTS_URL",
	"/api/access/":    "ACCESS_URL",
	"/scanner/":       "SCANNER_URL",
	"/admin/":         "BACKOFFICE_URL", // back-office shell (US-018); web shell, not path-stripped
	"/":               "STOREFRONT_URL", // catch-all LAST by construction (longest prefix wins)
}

// denyEncodedSeparators refuses any request whose path carries an encoded "/".
//
// The route table is the security boundary (ADR-002): /api/<svc>/internal/ is
// registered to a NotFoundHandler so internal routes are unreachable from the edge by
// construction. That construction rests on ServeMux agreeing with the upstream service
// about where the segment boundaries are, and it does not: ServeMux matches escaped
// paths segment by segment, so "internal%2Fholds" is a single segment that misses the
// literal "internal" child and falls through to the broader proxy registration — while
// the proxy's Rewrite reads the already-decoded r.URL.Path and hands the upstream an
// ordinary /internal/holds/... . One spelling of a path, two opinions about its shape.
//
// Nothing this gateway fronts takes a path parameter containing a slash — they are
// UUIDs and fixed words — so an encoded separator has no legitimate meaning here and is
// refused for every route rather than normalized. Refusing beats normalizing: a
// normalizer has to agree with three routers about the canonical form, which is the
// assumption that failed in the first place.
//
// RawPath is set only when the escaped form differs from the decoded Path, so this
// costs a substring check on the rare requests that carry any escaping at all.
func denyEncodedSeparators(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw := r.URL.RawPath; raw != "" && (strings.Contains(raw, "%2f") || strings.Contains(raw, "%2F")) {
			edgeDenied(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// securityHeaders sets the response headers every page and every API answer
// should carry, at the one place all of them pass through (ai-review S6).
//
// The gateway is the single public entry point (ADR-002), so this is the only
// hop that sees the storefront, the back office, the scanner shell and all five
// APIs — one middleware here beats the same three lines in two Astro
// middlewares, an nginx.conf and five services, each free to drift.
//
// What is set, and why only this much:
//
//   - nosniff — the QR route serves attacker-influenced bytes as image/png and
//     the JSON routes serve caller-supplied strings; content sniffing is what
//     turns either into an executable document.
//   - X-Frame-Options + CSP frame-ancestors — the seat picker and every staff
//     form were frameable. Both are sent because the CSP directive obsoletes the
//     header only for browsers that implement it.
//
// Deliberately NOT set here:
//
//   - A script/style CSP. It is the real defence-in-depth against the storefront
//     XSS that web/storefront/src/lib/session.ts names as the assertion-theft
//     path, and it cannot be added blind: Astro emits inline styles and hydration
//     scripts, so a starter policy has to be verified per app with `make browser`
//     before it stops being a way to break the storefront on deploy.
//   - Referrer-Policy. The browser default is already strict-origin-when-cross-
//     origin everywhere that matters, and setting it here would collide with the
//     one page that sets its own. TKT-226 is the standing warning: `no-referrer`
//     on the reset-password page 403'd every reset, because the origin gate reads
//     that header. A gateway-wide referrer policy needs the browser gate, not a
//     one-line guess.
//   - HSTS. There is no TLS to pin to yet, and an HSTS header over plain HTTP is
//     ignored by browsers — it belongs with the TLS termination that adds it.
//
// The values are filled in at WriteHeader time and only where the response has
// none, which is what makes them DEFAULTS rather than an override. Setting them
// up front instead looks simpler and is wrong: ReverseProxy ADDS the upstream's
// headers to this same map, so an app answering `X-Frame-Options: SAMEORIGIN`
// would ship both values and leave the browser to pick — the test pins this.
var securityHeaderDefaults = []struct{ name, value string }{
	{"X-Content-Type-Options", "nosniff"},
	{"X-Frame-Options", "DENY"},
	{"Content-Security-Policy", "frame-ancestors 'none'"},
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&securedWriter{ResponseWriter: w}, r)
	})
}

type securedWriter struct {
	http.ResponseWriter
	applied bool
}

// Unwrap is what keeps http.ResponseController working through this wrapper —
// the reverse proxy flushes streamed responses and hijacks upgrades through it,
// and a wrapper without Unwrap silently turns both into errors.
func (w *securedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *securedWriter) apply() {
	if w.applied {
		return
	}
	w.applied = true
	h := w.Header()
	for _, d := range securityHeaderDefaults {
		if h.Get(d.name) == "" {
			h.Set(d.name, d.value)
		}
	}
}

func (w *securedWriter) WriteHeader(code int) {
	w.apply()
	w.ResponseWriter.WriteHeader(code)
}

func (w *securedWriter) Write(b []byte) (int, error) {
	w.apply()
	return w.ResponseWriter.Write(b)
}

// edgeDeniedBody is the gateway's own refusal. It is deliberately distinguishable from
// `http.NotFound`'s generic "404 page not found", which chi and the services also emit:
// a test that wants to prove WHICH layer refused cannot do it with a body every layer
// can produce. Asserting a shared string would have looked like provenance and proved
// nothing — the failure this whole ticket is about (ai-review pass 2, F1).
//
// It says only that the edge refused, never which route table entry or why: enumerating
// the internal surface is the caller's problem to solve, not ours to help with.
const edgeDeniedBody = `{"error":"refused at the gateway edge"}`

func edgeDenied(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(edgeDeniedBody + "\n"))
}

func main() {
	result := execute(os.Args[1:], productionCommandCallbacks(), run)
	if result.Err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", serviceName, result.Err)
	}
	if result.ExitCode != 0 {
		os.Exit(result.ExitCode)
	}
}

type commandCallbacks struct {
	healthcheck func() int
}

func productionCommandCallbacks() commandCallbacks {
	return commandCallbacks{
		healthcheck: healthcheck,
	}
}

func execute(args []string, callbacks commandCallbacks, serve func() error) cmdline.Result {
	return cmdline.Dispatch(args, commandRegistry(callbacks), serve)
}

func commandRegistry(callbacks commandCallbacks) cmdline.Registry {
	return cmdline.Registry{
		"healthcheck": cmdline.ExitStatus(callbacks.healthcheck),
	}
}

func healthcheck() int {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://localhost:" + port() + "/healthz")
	if err != nil {
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func port() string {
	if p := os.Getenv("PORT"); p != "" {
		return p
	}
	return "8080"
}

// minimumWriteTimeout is the smallest HTTP_WRITE_TIMEOUT the gateway accepts
// (TKT-557, D5), the same minimum as Access behind it. Since TKT-336 the proxy
// budget is at least 30 s and strictly below the write timeout, and since
// TKT-632 it is also at least 5 s below it. Every value this guard refuses is
// therefore also refused by the proxy checks, and the proxy checks also refuse
// write timeouts from 30 s to below 35 s. The guard stays first so that the
// operator sees the write-timeout message for a value below 30 s.
const minimumWriteTimeout = 30 * time.Second

func run() error {
	httpConfig, mux, err := buildGateway()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log, shutdown, err := obs.Setup(ctx, serviceName)
	if err != nil {
		return fmt.Errorf("otel setup: %w", err)
	}
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = shutdown(sctx)
	}()

	registerHealthRoutes(mux, log)

	srv := newServer(httpConfig, mux, log)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	log.InfoContext(ctx, "listening", "addr", srv.Addr)

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}

// newServer builds the gateway's HTTP server around mux and applies the
// resolved HTTP configuration, which includes the write timeout. run calls it,
// so a test that calls it gets the production middleware chain and timeouts
// (TKT-632).
func newServer(httpConfig runtimecfg.HTTP, mux *http.ServeMux, log *slog.Logger) *http.Server {
	srv := &http.Server{
		Addr:    ":" + port(),
		Handler: obs.Middleware(serviceName, obs.RequestLogger(log, securityHeaders(denyEncodedSeparators(mux)))),
	}
	httpConfig.Apply(srv)
	return srv
}

// buildGateway resolves the gateway's HTTP and proxy configuration and
// registers every proxied route, before run creates any resource or listener.
// It holds the whole path from the environment to each route's budget, so a
// test can call it and inspect what the production route table received.
func buildGateway() (runtimecfg.HTTP, *http.ServeMux, error) {
	httpConfig, err := runtimecfg.GatewayHTTPFromEnv()
	if err != nil {
		return runtimecfg.HTTP{}, nil, fmt.Errorf("http configuration: %w", err)
	}
	if err := httpConfig.RequireWriteTimeoutAtLeast(minimumWriteTimeout); err != nil {
		return runtimecfg.HTTP{}, nil, fmt.Errorf("http configuration: %w", err)
	}
	proxyTimeout, err := runtimecfg.GatewayProxyTimeoutFromEnv(httpConfig.WriteTimeout)
	if err != nil {
		return runtimecfg.HTTP{}, nil, fmt.Errorf("gateway proxy timeout: %w", err)
	}
	mux := http.NewServeMux()
	if err := registerProxyRoutes(mux, proxyTimeout); err != nil {
		return runtimecfg.HTTP{}, nil, err
	}
	return httpConfig, mux, nil
}

// registerProxyRoutes registers one proxy per route-table entry, each with the
// same upstream budget. A missing or unparseable upstream URL is an error.
func registerProxyRoutes(mux *http.ServeMux, proxyTimeout time.Duration) error {
	// Longest-prefix registration; ServeMux ordering handles it.
	for prefix, envVar := range routes {
		target := os.Getenv(envVar)
		if target == "" {
			return fmt.Errorf("route %s: %s not set", prefix, envVar)
		}
		u, err := url.Parse(target)
		if err != nil {
			return fmt.Errorf("route %s: bad url %q: %w", prefix, target, err)
		}
		// Only /api/* prefixes are stripped; web shells (storefront at /,
		// scanner at /scanner/) are built to serve under their public path.
		stripAPIPrefix := strings.HasPrefix(prefix, "/api/")
		if stripAPIPrefix {
			mux.Handle(prefix+"internal/", http.HandlerFunc(edgeDenied))
		}
		mux.Handle(prefix, apiProxy(u, prefix, stripAPIPrefix, withProxyTimeout(proxyTimeout)))
	}
	return nil
}

// proxyTransport is the shared upstream transport for every proxied route.
//
// http.DefaultTransport leaves MaxIdleConnsPerHost at the package default of 2
// (net/http DefaultMaxIdleConnsPerHost), so past two concurrent requests to one
// upstream the gateway opens and discards a TCP connection per request — at the
// front door of the on-sale path, which is the moment concurrency is highest.
//
// Cloned rather than built fresh so the dialer, TLS config and HTTP/2 setup stay
// exactly as the standard library ships them; only the two idle ceilings move.
//
// One transport shared by all routes is deliberate: the idle pool inside it is
// keyed per host, so the upstreams already get independent pools, and a second
// transport would only fragment them.
var proxyTransport = func() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = 100
	t.MaxIdleConns = 500
	return obs.WrapTransport(t)
}()

const defaultProxyTimeout = runtimecfg.DefaultGatewayProxyTimeout

// errProxyBudgetExpired is the cause the proxy sets on its own timer (TKT-336,
// D10). ErrorHandler answers 504 only for this cause. A transport error that
// wraps context.DeadlineExceeded, such as a dial timeout, and an expired or
// canceled parent context are not the gateway's budget, and they get 502.
var errProxyBudgetExpired = errors.New("gateway proxy budget expired")

type proxyOptions struct {
	timeout time.Duration
}

type proxyOption func(*proxyOptions)

func withProxyTimeout(d time.Duration) proxyOption {
	return func(o *proxyOptions) {
		o.timeout = d
	}
}

// apiProxy builds the reverse proxy for one route-table entry. Extracted from run so
// the rewrite can be exercised against a real upstream — what the upstream actually
// receives is the only thing that settles whether an edge refusal held.
func apiProxy(u *url.URL, prefix string, stripAPIPrefix bool, opts ...proxyOption) http.Handler {
	cfg := proxyOptions{
		timeout: defaultProxyTimeout,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	rp := &httputil.ReverseProxy{
		Transport: proxyTransport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			if stripAPIPrefix {
				pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, strings.TrimSuffix(prefix, "/"))
				if pr.Out.URL.Path == "" {
					pr.Out.URL.Path = "/"
				}
			} else {
				pr.Out.URL.Path = pr.In.URL.Path
			}
			pr.SetXForwarded()
			markWriteNonReplayable(pr.Out)
		},
		// r can be the outbound request; its context is a child of the proxy's
		// timer context, so context.Cause still reports errProxyBudgetExpired.
		// A body copy that fails after ReverseProxy has written the upstream
		// headers does not come here: ReverseProxy aborts the response. A write
		// whose reused connection fails before upstream headers comes here once,
		// because the transport does not send it again (TKT-632). It gets 504
		// when the proxy budget has expired at the time this handler checks the
		// context, and 502 otherwise. A budget that expires after the transport
		// error and before this check therefore also gives 504.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, _ error) {
			if errors.Is(context.Cause(r.Context()), errProxyBudgetExpired) {
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeoutCause(r.Context(), cfg.timeout, errProxyBudgetExpired)
		defer cancel()
		rp.ServeHTTP(w, r.WithContext(ctx))
	})
}

// markWriteNonReplayable stops the transport from sending a proxied write
// twice (TKT-632, D3). On a reused connection, Go's HTTP/1 transport sends a
// request again in three cases:
//   - The read of the first response byte failed, and the request is
//     replayable: it has no body or can rewind its body with GetBody, and it
//     is a read or carries Idempotency-Key or X-Idempotency-Key.
//   - The server closed the idle connection (errServerClosedIdle), and the
//     request is replayable by the same conditions.
//   - The transport wrote no byte (nothingWrittenError), and the request has
//     no body or has GetBody. This case ignores the method and the headers.
//
// A non-nil body that is not http.NoBody, with no GetBody, fails all three.
// In the Go source it also stops an HTTP/2 resend after REFUSED_STREAM or a
// retryable GOAWAY. HTTP/2 can still replace an unusable connection before it
// sends the stream, and that sends no request. ReverseProxy sets a zero-length
// inbound body to nil before Rewrite, so a bodyless write gets an empty reader.
// Over HTTP/1, the transport then frames a bodyless POST, PUT or PATCH as an
// empty chunked body. The four read methods keep the standard transport
// retries. Pools, headers and the request context do not change.
func markWriteNonReplayable(out *http.Request) {
	switch out.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return
	}
	out.GetBody = nil
	if out.Body == nil || out.Body == http.NoBody {
		out.Body = io.NopCloser(http.NoBody)
	}
}

// registerHealthRoutes keeps the three health questions separate. Gateway
// liveness has no downstream dependency. The aggregate liveness endpoint is a
// diagnostic view of running processes. Readiness asks whether those processes
// can currently keep their operational promises.
func registerHealthRoutes(mux *http.ServeMux, log interface {
	InfoContext(context.Context, string, ...any)
}) {
	mux.Handle("GET /healthz", httpx.Healthz(serviceName))
	mux.Handle("GET /healthz/all", aggregateServiceHealth(log, "/healthz"))
	mux.Handle("GET /readyz", aggregateServiceHealth(log, "/readyz"))
}

// backends returns the five service probe URLs from the route table.
func backends(checkPath string) map[string]string {
	m := make(map[string]string)
	for prefix, envVar := range routes {
		if !strings.HasPrefix(prefix, "/api/") {
			continue
		}
		name := strings.Trim(strings.TrimPrefix(prefix, "/api/"), "/")
		m[name] = strings.TrimSuffix(os.Getenv(envVar), "/") + checkPath
	}
	return m
}

// aggregateServiceHealth probes one health path on every service concurrently
// with a 2s per-downstream timeout. It returns 200 iff all probes are up, else
// 503. Response is
// {"status":..., "services":{name: "up"|"down"|"timeout"}}. This call is
// also the trace-propagation demo: one trace covers gateway and services.
func aggregateServiceHealth(log interface {
	InfoContext(context.Context, string, ...any)
}, checkPath string) http.Handler {
	client := obs.Client()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		results := make(map[string]string)
		var mu sync.Mutex
		var wg sync.WaitGroup
		for name, target := range backends(checkPath) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
				defer cancel()
				status := probe(ctx, client, target)
				mu.Lock()
				results[name] = status
				mu.Unlock()
			}()
		}
		wg.Wait()

		overall, code := "ok", http.StatusOK
		for _, s := range results {
			if s != "up" {
				overall, code = "degraded", http.StatusServiceUnavailable
				break
			}
		}
		log.InfoContext(r.Context(), "service health fan-out", "probe_path", checkPath, "status", overall)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": overall, "services": results})
	})
}

func probe(ctx context.Context, client *http.Client, target string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "down"
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "timeout"
		}
		return "down"
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		return "up"
	}
	return "down"
}
