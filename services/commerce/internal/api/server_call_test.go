package api

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"ticketing/services/commerce/internal/exactcall"
	"ticketing/services/commerce/internal/peercred"
)

// TKT-589. These rules hold for every caller of `Server.call`. The Access admission call has its own
// transport, tested in access_admission_wiring_test.go. The class that a caller gives to the error
// is tested at some callers and was checked by inspection at the others.

func TestCallNeverFollowsARedirect(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			target := newRecordingServer(t, `{"status":"captured"}`)
			origin := redirectingAccess(t, status, target.URL)
			code, body, err := wiredServer("", origin.URL).
				call(t.Context(), http.MethodPost, origin.URL+"/internal/charges", "k", map[string]any{}, peercred.Payments)
			var refused *exactcall.RedirectError
			if !errors.As(err, &refused) || refused.Error() != "payments redirect refused (HTTP "+strconv.Itoa(status)+")" {
				t.Errorf("err = %v, want the payments redirect refused with %d", err, status)
			}
			if code != status || body != nil {
				t.Errorf("call = %d %q, want %d and no body", code, body, status)
			}
			if got := target.received(); len(got) != 0 {
				t.Errorf("the redirect target received %d request(s) with tokens %q, want 0", len(got), got)
			}
		})
	}
}

func TestCallRefusesACutBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cutAnswer(w, http.StatusOK, `{"status":"captured"}`)
	}))
	defer srv.Close()
	_, body, err := wiredServer("", srv.URL).call(t.Context(), http.MethodGet, srv.URL, "", nil, peercred.Payments)
	if body != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("call = %q %v, want no body and the read error", body, err)
	}
}

// A call site that names no kind is a defect. The request must not leave the process, with or
// without a credential.
func TestCallSendsNothingWithoutACredentialKind(t *testing.T) {
	for name, kind := range map[string]peercred.Kind{"zero": 0, "unknown": peercred.Payments + 1} {
		t.Run(name, func(t *testing.T) {
			srv := newRecordingServer(t, `{}`)
			if _, _, err := wiredServer("", srv.URL).call(t.Context(), http.MethodGet, srv.URL, "", nil, kind); err == nil {
				t.Error("call accepted the kind, want an error")
			}
			if got := srv.received(); len(got) != 0 {
				t.Errorf("the peer received %d request(s) with tokens %q, want 0", len(got), got)
			}
		})
	}
}
