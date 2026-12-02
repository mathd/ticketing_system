package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// upstreamReceipt is one complete request that the scripted upstream read.
type upstreamReceipt struct {
	conn   int
	method string
	header http.Header
	body   string
}

// scriptedUpstream is a raw HTTP/1.1 upstream that controls each connection.
// On connection 1 it answers the first request with 204, so the gateway pool
// keeps that connection. It reads the complete second request on connection 1,
// records it, and closes the connection before any response byte. On every
// later connection it records each request and answers 204. A second receipt
// is therefore a second upstream attempt for the same gateway request.
type scriptedUpstream struct {
	ln net.Listener
	wg sync.WaitGroup

	mu       sync.Mutex
	conns    []net.Conn
	receipts []upstreamReceipt
}

func newScriptedUpstream(t *testing.T) *scriptedUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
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
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return
		}
		if id == 1 && n == 1 {
			// The warm-up: a 204 has no body, so the transport returns the
			// connection to its idle pool before the gateway sees the response.
			if _, err := io.WriteString(c, "HTTP/1.1 204 No Content\r\n\r\n"); err != nil {
				return
			}
			continue
		}
		u.mu.Lock()
		u.receipts = append(u.receipts, upstreamReceipt{conn: id, method: req.Method, header: req.Header.Clone(), body: string(body)})
		u.mu.Unlock()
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

func (u *scriptedUpstream) takeReceipts() []upstreamReceipt {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]upstreamReceipt(nil), u.receipts...)
}

// TKT-632 (COS 1): the gateway makes one upstream attempt for every proxied
// write, with or without a body and with or without an idempotency header. Go's
// transport replays a bodyless request that carries Idempotency-Key or
// X-Idempotency-Key, and a request with GetBody, when a reused connection fails
// before the first response byte. Each case below uses apiProxy and the
// production proxyTransport, warms the pool, and then sends the request on the
// reused connection, which the upstream closes after it reads the request. A
// write must reach the upstream once and get an empty 502. A read keeps the
// standard transport retry and gets the 204 from a fresh connection.
func TestGatewayProxyDoesNotReplayWritesHTTP1(t *testing.T) {
	const key = "tkt-632-key"
	cases := []struct {
		name      string
		method    string
		keyHeader string
		body      string
		getBody   bool // the handler request carries a synthetic GetBody
		wantRetry bool
	}{
		{name: "bodyless POST with Idempotency-Key", method: http.MethodPost, keyHeader: "Idempotency-Key"},
		{name: "bodyless POST with X-Idempotency-Key", method: http.MethodPost, keyHeader: "X-Idempotency-Key"},
		{name: "bodyless PUT with Idempotency-Key", method: http.MethodPut, keyHeader: "Idempotency-Key"},
		{name: "bodyless PATCH with Idempotency-Key", method: http.MethodPatch, keyHeader: "Idempotency-Key"},
		{name: "bodyless DELETE with Idempotency-Key", method: http.MethodDelete, keyHeader: "Idempotency-Key"},
		{name: "bodyless POST without a key", method: http.MethodPost},
		{name: "POST with a body and Idempotency-Key", method: http.MethodPost, keyHeader: "Idempotency-Key", body: "payload"},
		{name: "POST with a body, GetBody and Idempotency-Key", method: http.MethodPost, keyHeader: "Idempotency-Key", body: "payload", getBody: true},
		{name: "GET keeps the transport retry", method: http.MethodGet, wantRetry: true},
		{name: "HEAD keeps the transport retry", method: http.MethodHead, wantRetry: true},
		{name: "OPTIONS keeps the transport retry", method: http.MethodOptions, wantRetry: true},
		{name: "TRACE keeps the transport retry", method: http.MethodTrace, wantRetry: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newScriptedUpstream(t)
			proxy := apiProxy(upstream.url(t), "/api/test/", true)
			gateway := httptest.NewServer(proxy)
			defer gateway.Close()
			// A fresh client connection per request, so the client side of the
			// test never retries on its own.
			client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

			warm, err := client.Get(gateway.URL + "/api/test/warm")
			if err != nil {
				t.Fatalf("warm-up: %v", err)
			}
			_, _ = io.Copy(io.Discard, warm.Body)
			_ = warm.Body.Close()
			if warm.StatusCode != http.StatusNoContent {
				t.Fatalf("warm-up status = %d, want 204", warm.StatusCode)
			}

			var status int
			var respBody string
			if tc.getBody {
				// The Go server leaves GetBody unset on inbound requests. This
				// handler request sets it, so the GetBody clear has an input
				// where it changes the result.
				req := httptest.NewRequest(tc.method, "http://gateway.test/api/test/write", strings.NewReader(tc.body))
				req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(tc.body)), nil }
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

			receipts := upstream.takeReceipts()
			if len(receipts) == 0 {
				t.Fatalf("the upstream received no request; status = %d", status)
			}
			if receipts[0].conn != 1 {
				t.Fatalf("the request arrived on upstream connection %d, want the reused connection 1", receipts[0].conn)
			}
			for i, r := range receipts {
				if r.method != tc.method {
					t.Errorf("receipt %d method = %q, want %q", i, r.method, tc.method)
				}
				if r.body != tc.body {
					t.Errorf("receipt %d body = %q, want %q", i, r.body, tc.body)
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
				if len(receipts) != 2 || receipts[1].conn == 1 {
					t.Fatalf("receipts = %+v, want the reused attempt and one retry on a fresh connection", receipts)
				}
				if status != http.StatusNoContent {
					t.Fatalf("status = %d, want 204 from the retry", status)
				}
				return
			}
			if len(receipts) != 1 {
				t.Fatalf("the upstream received %d requests for one %s, want 1 (no write replay): %+v", len(receipts), tc.method, receipts)
			}
			if status != http.StatusBadGateway || respBody != "" {
				t.Fatalf("status = %d body = %q, want 502 with an empty body", status, respBody)
			}
		})
	}
}
