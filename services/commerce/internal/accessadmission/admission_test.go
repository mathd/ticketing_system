package accessadmission

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TKT-498. The one strict reader of Access's admission summary. The exchange's pre-money
// check, the abandonment's two ordered reads and the replacement refund dispatch guard all
// call Read; each keeps its own eligibility rule. These cases pin the wire rule they share.

type recordedCall struct {
	method, url, key string
	internal         bool
	body             any
}

func fixedCaller(status int, body string, err error, calls *[]recordedCall) Caller {
	return func(_ context.Context, method, url, key string, in any, internal bool) (int, []byte, error) {
		*calls = append(*calls, recordedCall{method: method, url: url, key: key, internal: internal, body: in})
		return status, []byte(body), err
	}
}

// The read is one internal GET of the order's admission, scoped by the organizer in the query.
func TestReadAsksAccessForTheScopedOrderOnce(t *testing.T) {
	org, order := uuid.New(), uuid.New()
	var calls []recordedCall
	got, err := Read(context.Background(), fixedCaller(http.StatusOK, `{"admitted":true,"issued_count":2}`, nil, &calls),
		"http://access.test", order, org)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Admitted || got.IssuedCount != 2 {
		t.Fatalf("admission = %+v, want admitted with 2 issued", got)
	}
	if len(calls) != 1 {
		t.Fatalf("Read made %d calls, want 1", len(calls))
	}
	want := "http://access.test/internal/orders/" + order.String() + "/admission?organizer_id=" + org.String()
	c := calls[0]
	if c.method != http.MethodGet || c.url != want || c.key != "" || !c.internal || c.body != nil {
		t.Fatalf("call = %+v, want an internal GET of %s with no key or body", c, want)
	}
}

// Every answer that is not a well-formed 200 is ErrUnavailable: the reader never turns a
// failure to ask into a verdict. Each case changes one property of an otherwise valid answer.
func TestReadRefusesEveryAnswerThatIsNotAWellFormed200(t *testing.T) {
	const valid = `{"admitted":false,"issued_count":2}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		err    error
	}{
		{"transport error", 0, "", errors.New("connection refused")},
		{"404", http.StatusNotFound, valid, nil},
		{"500", http.StatusInternalServerError, valid, nil},
		{"201", http.StatusCreated, valid, nil},
		{"empty body", http.StatusOK, ``, nil},
		{"not JSON", http.StatusOK, `admitted`, nil},
		{"array", http.StatusOK, `[]`, nil},
		{"missing admitted", http.StatusOK, `{"issued_count":2}`, nil},
		{"missing issued_count", http.StatusOK, `{"admitted":false}`, nil},
		{"null admitted", http.StatusOK, `{"admitted":null,"issued_count":2}`, nil},
		{"null issued_count", http.StatusOK, `{"admitted":false,"issued_count":null}`, nil},
		{"admitted as string", http.StatusOK, `{"admitted":"false","issued_count":2}`, nil},
		{"issued_count as string", http.StatusOK, `{"admitted":false,"issued_count":"2"}`, nil},
		{"fractional issued_count", http.StatusOK, `{"admitted":false,"issued_count":1.5}`, nil},
		{"negative issued_count", http.StatusOK, `{"admitted":false,"issued_count":-1}`, nil},
		{"issued_count above the order bound", http.StatusOK, `{"admitted":false,"issued_count":51}`, nil},
		{"unknown field", http.StatusOK, `{"admitted":false,"issued_count":2,"voided":true}`, nil},
		{"trailing value", http.StatusOK, valid + `{}`, nil},
		{"trailing garbage", http.StatusOK, valid + `x`, nil},
		// R2-3. Access reports an admission only for an issued ticket, so this is a contradiction,
		// not "zero tickets".
		{"admitted with no issued ticket", http.StatusOK, `{"admitted":true,"issued_count":0}`, nil},
		// R2-3. A decoder that kept the last of duplicate names would accept each case: its last value is valid.
		{"duplicate admitted", http.StatusOK, `{"admitted":true,"admitted":false,"issued_count":2}`, nil},
		{"duplicate issued_count", http.StatusOK, `{"admitted":false,"issued_count":0,"issued_count":2}`, nil},
		{"duplicate name spelled with an escape", http.StatusOK, `{"admitted":false,"issued_count":0,"issued_\u0063ount":2}`, nil},
		// R3-1. Member names match exactly. A case-insensitive decoder reads each of these as a
		// second value for one field, and the last value is valid.
		{"case variant of issued_count", http.StatusOK, `{"admitted":false,"issued_count":0,"Issued_Count":2}`, nil},
		{"case variant of admitted", http.StatusOK, `{"admitted":true,"ADMITTED":false,"issued_count":2}`, nil},
		{"case variant alone", http.StatusOK, `{"Admitted":false,"issued_count":2}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []recordedCall
			got, err := Read(context.Background(), fixedCaller(tc.status, tc.body, tc.err, &calls),
				"http://access.test", uuid.New(), uuid.New())
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("Read = %+v, %v; want ErrUnavailable", got, err)
			}
			if got != (Admission{}) {
				t.Fatalf("a refused answer returned %+v, want the zero admission", got)
			}
		})
	}
}

// The bounds are inclusive: 0 and 50 are well-formed answers. Each caller decides what they
// mean; the reader does not.
func TestReadAcceptsTheBoundaryCounts(t *testing.T) {
	for _, body := range []string{`{"admitted":false,"issued_count":0}`, `{"issued_count":50,"admitted":true}`} {
		var calls []recordedCall
		if _, err := Read(context.Background(), fixedCaller(http.StatusOK, body, nil, &calls),
			"http://access.test", uuid.New(), uuid.New()); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
}

// Without a configured Access the reader asks nobody and answers ErrUnavailable.
func TestReadWithoutAnAccessURLAsksNobody(t *testing.T) {
	var calls []recordedCall
	_, err := Read(context.Background(), fixedCaller(http.StatusOK, `{"admitted":false,"issued_count":1}`, nil, &calls),
		"", uuid.New(), uuid.New())
	if !errors.Is(err, ErrUnavailable) || len(calls) != 0 {
		t.Fatalf("err=%v calls=%d, want ErrUnavailable and no call", err, len(calls))
	}
	if !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v, want it to say Access is not configured", err)
	}
}

// TKT-600. NewCaller sends through exactcall. These tests drive the real caller against
// recording servers, so each guard and each wire rule of NewCaller has its own observation.

// recordingServer counts the requests it receives and records each X-Internal-Token.
type recordingServer struct {
	*httptest.Server
	mu     sync.Mutex
	tokens []string
}

func (s *recordingServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.tokens...)
}

func countingServer(t *testing.T, handler http.HandlerFunc) *recordingServer {
	t.Helper()
	s := &recordingServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.tokens = append(s.tokens, r.Header.Get("X-Internal-Token"))
		s.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func testClient() *http.Client { return &http.Client{Timeout: 5 * time.Second} }

// A 3xx is refused before its body is read: the redirect target receives no request and no
// credential, the origin receives exactly one request with the internal token, and Read
// reports the refusal as ErrUnavailable with the peer and the status in its text.
func TestNewCallerNeverFollowsARedirect(t *testing.T) {
	for _, code := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			target := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"admitted":false,"issued_count":2}`))
			})
			origin := countingServer(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.RequestURI(), code)
			})
			got, err := Read(context.Background(), NewCaller(testClient(), "internal-token"), origin.URL, uuid.New(), uuid.New())
			originSeen, targetSeen := origin.requests(), target.requests()

			if !errors.Is(err, ErrUnavailable) || got != (Admission{}) {
				t.Errorf("Read = %+v, %v; want the zero admission and ErrUnavailable", got, err)
			}
			if want := fmt.Sprintf("access redirect refused (HTTP %d)", code); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to contain %q", err, want)
			}
			if len(targetSeen) != 0 {
				t.Errorf("the redirect target received %d request(s), want 0", len(targetSeen))
			}
			if len(originSeen) != 1 || originSeen[0] != "internal-token" {
				t.Errorf("the origin received tokens %q, want exactly one request with %q", originSeen, "internal-token")
			}
		})
	}
}

// Without a client every read is unavailable, and nothing panics.
func TestNewCallerWithoutAClientIsUnavailable(t *testing.T) {
	_, err := Read(context.Background(), NewCaller(nil, "internal-token"), "http://access.invalid", uuid.New(), uuid.New())
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "no HTTP client is configured") {
		t.Fatalf("err = %v, want ErrUnavailable: no HTTP client is configured", err)
	}
}

// An admission read sends no body. Read never passes one, so the Caller is called directly: a
// body is refused before any request, and is never dropped silently.
func TestNewCallerRefusesARequestBody(t *testing.T) {
	srv := countingServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	status, body, err := NewCaller(testClient(), "internal-token")(context.Background(), http.MethodGet, srv.URL, "",
		map[string]string{"x": "y"}, true)
	if err == nil || !strings.Contains(err.Error(), "sends no body") {
		t.Errorf("err = %v, want it to say an admission read sends no body", err)
	}
	if status != 0 || body != nil {
		t.Errorf("status, body = %d, %q; want 0 and nil", status, body)
	}
	if n := len(srv.requests()); n != 0 {
		t.Errorf("the server received %d request(s), want 0", n)
	}
}

// The answer is read up to 64 KiB. A well-formed answer padded with JSON whitespace to exactly
// the ceiling is an answer; one more byte is refused before it is decoded. The fixture sizes
// come from the test's own constant, not from the production one.
func TestNewCallerBodyCapBoundary(t *testing.T) {
	const capBytes = 64 << 10
	const answer = `{"admitted":false,"issued_count":2}`
	for _, tc := range []struct {
		size int
		ok   bool
	}{{capBytes, true}, {capBytes + 1, false}} {
		t.Run(fmt.Sprint(tc.size), func(t *testing.T) {
			padded := answer + strings.Repeat(" ", tc.size-len(answer))
			srv := countingServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(padded))
			})
			got, err := Read(context.Background(), NewCaller(testClient(), "internal-token"), srv.URL, uuid.New(), uuid.New())
			if tc.ok {
				if err != nil || got != (Admission{Admitted: false, IssuedCount: 2}) {
					t.Errorf("Read = %+v, %v; want not admitted with 2 issued", got, err)
				}
				return
			}
			if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "upstream response body too large") {
				t.Errorf("Read = %+v, %v; want ErrUnavailable: upstream response body too large", got, err)
			}
		})
	}
}
