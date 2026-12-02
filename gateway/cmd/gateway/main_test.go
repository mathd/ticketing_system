package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	otrace "go.opentelemetry.io/otel/trace"
	"ticketing/shared/obs"
	"ticketing/shared/runtimecfg"
)

// gatewayChildEnv makes this test binary run the real gateway entrypoint in a
// child process (TKT-557). TestMain dispatches it.
const gatewayChildEnv = "TKT557_GATEWAY_CHILD"

func TestMain(m *testing.M) {
	if os.Getenv(gatewayChildEnv) == "run" {
		if err := run(); err != nil {
			fmt.Fprintf(os.Stderr, "child error: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type discardInfoLogger struct{}

func (discardInfoLogger) InfoContext(context.Context, string, ...any) {}

// Gateway liveness and readiness answer different questions. A running service
// may still refuse traffic while it cannot keep an operational promise. The
// gateway must preserve that distinction at the routes an operator probes.
func TestGatewayReadinessProbesDownstreamReadiness(t *testing.T) {
	var mu sync.Mutex
	seen := make(map[string]int)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path]++
		mu.Unlock()

		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/readyz":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	serviceCount := 0
	for prefix, envVar := range routes {
		if !strings.HasPrefix(prefix, "/api/") {
			continue
		}
		t.Setenv(envVar, upstream.URL)
		serviceCount++
	}

	mux := http.NewServeMux()
	registerHealthRoutes(mux, discardInfoLogger{})

	for _, tc := range []struct {
		path string
		want int
	}{
		{path: "/healthz", want: http.StatusOK},
		{path: "/healthz/all", want: http.StatusOK},
		{path: "/readyz", want: http.StatusServiceUnavailable},
	} {
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if res.Code != tc.want {
			t.Errorf("GET %s status = %d, want %d", tc.path, res.Code, tc.want)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if got := seen["/healthz"]; got != serviceCount {
		t.Errorf("downstream /healthz probes = %d, want %d", got, serviceCount)
	}
	if got := seen["/readyz"]; got != serviceCount {
		t.Errorf("downstream /readyz probes = %d, want %d", got, serviceCount)
	}
}

// An encoded separator must not be able to walk past the /internal/ boundary.
//
// ServeMux matches escaped paths segment by segment, so "internal%2Fholds" is ONE
// segment and does not match the literal "internal" child — the request falls through
// to the broader /api/<svc>/ proxy registration. The proxy's Rewrite then works from
// r.URL.Path, which is already decoded, so the upstream service receives a perfectly
// ordinary /internal/holds/{id}/confirm and the edge refusal never happened.
//
// Found by the TKT-124 adversarial review. It is not specific to inventory or to the
// hold transitions: every /api/<svc>/internal/* route was reachable this way, which is
// why the guard sits in front of the whole mux rather than on one prefix.
func TestEncodedSeparatorCannotReachInternalRoutes(t *testing.T) {
	// A REAL upstream behind the REAL proxy: what the service receives is the only
	// thing that settles whether an edge refusal held. A stub that ignores the request
	// path would report "200, proxied" without ever showing what got proxied — which
	// is how a rewrite that decodes a separator would slip past this test.
	var gotPath, gotRawPath, gotRequestURI string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotRawPath, gotRequestURI = r.URL.Path, r.URL.RawPath, r.RequestURI
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/api/inventory/internal/", http.HandlerFunc(edgeDenied))
	mux.Handle("/api/inventory/", apiProxy(upstreamURL, "/api/inventory/", true))
	guarded := denyEncodedSeparators(mux)

	const id = "00000000-0000-0000-0000-000000000001"
	for name, tc := range map[string]struct {
		path string
		want int
		why  string
	}{
		"encoded separator, lowercase": {"/api/inventory/internal%2fholds/" + id + "/confirm", http.StatusNotFound,
			"the bypass this guard exists for"},
		"encoded separator, uppercase": {"/api/inventory/internal%2Fholds/" + id + "/confirm", http.StatusNotFound,
			"case in the escape must not matter"},
		"encoded separator, another internal route": {"/api/inventory/internal%2Fslots/" + id + "/capacity-adjustments", http.StatusNotFound,
			"the bypass was never specific to the hold transitions"},
		"plain internal route": {"/api/inventory/internal/holds/" + id + "/confirm", http.StatusNotFound,
			"the ordinary edge refusal still works"},
		"public route, no escaping": {"/api/inventory/holds", http.StatusOK,
			"the guard must not break ordinary traffic"},
		// %252F decodes to the literal text "%2F" — a character sequence inside one
		// segment, not a separator. It cannot walk the boundary, so the gateway is right
		// to pass it on. The assertion below on what the upstream RECEIVED is what makes
		// this case worth having: it fails if a future rewrite ever turns it into a "/".
		"double-encoded is text, not a separator": {"/api/inventory/internal%252Fholds/" + id + "/confirm", http.StatusOK,
			"double-encoding yields no separator, so no boundary is crossed at the edge"},
	} {
		t.Run(name, func(t *testing.T) {
			gotPath, gotRawPath, gotRequestURI = "", "", ""
			res := httptest.NewRecorder()
			guarded.ServeHTTP(res, httptest.NewRequest(http.MethodPost, tc.path, nil))
			if res.Code != tc.want {
				t.Fatalf("%s: status=%d want=%d — %s", tc.path, res.Code, tc.want, tc.why)
			}
			// Whatever reached the upstream must not contain an internal route with a
			// real separator. This is the assertion that survives a rewrite change: a
			// status code says the edge answered, not what the service was asked to do.
			if strings.HasPrefix(gotPath, "/internal/") {
				t.Fatalf("%s: upstream received internal path %q (rawpath=%q requesturi=%q) — the boundary leaked",
					tc.path, gotPath, gotRawPath, gotRequestURI)
			}
		})
	}
}

// The gateway's refusal must be distinguishable from every other layer's 404, or a test
// asserting "the edge refused" is asserting nothing (ai-review pass 2, F1).
func TestEdgeDenialIsDistinguishableFromAGenericNotFound(t *testing.T) {
	res := httptest.NewRecorder()
	edgeDenied(res, httptest.NewRequest(http.MethodGet, "/api/inventory/internal/whatever", nil))

	if res.Code != http.StatusNotFound {
		t.Fatalf("status=%d want=404", res.Code)
	}
	if got := strings.TrimSpace(res.Body.String()); got != edgeDeniedBody {
		t.Fatalf("body=%q want=%q", got, edgeDeniedBody)
	}
	if got := res.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("content-type=%q want=application/json", got)
	}
	// The specific thing that must never be true again: matching what net/http, chi and
	// the services all emit.
	generic := httptest.NewRecorder()
	http.NotFound(generic, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.TrimSpace(generic.Body.String()) == strings.TrimSpace(res.Body.String()) {
		t.Fatal("the edge refusal is byte-identical to http.NotFound — provenance assertions built on it prove nothing")
	}
}

// The back-office (US-018) is a web shell like the scanner: registered at a
// non-/api/ prefix, NOT path-stripped (it serves under /admin/). This pins the
// route table so a careless edit can't drop the admin route or promote the
// storefront catch-all above it.
func TestBackofficeRoute(t *testing.T) {
	if routes["/admin/"] != "BACKOFFICE_URL" {
		t.Fatalf("gateway must proxy /admin/ to BACKOFFICE_URL, got %q", routes["/admin/"])
	}
	// The catch-all stays the storefront; longest-prefix (ServeMux) resolves
	// /admin/ ahead of / regardless of map order. The strip logic keys on the
	// /api/ prefix, so a non-/api/ web shell like /admin/ is passed through
	// intact — that behavior is exercised end-to-end by the smoke suite.
	if routes["/"] != "STOREFRONT_URL" {
		t.Fatalf("/ must remain the storefront catch-all, got %q", routes["/"])
	}
}

// A caller cannot forge the client IP that commerce rate-limits on (TKT-224).
//
// commerce keys its per-source budget on X-Forwarded-For (services/commerce/internal/api/ratelimit.go),
// which is only safe because of what this proxy does with the header: the Rewrite
// hook receives an outbound request with the inbound X-Forwarded-* already
// STRIPPED, and SetXForwarded then writes the connecting peer. A forged chain is
// discarded, not appended to — so there is no attacker-controlled prefix for the
// limiter to mistake for the client.
//
// This is asserted against the REAL proxy rather than reasoned about from the
// httputil docs, because the difference between "replaces" and "appends" is the
// difference between a limiter and a bypass, and Director (the older hook) does
// append. If a future change swaps Rewrite for Director, this test is what says
// so — and commerce's "take the last element" would then become load-bearing
// rather than belt-and-braces.
func TestAForgedXForwardedForDoesNotReachTheUpstream(t *testing.T) {
	var got []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header["X-Forwarded-For"]
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/api/commerce/", apiProxy(upstreamURL, "/api/commerce/", true))

	const peer = "203.0.113.9"
	for name, forged := range map[string]string{
		"no header at all":     "",
		"one forged hop":       "1.2.3.4",
		"a whole forged chain": "1.2.3.4, 5.6.7.8",
		"a forged private hop": "10.0.0.1",
	} {
		t.Run(name, func(t *testing.T) {
			got = nil
			req := httptest.NewRequest(http.MethodPost, "/api/commerce/customers", nil)
			req.RemoteAddr = peer + ":44444"
			if forged != "" {
				req.Header.Set("X-Forwarded-For", forged)
			}
			mux.ServeHTTP(httptest.NewRecorder(), req)

			if len(got) != 1 || got[0] != peer {
				t.Fatalf("upstream saw X-Forwarded-For %#v, want exactly [%q] — a forged hop survived, "+
					"so commerce's per-source rate limit is forgeable", got, peer)
			}
		})
	}
}

// The headers must reach BOTH a proxied answer and the gateway's own refusal —
// a middleware installed inside the mux would cover only one of them, and the
// refusal path is exactly where a framed page would be served from a 404.
//
// The upstream here sets one of the three itself, which pins the override
// direction: what the application says wins over the blanket default, because a
// page that needs SAMEORIGIN framing must be able to say so without editing the
// gateway.
func TestSecurityHeadersOnEveryAnswer(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	upstreamURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.Handle("/api/inventory/internal/", http.HandlerFunc(edgeDenied))
	mux.Handle("/api/inventory/", apiProxy(upstreamURL, "/api/inventory/", true))
	handler := securityHeaders(denyEncodedSeparators(mux))

	srv := httptest.NewServer(handler)
	defer srv.Close()

	for _, tc := range []struct{ name, path, wantFrame string }{
		{"proxied answer", "/api/inventory/holds", "SAMEORIGIN"},
		{"edge refusal", "/api/inventory/internal/holds", "DENY"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := srv.Client().Get(srv.URL + tc.path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := resp.Header.Get("Content-Security-Policy"); got != "frame-ancestors 'none'" {
				t.Errorf("Content-Security-Policy = %q, want frame-ancestors 'none'", got)
			}
			if got := resp.Header.Values("X-Frame-Options"); len(got) != 1 || got[0] != tc.wantFrame {
				t.Errorf("X-Frame-Options = %v, want [%s]", got, tc.wantFrame)
			}
		})
	}
}

func TestGatewayCommandRegistry(t *testing.T) {
	healthcheckRuns := 0
	callbacks := commandCallbacks{
		healthcheck: func() int {
			healthcheckRuns++
			return 7
		},
	}

	t.Run("healthcheck runs and returns exit status", func(t *testing.T) {
		healthcheckRuns = 0
		got := execute([]string{"healthcheck"}, callbacks, func() error {
			t.Fatal("server ran after healthcheck was selected")
			return nil
		})
		if got.Name != "healthcheck" || got.ExitCode != 7 || got.Err != nil {
			t.Fatalf("got = %+v, want healthcheck with exit 7", got)
		}
		if healthcheckRuns != 1 {
			t.Fatalf("healthcheck ran %d times, want 1", healthcheckRuns)
		}
	})

	t.Run("healthcheck rejects trailing arguments", func(t *testing.T) {
		healthcheckRuns = 0
		serverRuns := 0
		got := execute([]string{"healthcheck", "extra"}, callbacks, func() error {
			serverRuns++
			return nil
		})
		if got.Name != "healthcheck" || got.ExitCode == 0 || got.Err == nil {
			t.Fatalf("got = %+v, want error for trailing arguments", got)
		}
		if healthcheckRuns != 0 || serverRuns != 0 {
			t.Fatalf("healthcheck=%d server=%d, want 0", healthcheckRuns, serverRuns)
		}
	})

	t.Run("unknown command is rejected without starting server", func(t *testing.T) {
		serverRuns := 0
		got := execute([]string{"not-a-command"}, callbacks, func() error {
			serverRuns++
			return nil
		})
		if got.Name != "not-a-command" || got.ExitCode == 0 || got.Err == nil {
			t.Fatalf("got = %+v, want error for unknown command", got)
		}
		if serverRuns != 0 {
			t.Fatalf("server ran %d times, want 0", serverRuns)
		}
	})

	t.Run("empty arguments starts server", func(t *testing.T) {
		serverRuns := 0
		got := execute(nil, callbacks, func() error {
			serverRuns++
			return nil
		})
		if got.Name != "" || got.ExitCode != 0 || got.Err != nil {
			t.Fatalf("got = %+v, want server run", got)
		}
		if serverRuns != 1 {
			t.Fatalf("server ran %d times, want 1", serverRuns)
		}
	})
}

func TestGatewayProxyTimeoutPreHeaderReturns504(t *testing.T) {
	var upstreamRequests atomic.Int32
	headerRelease := make(chan struct{})
	upstreamCanceled := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		select {
		case <-headerRelease:
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
			select {
			case upstreamCanceled <- struct{}{}:
			default:
			}
			return
		}
	}))
	defer func() {
		close(headerRelease)
		upstream.Close()
	}()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	proxy := apiProxy(u, "/api/test/", true, withProxyTimeout(1*time.Second))
	srv := httptest.NewServer(securityHeaders(proxy))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/test/slow", strings.NewReader("client-body"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want %d (504 Gateway Timeout)", resp.StatusCode, http.StatusGatewayTimeout)
	}

	if got := upstreamRequests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want 1 (no automatic retries on write)", got)
	}

	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream context was not canceled after proxy deadline exceeded")
	}
}

func TestGatewayProxyTimeoutPostHeaderAbortsStream(t *testing.T) {
	bodyRelease := make(chan struct{})
	upstreamCanceled := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = w.Write([]byte("initial-chunk"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-bodyRelease:
			_, _ = w.Write([]byte("-final-chunk"))
		case <-r.Context().Done():
			select {
			case upstreamCanceled <- struct{}{}:
			default:
			}
			return
		}
	}))
	defer func() {
		close(bodyRelease)
		upstream.Close()
	}()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	proxy := apiProxy(u, "/api/test/", true, withProxyTimeout(1*time.Second))
	srv := httptest.NewServer(securityHeaders(proxy))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/test/stall", strings.NewReader("client-body"))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 OK (headers already sent, must not convert to 504)", resp.StatusCode)
	}

	body, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatalf("expected stream truncation/abort error, got nil with body: %q", string(body))
	}
	if errors.Is(readErr, context.DeadlineExceeded) {
		t.Fatalf("read timed out on client context deadline instead of proxy aborting stream: %v", readErr)
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("read timed out on client deadline instead of proxy aborting stream: %v", readErr)
	}
	if !errors.Is(readErr, io.ErrUnexpectedEOF) {
		t.Fatalf("expected premature stream termination (io.ErrUnexpectedEOF), got: %v", readErr)
	}
	if string(body) != "initial-chunk" {
		t.Fatalf("body = %q, want exact %q", string(body), "initial-chunk")
	}

	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream context was not canceled after post-header stall")
	}
}

// TKT-632 (COS 2, A2): the server write deadline starts when the request
// headers are read, before the proxy timer starts in the handler. With the
// accepted 5s headroom between the two, the client still receives the
// gateway's pre-header 504. This is the fast mechanism test: the proxy budget
// is scaled to 1s and the gap stays 5s. The real 30s/35s pair through the
// production setup is TestGatewayDefaultTimeoutsDeliverThePreHeader504.
func TestGatewayProxyTimeoutAtWriteHeadroomBoundary(t *testing.T) {
	const proxyBudget = time.Second
	const writeTimeout = proxyBudget + 5*time.Second

	var upstreamRequests atomic.Int32
	var cancelOnce sync.Once
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		// Hold before the response headers until the proxy cancels.
		<-r.Context().Done()
		cancelOnce.Do(func() { close(upstreamCanceled) })
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(securityHeaders(apiProxy(u, "/api/test/", true, withProxyTimeout(proxyBudget))))
	runtimecfg.HTTP{WriteTimeout: writeTimeout}.Apply(srv.Config)
	// Without a write deadline the server would also deliver the 504, so the
	// test must prove that the deadline is on the real server.
	if srv.Config.WriteTimeout != writeTimeout {
		t.Fatalf("server WriteTimeout = %v, want %v", srv.Config.WriteTimeout, writeTimeout)
	}
	srv.Start()
	defer srv.Close()

	// The watchdog is beyond the write deadline, so a lost 504 is a client
	// error and not a client timeout that hides it.
	client := &http.Client{Timeout: writeTimeout + 4*time.Second}
	start := time.Now()
	resp, err := client.Post(srv.URL+"/api/test/slow", "text/plain", strings.NewReader("client-body"))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("the client received no response after %v: %v", elapsed, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read 504 body: %v", err)
	}
	if resp.StatusCode != http.StatusGatewayTimeout || len(body) != 0 {
		t.Fatalf("status = %d body = %q, want an empty 504", resp.StatusCode, body)
	}
	if elapsed < proxyBudget || elapsed >= writeTimeout {
		t.Fatalf("504 after %v, want it after the %v proxy budget and before the %v write deadline", elapsed, proxyBudget, writeTimeout)
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("the upstream request was not canceled after the proxy budget expired")
	}
	if got := upstreamRequests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
}

// withProcessEnv sets and unsets environment variables while fn runs, and
// restores them before it returns. t.Setenv keeps its change until the test
// ends, and a test that calls it cannot call t.Parallel. Call this only before
// t.Parallel, while no other test of this package runs.
func withProcessEnv(t *testing.T, set map[string]string, unset []string, fn func()) {
	t.Helper()
	type saved struct {
		value string
		ok    bool
	}
	prev := map[string]saved{}
	remember := func(name string) {
		if _, done := prev[name]; !done {
			value, ok := os.LookupEnv(name)
			prev[name] = saved{value: value, ok: ok}
		}
	}
	defer func() {
		for name, p := range prev {
			if p.ok {
				_ = os.Setenv(name, p.value)
			} else {
				_ = os.Unsetenv(name)
			}
		}
	}()
	for _, name := range unset {
		remember(name)
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unsetenv %s: %v", name, err)
		}
	}
	for name, value := range set {
		remember(name)
		if err := os.Setenv(name, value); err != nil {
			t.Fatalf("setenv %s: %v", name, err)
		}
	}
	fn()
}

// TKT-632 (D7): the accepted default pair delivers the pre-header 504 through
// the production setup. With GATEWAY_PROXY_TIMEOUT and HTTP_WRITE_TIMEOUT
// absent, buildGateway resolves the 30s budget and the 35s write timeout and
// registers the routes. newServer, which run calls, applies the resolved write
// timeout to the real server. The test applies no timeout itself. The upstream
// holds before its response headers. The client must receive the gateway's
// empty 504 after the 30s budget and before the 35s write deadline. The test
// waits 30s, so it runs in parallel.
func TestGatewayDefaultTimeoutsDeliverThePreHeader504(t *testing.T) {
	const wantProxy = 30 * time.Second
	const wantWrite = 35 * time.Second

	var upstreamRequests atomic.Int32
	var cancelOnce sync.Once
	upstreamCanceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		// Hold before the response headers until the proxy cancels.
		<-r.Context().Done()
		cancelOnce.Do(func() { close(upstreamCanceled) })
	}))
	t.Cleanup(upstream.Close)

	routeEnv := map[string]string{}
	for _, envVar := range routes {
		routeEnv[envVar] = upstream.URL
	}
	var srv *http.Server
	withProcessEnv(t, routeEnv, []string{"GATEWAY_PROXY_TIMEOUT", "HTTP_WRITE_TIMEOUT"}, func() {
		httpConfig, mux, err := buildGateway()
		if err != nil {
			t.Fatalf("buildGateway: %v", err)
		}
		srv = newServer(httpConfig, mux, slog.New(slog.DiscardHandler))
	})
	t.Parallel()

	// Without a write deadline the server would also deliver the 504, so the
	// test must prove that the production setup put the deadline on the server.
	if srv.WriteTimeout != wantWrite {
		t.Fatalf("server WriteTimeout = %v, want the resolved default %v", srv.WriteTimeout, wantWrite)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	// The watchdog is beyond the write deadline, so a lost 504 is a client
	// error and not a client timeout that hides it.
	client := &http.Client{Timeout: wantWrite + 5*time.Second}
	start := time.Now()
	resp, err := client.Post("http://"+ln.Addr().String()+"/api/access/scans", "application/json", strings.NewReader(`{}`))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("the client received no response after %v: %v", elapsed, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read 504 body: %v", err)
	}
	if resp.StatusCode != http.StatusGatewayTimeout || len(body) != 0 {
		t.Fatalf("status = %d body = %q, want an empty 504", resp.StatusCode, body)
	}
	if elapsed < wantProxy || elapsed >= wantWrite {
		t.Fatalf("504 after %v, want it after the %v proxy budget and before the %v write deadline", elapsed, wantProxy, wantWrite)
	}
	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("the upstream request was not canceled after the proxy budget expired")
	}
	if got := upstreamRequests.Load(); got != 1 {
		t.Fatalf("upstream requests = %d, want 1", got)
	}
}

func TestGatewayProxyWebSocketUpgrade(t *testing.T) {
	upstreamDone := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected websocket upgrade", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack not supported", http.StatusInternalServerError)
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("upstream hijack failed: %v", err)
			return
		}
		defer func() {
			_ = conn.Close()
			close(upstreamDone)
		}()

		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n\r\n")
		_ = buf.Flush()

		for {
			line, err := buf.ReadString('\n')
			if err != nil {
				return
			}
			_, _ = buf.WriteString("echo:" + line)
			_ = buf.Flush()
		}
	}))
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	proxy := apiProxy(u, "/api/test/", true, withProxyTimeout(1*time.Second))
	// Pass through securityHeaders to verify securedWriter.Unwrap() preserves http.Hijacker
	srv := httptest.NewServer(securityHeaders(proxy))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("net.Dial failed: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Bound overall connection to prevent hang if a broken mutation never finishes
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	req := "GET /api/test/ws HTTP/1.1\r\n" +
		"Host: " + srv.Listener.Addr().String() + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write handshake failed: %v", err)
	}

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: "GET"})
	if err != nil {
		t.Fatalf("http.ReadResponse failed: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status = %d, want 101 Switching Protocols", resp.StatusCode)
	}

	// Real bidirectional exchange
	for _, msg := range []string{"ping1\n", "ping2\n"} {
		if _, err := conn.Write([]byte(msg)); err != nil {
			t.Fatalf("write msg failed: %v", err)
		}
		echo, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read echo failed: %v", err)
		}
		if echo != "echo:"+msg {
			t.Fatalf("echo = %q, want %q", echo, "echo:"+msg)
		}
	}

	// Wait for proxy timeout (1s) to close the connection
	_, err = reader.ReadString('\n')
	if err == nil {
		t.Fatal("expected connection closure after proxy timeout, but read succeeded")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatalf("read timed out on client deadline instead of proxy closing connection: %v", err)
	}

	select {
	case <-upstreamDone:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream connection was not closed upon proxy cancellation")
	}
}

func TestGatewayProxyTracePropagation(t *testing.T) {
	exporter := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSyncer(exporter),
	)
	defer func() { _ = tp.Shutdown(context.Background()) }()

	upstreamHandler := obs.MiddlewareWithTracerProvider("upstream-service", tp, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	upstream := httptest.NewServer(upstreamHandler)
	defer upstream.Close()

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}

	proxy := apiProxy(u, "/api/upstream/", true)

	tracer := tp.Tracer("test-tracer")
	ctx, parentSpan := tracer.Start(context.Background(), "parent-client-call")

	req := httptest.NewRequest(http.MethodGet, "/api/upstream/test", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	parentSpan.End()

	if rec.Code != http.StatusOK {
		t.Fatalf("proxy status = %d, want 200", rec.Code)
	}

	spans := exporter.GetSpans()
	var parentSnap, clientSnap, serverSnap tracetest.SpanStub
	for _, s := range spans {
		switch {
		case s.Name == "parent-client-call":
			parentSnap = s
		case s.SpanKind == otrace.SpanKindClient:
			clientSnap = s
		case s.SpanKind == otrace.SpanKindServer:
			serverSnap = s
		}
	}

	if parentSnap.Name == "" {
		t.Fatalf("parent span not found in exported spans: %+v", spans)
	}
	if clientSnap.Name == "" {
		t.Fatalf("proxy client span not found in exported spans: %+v", spans)
	}
	if serverSnap.Name == "" {
		t.Fatalf("upstream server span not found in exported spans: %+v", spans)
	}

	traceID := parentSnap.SpanContext.TraceID()
	if !traceID.IsValid() {
		t.Fatal("parent trace ID is invalid")
	}
	if clientSnap.SpanContext.TraceID() != traceID {
		t.Errorf("client trace ID = %s, want %s", clientSnap.SpanContext.TraceID(), traceID)
	}
	if serverSnap.SpanContext.TraceID() != traceID {
		t.Errorf("server trace ID = %s, want %s", serverSnap.SpanContext.TraceID(), traceID)
	}

	if clientSnap.Parent.SpanID() != parentSnap.SpanContext.SpanID() {
		t.Errorf("client span parent = %s, want parent span ID %s", clientSnap.Parent.SpanID(), parentSnap.SpanContext.SpanID())
	}
	if serverSnap.Parent.SpanID() != clientSnap.SpanContext.SpanID() {
		t.Errorf("server span parent = %s, want client span ID %s", serverSnap.Parent.SpanID(), clientSnap.SpanContext.SpanID())
	}
}

// runGatewayChild runs the real gateway entrypoint in a child process with
// only the given variables and no route configuration. Every outcome is a
// startup error; a child that is still running after 30s failed to refuse.
func runGatewayChild(t *testing.T, env ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), gatewayChildEnv + "=run",
		"OTEL_SDK_DISABLED=true", "PORT=0"}, env...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the gateway did not stop within 30s: no startup check refused; output:\n%s", out)
	}
	if strings.Contains(string(out), "listening") {
		t.Fatalf("the refused gateway started a listener; output:\n%s", out)
	}
	return string(out), err
}

// TKT-557 (D5): the gateway refuses a resolved HTTP_WRITE_TIMEOUT below 30 s
// before any resource or listener. The child has no route configuration, so a
// deleted guard fails later on a different error; it never listens. The write
// floor runs before the proxy check, so the operator sees this message and not
// the proxy upper-bound message that 29s would also cause.
func TestGatewayStartupRefusesAWriteTimeoutBelow30s(t *testing.T) {
	out, err := runGatewayChild(t, "HTTP_WRITE_TIMEOUT=29s")
	if err == nil || !strings.Contains(out, "HTTP_WRITE_TIMEOUT must be at least 30s") {
		t.Fatalf("err=%v, want the write-timeout refusal; output:\n%s", err, out)
	}
}

// TKT-336 (D9): with both timeout variables absent, the gateway's own 35s write
// fallback and the 30s proxy default pass every startup check. The child then
// stops at the deliberately missing route configuration. The shared 30s
// resolver at this call site would refuse here with the proxy upper bound.
func TestGatewayStartupAcceptsTheDefaultTimeouts(t *testing.T) {
	out, err := runGatewayChild(t)
	if err == nil || !strings.Contains(out, "_URL not set") {
		t.Fatalf("err=%v, want the missing-route error after the configuration checks; output:\n%s", err, out)
	}
	if strings.Contains(out, "HTTP_WRITE_TIMEOUT") || strings.Contains(out, "GATEWAY_PROXY_TIMEOUT") {
		t.Fatalf("the default timeouts were refused; output:\n%s", out)
	}
}

// TKT-336 (D8, D12): an explicit 30s write timeout passes the TKT-557 floor, and
// the default 30s proxy budget is then not strictly below it. Startup refuses
// with the proxy upper-bound message. This is the operator upgrade case: an
// .env that pinned HTTP_WRITE_TIMEOUT=30s now stops the gateway.
func TestGatewayStartupRefusesAProxyBudgetEqualToTheWriteTimeout(t *testing.T) {
	out, err := runGatewayChild(t, "HTTP_WRITE_TIMEOUT=30s")
	if err == nil || !strings.Contains(out, "GATEWAY_PROXY_TIMEOUT (30s) must be less than HTTP_WRITE_TIMEOUT (30s)") {
		t.Fatalf("err=%v, want the proxy upper-bound refusal; output:\n%s", err, out)
	}
}

// TKT-632 (D1, D2): an explicit 34.999999999s write timeout passes the TKT-557
// floor and the strict upper bound against the default 30s proxy budget. It
// leaves 1ns less than the 5s headroom. Startup refuses with the headroom
// message before route setup, so the child never reaches the missing route.
func TestGatewayStartupRefusesInsufficientProxyWriteHeadroom(t *testing.T) {
	out, err := runGatewayChild(t, "HTTP_WRITE_TIMEOUT=34.999999999s")
	want := "GATEWAY_PROXY_TIMEOUT (30s) leaves 4.999999999s before HTTP_WRITE_TIMEOUT (34.999999999s); " +
		"the gateway needs at least 5s to send its 504"
	if err == nil || !strings.Contains(out, want) {
		t.Fatalf("err=%v, want the headroom refusal; output:\n%s", err, out)
	}
	if strings.Contains(out, "_URL not set") || strings.Contains(out, "must be less than HTTP_WRITE_TIMEOUT") {
		t.Fatalf("the gateway reported another error; output:\n%s", out)
	}
}

func unsetEnv(t *testing.T, name string) {
	t.Helper()
	t.Setenv(name, "")
	if err := os.Unsetenv(name); err != nil {
		t.Fatalf("unsetenv %s: %v", name, err)
	}
}

// useProxyTransport replaces the shared upstream transport for one test. apiProxy
// reads the variable when it builds a route, so call this before buildGateway.
// Tests that use it must not run in parallel.
func useProxyTransport(t *testing.T, rt http.RoundTripper) {
	t.Helper()
	saved := proxyTransport
	proxyTransport = rt
	t.Cleanup(func() { proxyTransport = saved })
}

type recordedUpstreamCall struct {
	path        string
	deadline    time.Time
	hasDeadline bool
}

// recordingTransport answers 200 without a network and records the outbound
// path and context deadline of each request.
type recordingTransport struct {
	mu    sync.Mutex
	calls []recordedUpstreamCall
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	deadline, ok := r.Context().Deadline()
	rt.mu.Lock()
	rt.calls = append(rt.calls, recordedUpstreamCall{path: r.URL.Path, deadline: deadline, hasDeadline: ok})
	rt.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

func (rt *recordingTransport) take() []recordedUpstreamCall {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	calls := rt.calls
	rt.calls = nil
	return calls
}

// TKT-336 (D11, A1): the budget that each production route receives comes from
// the environment through buildGateway, the function run calls. The outbound
// deadline is read from a recording transport, so no test waits 30s. Monotonic
// readings around each call bound when the proxy started its timer.
func TestProductionProxyRoutesCarryTheResolvedBudget(t *testing.T) {
	requests := []struct {
		prefix, method, path, upstreamPath string
	}{
		{"/api/access/", http.MethodPost, "/api/access/scans", "/scans"},
		{"/api/access/", http.MethodPost, "/api/access/scans/reconciliations", "/scans/reconciliations"},
		{"/api/access/", http.MethodGet, "/api/access/scans/voided-tickets", "/scans/voided-tickets"},
		{"/api/catalog/", http.MethodGet, "/api/catalog/events", "/events"},
		{"/api/inventory/", http.MethodGet, "/api/inventory/holds", "/holds"},
		{"/api/commerce/", http.MethodPost, "/api/commerce/orders", "/orders"},
		{"/api/payments/", http.MethodGet, "/api/payments/charges", "/charges"},
		{"/scanner/", http.MethodGet, "/scanner/", "/scanner/"},
		{"/admin/", http.MethodGet, "/admin/events", "/admin/events"},
		{"/", http.MethodGet, "/events/some-show", "/events/some-show"},
	}
	covered := map[string]bool{}
	for _, r := range requests {
		covered[r.prefix] = true
	}
	for prefix := range routes {
		if !covered[prefix] {
			t.Fatalf("route %s has no request in this test", prefix)
		}
	}

	for _, tc := range []struct {
		name      string
		env       map[string]string
		wantWrite time.Duration
		wantProxy time.Duration
	}{
		{name: "defaults", wantWrite: 35 * time.Second, wantProxy: 30 * time.Second},
		{name: "overrides", env: map[string]string{"GATEWAY_PROXY_TIMEOUT": "40s", "HTTP_WRITE_TIMEOUT": "45s"},
			wantWrite: 45 * time.Second, wantProxy: 40 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unsetEnv(t, "GATEWAY_PROXY_TIMEOUT")
			unsetEnv(t, "HTTP_WRITE_TIMEOUT")
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			for _, envVar := range routes {
				t.Setenv(envVar, "http://upstream.invalid")
			}
			rt := &recordingTransport{}
			useProxyTransport(t, rt)

			httpConfig, mux, err := buildGateway()
			if err != nil {
				t.Fatalf("buildGateway: %v", err)
			}
			if httpConfig.WriteTimeout != tc.wantWrite {
				t.Fatalf("write timeout = %v, want %v", httpConfig.WriteTimeout, tc.wantWrite)
			}
			for _, r := range requests {
				res := httptest.NewRecorder()
				req := httptest.NewRequest(r.method, r.path, strings.NewReader(""))
				before := time.Now()
				mux.ServeHTTP(res, req)
				after := time.Now()
				calls := rt.take()
				if res.Code != http.StatusOK || len(calls) != 1 {
					t.Fatalf("%s %s: status %d with %d upstream calls, want 200 with 1", r.method, r.path, res.Code, len(calls))
				}
				call := calls[0]
				if call.path != r.upstreamPath {
					t.Errorf("%s %s: upstream path %q, want %q", r.method, r.path, call.path, r.upstreamPath)
				}
				if !call.hasDeadline {
					t.Errorf("%s %s: the upstream request has no deadline", r.method, r.path)
					continue
				}
				if call.deadline.Before(before.Add(tc.wantProxy)) || call.deadline.After(after.Add(tc.wantProxy)) {
					t.Errorf("%s %s: deadline is %v after the call started, want %v",
						r.method, r.path, call.deadline.Sub(before), tc.wantProxy)
				}
			}
		})
	}
}

type failingTransport struct {
	err   error
	calls atomic.Int32
}

func (ft *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	ft.calls.Add(1)
	return nil, ft.err
}

// TKT-336 (D10): the gateway answers 504 only when its own proxy timer expired.
// A transport error that wraps context.DeadlineExceeded while the timer is
// still live, and an error under a parent context that had already expired,
// both take the 502 fallback. The pre-header stall test covers the 504.
func TestGatewayProxyMapsOnlyItsOwnExpiryTo504(t *testing.T) {
	upstreamURL, err := url.Parse("http://upstream.invalid")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("transport deadline error while the proxy timer is live", func(t *testing.T) {
		ft := &failingTransport{err: fmt.Errorf("dial upstream: %w", context.DeadlineExceeded)}
		useProxyTransport(t, ft)
		proxy := apiProxy(upstreamURL, "/api/test/", true, withProxyTimeout(30*time.Second))
		res := httptest.NewRecorder()
		proxy.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/test/scans", strings.NewReader("{}")))
		if ft.calls.Load() != 1 {
			t.Fatalf("transport calls = %d, want 1", ft.calls.Load())
		}
		if res.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: the proxy timer did not expire", res.Code)
		}
	})

	t.Run("parent context already expired", func(t *testing.T) {
		ft := &failingTransport{err: errors.New("upstream connection refused")}
		useProxyTransport(t, ft)
		proxy := apiProxy(upstreamURL, "/api/test/", true, withProxyTimeout(30*time.Second))
		parent, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		if !errors.Is(parent.Err(), context.DeadlineExceeded) {
			t.Fatalf("parent context error = %v, want DeadlineExceeded", parent.Err())
		}
		res := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/test/scans", strings.NewReader("{}")).WithContext(parent)
		proxy.ServeHTTP(res, req)
		if res.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502: the parent expired, not the proxy timer", res.Code)
		}
	})
}

// TKT-336 (D3, D10): the proxy context derives from the incoming request. When
// the client leaves after the upstream has the request and long before the
// proxy timer can fire, the upstream sees its request canceled.
func TestGatewayProxyCancelsUpstreamWhenTheClientLeaves(t *testing.T) {
	received := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		once.Do(func() { close(received) })
		select {
		case <-r.Context().Done():
			close(upstreamCanceled)
		case <-release:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()
	defer close(release)

	u, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(securityHeaders(apiProxy(u, "/api/test/", true, withProxyTimeout(30*time.Second))))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/test/scans", strings.NewReader("client-body"))
	if err != nil {
		t.Fatal(err)
	}
	clientDone := make(chan error, 1)
	go func() {
		resp, err := srv.Client().Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		clientDone <- err
	}()

	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream did not receive the request")
	}
	cancel()
	select {
	case <-upstreamCanceled:
	case <-time.After(5 * time.Second):
		t.Fatal("the upstream request was not canceled after the client left; the proxy context does not derive from the request")
	}
	if err := <-clientDone; err == nil {
		t.Fatal("the canceled client request returned a response")
	}
}

// TKT-557 (COS-3): the gateway forwards Access's exact 500 and 503 answers
// unchanged — status, body and the Access headers — and adds its own security
// headers. It has no error rewrite: it cannot know whether Access committed.
func TestGatewayForwardsAccessFailuresUnchanged(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusServiceUnavailable, `{"error":"scanner device lookup unavailable"}` + "\n"},
		{http.StatusServiceUnavailable, `{"error":"scanner store unavailable"}` + "\n"},
		{http.StatusInternalServerError, `{"error":"request failed"}` + "\n"},
		{http.StatusInternalServerError, `{"error":"scanner device lookup failed"}` + "\n"},
	} {
		t.Run(fmt.Sprintf("%d %s", tc.status, strings.TrimSpace(tc.body)), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/scans" {
					t.Errorf("upstream path = %q, want /scans", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer upstream.Close()
			upstreamURL, err := url.Parse(upstream.URL)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.Handle("/api/access/internal/", http.HandlerFunc(edgeDenied))
			mux.Handle("/api/access/", apiProxy(upstreamURL, "/api/access/", true))
			srv := httptest.NewServer(securityHeaders(denyEncodedSeparators(mux)))
			defer srv.Close()

			resp, err := srv.Client().Post(srv.URL+"/api/access/scans", "application/json", strings.NewReader(`{"qr_payload":"x"}`))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || string(body) != tc.body {
				t.Fatalf("forwarded %d %q, want %d %q unchanged", resp.StatusCode, body, tc.status, tc.body)
			}
			if resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("Access headers changed: Content-Type=%q Cache-Control=%q", resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"))
			}
			if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Security-Policy") != "frame-ancestors 'none'" || resp.Header.Get("X-Frame-Options") != "DENY" {
				t.Errorf("security headers missing: %v", resp.Header)
			}
		})
	}
}
