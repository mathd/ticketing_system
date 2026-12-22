package exactcall

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// received is what the peer saw: every request, with its headers.
type received struct{ headers []http.Header }

func peer(t *testing.T, answer http.HandlerFunc) (*httptest.Server, *received) {
	t.Helper()
	seen := &received{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.headers = append(seen.headers, r.Header.Clone())
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, seen
}

func ok(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }

func request(url string) Request {
	return Request{Peer: "payments", Method: http.MethodPost, URL: url, Credential: "secret", JSONBody: []byte(`{}`), MaxBody: 1 << 10}
}

func TestSendNeverFollowsARedirect(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			target, targetSeen := peer(t, ok)
			origin, _ := peer(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL, status)
			})
			code, body, err := Send(t.Context(), &http.Client{}, request(origin.URL))
			var refused *RedirectError
			if !errors.As(err, &refused) || *refused != (RedirectError{Peer: "payments", Status: status}) {
				t.Errorf("err = %v, want the payments redirect refused with %d", err, status)
			}
			if code != status || body != nil {
				t.Errorf("Send = %d %q, want %d and no body", code, body, status)
			}
			if n := len(targetSeen.headers); n != 0 {
				t.Errorf("the redirect target received %d request(s), want 0", n)
			}
		})
	}
}

type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("the 3xx body was read")
	return 0, io.EOF
}
func (unreadBody) Close() error { return nil }

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSendDoesNotReadA3xxBody(t *testing.T) {
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusFound, Header: http.Header{}, Body: unreadBody{t}, Request: r}, nil
	})}
	_, _, err := Send(t.Context(), client, request("http://payments.test"))
	var refused *RedirectError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a refused redirect", err)
	}
}

// The part that arrives is a complete JSON value, so only the transport can see the cut.
func TestSendRefusesACutBody(t *testing.T) {
	srv, _ := peer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte(`{}`))
	})
	code, body, err := Send(t.Context(), &http.Client{}, request(srv.URL))
	if code != http.StatusOK || body != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("Send = %d %q %v, want 200, no body and the read error", code, body, err)
	}
}

func TestSendHeaders(t *testing.T) {
	const token, key, contentType = "X-Internal-Token", "Idempotency-Key", "Content-Type"
	for _, tc := range []struct {
		name   string
		change func(*Request)
		header string
		// want is the received values. Nil means that the header is absent, which is not the
		// same as an empty value.
		want []string
	}{
		{"credential", func(*Request) {}, token, []string{"secret"}},
		{"empty credential", func(r *Request) { r.Credential = "" }, token, []string{""}},
		{"no credential", func(r *Request) { r.Credential, r.NoCredential = "", true }, token, nil},
		{"idempotency key", func(r *Request) { r.IdempotencyKey = "k1" }, key, []string{"k1"}},
		{"no idempotency key", func(*Request) {}, key, nil},
		{"JSON body", func(*Request) {}, contentType, []string{"application/json"}},
		{"no body", func(r *Request) { r.JSONBody = nil }, contentType, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, seen := peer(t, ok)
			r := request(srv.URL)
			tc.change(&r)
			if code, _, err := Send(t.Context(), &http.Client{}, r); err != nil || code != http.StatusOK {
				t.Fatalf("Send = %d %v", code, err)
			}
			if len(seen.headers) != 1 {
				t.Fatalf("the peer received %d requests, want 1", len(seen.headers))
			}
			got, present := seen.headers[0][tc.header]
			if present != (tc.want != nil) || !slices.Equal(got, tc.want) {
				t.Errorf("%s = %q (present %t), want %q", tc.header, got, present, tc.want)
			}
		})
	}
}

func TestSendRefusesACredentialBesideNoCredential(t *testing.T) {
	srv, seen := peer(t, ok)
	r := request(srv.URL)
	r.NoCredential = true
	_, _, err := Send(t.Context(), &http.Client{}, r)
	if err == nil || strings.Contains(err.Error(), r.Credential) {
		t.Errorf("err = %v, want a refusal that does not quote the credential", err)
	}
	if n := len(seen.headers); n != 0 {
		t.Errorf("the peer received %d request(s), want 0", n)
	}
}
