package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ticketing/shared/obs"
)

// upstreamReceipt is one upstream attempt. The scripted upstream records it
// when it has parsed the request headers, before it reads the body, so an
// attempt that fails during the body upload also counts. bodyComplete is true
// when the upstream then read the complete body.
type upstreamReceipt struct {
	conn         int
	method       string
	header       http.Header
	body         string
	bodyComplete bool
}

// scriptedUpstream is a raw HTTP/1.1 upstream that controls each connection.
// On connection 1 it answers the first request with 204, so the gateway pool
// keeps that connection. It reads the complete second request on connection 1,
// records it, and closes the connection before any response byte. On every
// later connection it records each request and answers 204. A second receipt
// is therefore a second upstream attempt for the same gateway request.
type scriptedUpstream struct {
	ln *net.TCPListener
	wg sync.WaitGroup

	mu       sync.Mutex
	conns    []net.Conn
	receipts []upstreamReceipt
}

func newScriptedUpstream(t *testing.T) *scriptedUpstream {
	t.Helper()
	ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	u := &scriptedUpstream{ln: ln}
	u.wg.Add(1)
	go u.accept()
	t.Cleanup(func() {
		_ = ln.Close()
		u.mu.Lock()
		for _, c := range u.conns {
			_ = c.Close()
		}
		u.mu.Unlock()
		u.wg.Wait()
	})
	return u
}

func (u *scriptedUpstream) url(t *testing.T) *url.URL {
	t.Helper()
	parsed, err := url.Parse("http://" + u.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

func (u *scriptedUpstream) accept() {
	defer u.wg.Done()
	for {
		c, err := u.ln.Accept()
		if err != nil {
			return
		}
		u.mu.Lock()
		u.conns = append(u.conns, c)
		id := len(u.conns)
		u.mu.Unlock()
		u.wg.Add(1)
		go u.serve(c, id)
	}
}

func (u *scriptedUpstream) serve(c net.Conn, id int) {
	defer u.wg.Done()
	defer func() { _ = c.Close() }()
	br := bufio.NewReader(c)
	for n := 1; ; n++ {
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		if id == 1 && n == 1 {
			// The warm-up: a 204 has no body, so the transport returns the
			// connection to its idle pool before the gateway sees the response.
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				return
			}
			if _, err := io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\n"); err != nil {
				return
			}
			continue
		}
		u.mu.Lock()
		u.receipts = append(u.receipts, upstreamReceipt{conn: id, method: req.Method, header: req.Header.Clone()})
		i := len(u.receipts) - 1
		u.mu.Unlock()
		body, err := io.ReadAll(req.Body)
		u.mu.Lock()
		u.receipts[i].body = string(body)
		u.receipts[i].bodyComplete = err == nil
		u.mu.Unlock()
		if err != nil {
			return
		}
		if id == 1 {
			// The upstream read the whole request on the reused connection.
			// It closes before any response byte, as a crash after the write
			// committed would.
			return
		}
		if _, err := io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\n"); err != nil {
			return
		}
	}
}

// snapshot returns a copy of the receipts. The upstream records a receipt and
// reads its body before it answers or closes the connection, so each attempt
// that ended before the gateway answered is complete in the copy. The copy
// does not prove that no other attempt started: connAssignments counts the
// attempts.
func (u *scriptedUpstream) snapshot() []upstreamReceipt {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamReceipt(nil), u.receipts...)
}

// connAssignment is one connection that the transport gave to an outbound
// request. reused is true for a connection from the idle pool.
type connAssignment struct {
	path   string
	reused bool
}

// connTrace wraps the proxy transport and records each connection assignment
// with httptrace.GotConn. It attaches the trace to the outbound request before
// the real RoundTrip. The transport calls GotConn once for each attempt, its
// own retries included, before RoundTrip returns. Thus, when the gateway has
// answered, the record holds every attempt, and the count depends on no
// timer. httptrace.WithClientTrace keeps the hooks that ReverseProxy and the
// tracing transport attach.
type connTrace struct {
	base http.RoundTripper

	mu   sync.Mutex
	conn []connAssignment
}

func (ct *connTrace) RoundTrip(r *http.Request) (*http.Response, error) {
	path := r.URL.Path
	trace := &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			ct.mu.Lock()
			ct.conn = append(ct.conn, connAssignment{path: path, reused: info.Reused})
			ct.mu.Unlock()
		},
	}
	return ct.base.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
}

// assignments returns the connection assignments for one outbound path.
func (ct *connTrace) assignments(path string) []connAssignment {
	ct.mu.Lock()
	defer ct.mu.Unlock()
	var out []connAssignment
	for _, a := range ct.conn {
		if a.path == path {
			out = append(out, a)
		}
	}
	return out
}

// traceProxyTransport puts a connTrace around the current proxy transport for
// one test. Call it before apiProxy, which reads the transport when it builds
// the route.
func traceProxyTransport(t *testing.T) *connTrace {
	t.Helper()
	ct := &connTrace{base: proxyTransport}
	useProxyTransport(t, ct)
	return ct
}

// warmUp sends one GET through the gateway, so that the upstream connection 1
// is idle in the gateway pool for the next request.
func warmUp(t *testing.T, client *http.Client, gatewayURL string) {
	t.Helper()
	warm, err := client.Get(gatewayURL + "/api/test/warm")
	if err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	_, _ = io.Copy(io.Discard, warm.Body)
	_ = warm.Body.Close()
	if warm.StatusCode != http.StatusNoContent {
		t.Fatalf("warm-up status = %d, want 204", warm.StatusCode)
	}
}

// TKT-632 (COS 1): the gateway makes one upstream attempt for every proxied
// write, with or without a body. Go's transport replays a bodyless request
// that carries Idempotency-Key or X-Idempotency-Key, and a request with
// GetBody, when a reused connection fails before the first response byte. Each
// case below uses apiProxy and the production proxyTransport, warms the pool,
// and then sends the request on the reused connection, which the upstream
// closes after it reads the request. A connTrace around the transport counts
// the attempts. A write must get one connection, the reused one, and an empty
// 502. A read keeps the standard transport retry: it gets the reused
// connection and then a fresh one, and the 204 from the fresh one. An unkeyed bodyless write is not replayable after
// the upstream read it, so it is not a case here. Its replay path is the
// zero-byte retry in TestGatewayProxyDoesNotRetryAnUnwrittenWrite.
func TestGatewayProxyDoesNotReplayWritesHTTP1(t *testing.T) {
	const key = "tkt-632-key"
	cases := []struct {
		name      string
		method    string
		keyHeader string
		body      string
		// prepare, when set, makes the case a synthetic handler request sent
		// to apiProxy directly. The Go server never produces these shapes.
		prepare   func(*http.Request)
		wantRetry bool
	}{
		{name: "bodyless POST with Idempotency-Key", method: http.MethodPost, keyHeader: "Idempotency-Key"},
		{name: "bodyless POST with X-Idempotency-Key", method: http.MethodPost, keyHeader: "X-Idempotency-Key"},
		{name: "bodyless PUT with Idempotency-Key", method: http.MethodPut, keyHeader: "Idempotency-Key"},
		{name: "bodyless PATCH with Idempotency-Key", method: http.MethodPatch, keyHeader: "Idempotency-Key"},
		{name: "bodyless DELETE with Idempotency-Key", method: http.MethodDelete, keyHeader: "Idempotency-Key"},
		{name: "POST with a body and Idempotency-Key", method: http.MethodPost, keyHeader: "Idempotency-Key", body: "payload"},
		{
			// The GetBody clear has an input where it changes the result.
			name: "POST with a body, GetBody and Idempotency-Key", method: http.MethodPost, keyHeader: "Idempotency-Key", body: "payload",
			prepare: func(r *http.Request) {
				r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("payload")), nil }
			},
		},
		{
			// ReverseProxy sets the outbound body to nil only when
			// ContentLength is 0. With -1, http.NoBody reaches Rewrite, so
			// the http.NoBody arm has an input where it changes the result.
			name: "POST with http.NoBody, ContentLength -1 and Idempotency-Key", method: http.MethodPost, keyHeader: "Idempotency-Key",
			prepare: func(r *http.Request) {
				r.Body = http.NoBody
				r.ContentLength = -1
			},
		},
		{name: "GET keeps the transport retry", method: http.MethodGet, wantRetry: true},
		{name: "HEAD keeps the transport retry", method: http.MethodHead, wantRetry: true},
		{name: "OPTIONS keeps the transport retry", method: http.MethodOptions, wantRetry: true},
		{name: "TRACE keeps the transport retry", method: http.MethodTrace, wantRetry: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempts := traceProxyTransport(t)
			upstream := newScriptedUpstream(t)
			proxy := apiProxy(upstream.url(t), "/api/test/", true)
			gateway := httptest.NewServer(proxy)
			defer gateway.Close()
			// A fresh client connection per request, so the client side of the
			// test never retries on its own.
			client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			warmUp(t, client, gateway.URL)

			var status int
			var respBody string
			if tc.prepare != nil {
				req := httptest.NewRequest(tc.method, "http://gateway.test/api/test/write", strings.NewReader(tc.body))
				tc.prepare(req)
				req.Header.Set(tc.keyHeader, key)
				rec := httptest.NewRecorder()
				proxy.ServeHTTP(rec, req)
				status, respBody = rec.Code, rec.Body.String()
			} else {
				var reqBody io.Reader
				if tc.body != "" {
					reqBody = strings.NewReader(tc.body)
				}
				req, err := http.NewRequest(tc.method, gateway.URL+"/api/test/write", reqBody)
				if err != nil {
					t.Fatal(err)
				}
				if tc.keyHeader != "" {
					req.Header.Set(tc.keyHeader, key)
				}
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("client.Do: %v", err)
				}
				b, err := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if err != nil {
					t.Fatalf("read response: %v", err)
				}
				status, respBody = resp.StatusCode, string(b)
			}

			// The attempt count comes from the transport, so a second attempt
			// counts even if it fails before the upstream reads it.
			conns := attempts.assignments("/write")
			if tc.wantRetry {
				if len(conns) != 2 || !conns[0].reused || conns[1].reused {
					t.Fatalf("connection assignments = %+v, want the reused connection and then one fresh connection", conns)
				}
			} else if len(conns) != 1 || !conns[0].reused {
				t.Fatalf("connection assignments = %+v for one %s, want only the reused connection (no write replay)", conns, tc.method)
			}

			receipts := upstream.snapshot()
			if len(receipts) == 0 {
				t.Fatalf("the upstream received no request; status = %d", status)
			}
			if receipts[0].conn != 1 {
				t.Fatalf("the request arrived on upstream connection %d, want the reused connection 1", receipts[0].conn)
			}
			// The upstream closes connection 1 only after this read, so the
			// failure comes after the complete request was sent.
			if !receipts[0].bodyComplete {
				t.Fatalf("the upstream did not read the complete request on connection 1: %+v", receipts[0])
			}

			if tc.wantRetry {
				if len(receipts) != 2 || receipts[1].conn == 1 {
					t.Fatalf("receipts = %+v, want the reused attempt and one retry on a fresh connection", receipts)
				}
			} else if len(receipts) != 1 {
				t.Fatalf("the upstream received %d attempts for one %s, want 1 (no write replay): %+v", len(receipts), tc.method, receipts)
			}
			for i, r := range receipts {
				if r.method != tc.method {
					t.Errorf("receipt %d method = %q, want %q", i, r.method, tc.method)
				}
				if !r.bodyComplete || r.body != tc.body {
					t.Errorf("receipt %d body = %q (complete %v), want the complete body %q", i, r.body, r.bodyComplete, tc.body)
				}
				for _, h := range []string{"Idempotency-Key", "X-Idempotency-Key"} {
					want := ""
					if h == tc.keyHeader {
						want = key
					}
					if got := r.header.Get(h); got != want {
						t.Errorf("receipt %d %s = %q, want %q", i, h, got, want)
					}
				}
			}

			if tc.wantRetry {
				if status != http.StatusNoContent {
					t.Fatalf("status = %d, want 204 from the retry", status)
				}
				return
			}
			if status != http.StatusBadGateway || respBody != "" {
				t.Fatalf("status = %d body = %q, want 502 with an empty body", status, respBody)
			}
		})
	}
}

var errZeroByteWrite = errors.New("test connection refused the write")

// zeroByteConn is an upstream connection on the gateway side. After arm, every
// write fails with no byte written, as a write to a connection that the peer
// reset before the request can fail. It counts the refused writes.
type zeroByteConn struct {
	net.Conn
	armed   atomic.Bool
	refused atomic.Int32
}

func (c *zeroByteConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		c.refused.Add(1)
		return 0, errZeroByteWrite
	}
	return c.Conn.Write(p)
}

// TKT-632 (D8): Go's HTTP/1 transport sends a request again on a new
// connection when its write on a reused connection failed with zero bytes
// written (nothingWrittenError) and the request has no body or has GetBody.
// That retry needs no idempotency header. The gateway gives a bodyless write a
// non-replayable empty body, so the transport does not send it again: the
// write gets one transport attempt, no byte reaches the upstream, and the
// client gets an empty 502 (the cost recorded in ADR-073). The transport is a
// clone of the production settings with a dialer that wraps each connection,
// so the test can make the reused connection refuse the write. apiProxy and
// its Rewrite are the production code.
func TestGatewayProxyDoesNotRetryAnUnwrittenWrite(t *testing.T) {
	var dialMu sync.Mutex
	var dialed []*zeroByteConn
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.MaxIdleConnsPerHost = 100
	base.MaxIdleConns = 500
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		zc := &zeroByteConn{Conn: c}
		dialMu.Lock()
		dialed = append(dialed, zc)
		dialMu.Unlock()
		return zc, nil
	}
	t.Cleanup(base.CloseIdleConnections)
	useProxyTransport(t, obs.WrapTransport(base))
	attempts := traceProxyTransport(t)
	dialedConns := func() []*zeroByteConn {
		dialMu.Lock()
		defer dialMu.Unlock()
		return append([]*zeroByteConn(nil), dialed...)
	}

	upstream := newScriptedUpstream(t)
	gateway := httptest.NewServer(apiProxy(upstream.url(t), "/api/test/", true))
	defer gateway.Close()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	warmUp(t, client, gateway.URL)
	conns := dialedConns()
	if len(conns) != 1 {
		t.Fatalf("the warm-up dialed %d connections, want 1", len(conns))
	}
	conns[0].armed.Store(true)

	resp, err := client.Post(gateway.URL+"/api/test/write", "", nil)
	if err != nil {
		t.Fatalf("client.Post: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}

	if got := attempts.assignments("/write"); len(got) != 1 || !got[0].reused {
		t.Fatalf("connection assignments = %+v, want only the reused connection (no transport retry)", got)
	}
	receipts := upstream.snapshot()
	if got := conns[0].refused.Load(); got != 1 {
		t.Fatalf("the reused connection refused %d writes, want 1 (the write must meet the reused connection)", got)
	}
	if conns := dialedConns(); len(conns) != 1 || len(receipts) != 0 {
		t.Fatalf("the transport dialed %d connections and the upstream received %+v, want 1 connection and no request at the upstream", len(conns), receipts)
	}
	if resp.StatusCode != http.StatusBadGateway || len(body) != 0 {
		t.Fatalf("status = %d body = %q, want 502 with an empty body", resp.StatusCode, body)
	}
}
