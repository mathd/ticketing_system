package consumer

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
)

// TKT-589, ADR-063 §2. Commerce returns the old capacity when it receives this callback, so only
// Commerce's own complete 200 acknowledges it. Any error leaves the message unacknowledged
// (TestCallbackFailureLeavesTheMessageUnacknowledged). The redirect target answers 200, so a
// followed redirect would acknowledge a switch that Commerce never received.
func TestSwitchCallbackNeedsADirectCompleteAnswer(t *testing.T) {
	const limit = 64 << 10
	redirect := func(status int) func(http.ResponseWriter, *http.Request, string) {
		return func(w http.ResponseWriter, r *http.Request, target string) {
			http.Redirect(w, r, target+r.URL.RequestURI(), status)
		}
	}
	answer := func(size int) func(http.ResponseWriter, *http.Request, string) {
		return func(w http.ResponseWriter, _ *http.Request, _ string) {
			_, _ = w.Write([]byte(strings.Repeat(" ", size)))
		}
	}
	for _, tc := range []struct {
		name   string
		answer func(w http.ResponseWriter, r *http.Request, target string)
		ok     bool
	}{
		{"redirect 302", redirect(http.StatusFound), false},
		{"redirect 307", redirect(http.StatusTemporaryRedirect), false},
		{"cut 200 body", func(w http.ResponseWriter, _ *http.Request, _ string) {
			const written = `{"status":"completed"}`
			w.Header().Set("Content-Length", strconv.Itoa(len(written)+10))
			_, _ = w.Write([]byte(written))
		}, false},
		{"one byte over the limit", answer(limit + 1), false},
		{"at the limit", answer(limit), true},
		{"direct 200", func(w http.ResponseWriter, _ *http.Request, _ string) {
			_, _ = w.Write([]byte(`{"status":"completed"}`))
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var targetRequests atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { targetRequests.Add(1) }))
			defer target.Close()
			var event exchanged
			event.Data.ExchangeID, event.Data.OrganizerID = uuid.New(), uuid.New()
			var callback, token string
			commerce := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callback, token = r.Method+" "+r.URL.Path, r.Header.Get("X-Internal-Token")
				tc.answer(w, r, target.URL)
			}))
			defer commerce.Close()

			c := &Consumer{client: &http.Client{}, commerceURL: commerce.URL, token: "internal"}
			err := c.notifySwitched(t.Context(), event)
			if (err == nil) != tc.ok {
				t.Errorf("notifySwitched = %v, want acknowledged=%t", err, tc.ok)
			}
			if n := targetRequests.Load(); n != 0 {
				t.Errorf("the redirect target received %d request(s), want 0", n)
			}
			if want := "POST /internal/exchanges/" + event.Data.ExchangeID.String() + "/tickets-switched"; callback != want || token != "internal" {
				t.Errorf("callback = %s with token %q, want %s with the internal token", callback, token, want)
			}
		})
	}
}
