package peercred

import (
	"reflect"
	"testing"

	"ticketing/services/commerce/internal/exactcall"
)

func TestAuthorize(t *testing.T) {
	split, unsplit := NewTokens("internal-token", "payments-token"), NewTokens("internal-token", "")
	for _, tc := range []struct {
		name   string
		tokens Tokens
		kind   Kind
		want   exactcall.Request
		ok     bool
	}{
		{"none", split, None, exactcall.Request{NoCredential: true}, true},
		{"internal", split, Internal, exactcall.Request{Credential: "internal-token"}, true},
		{"payments", split, Payments, exactcall.Request{Credential: "payments-token"}, true},
		// An empty credential would read as a Payments outage, not as a missing setting.
		{"payments without a separate credential", unsplit, Payments, exactcall.Request{Credential: "internal-token"}, true},
		{"zero kind", split, unset, exactcall.Request{}, false},
		{"unknown kind", split, Payments + 1, exactcall.Request{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got exactcall.Request
			if err := tc.tokens.Authorize(&got, tc.kind); (err == nil) != tc.ok {
				t.Errorf("Authorize = %v, want accepted=%t", err, tc.ok)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("request = %+v, want %+v", got, tc.want)
			}
		})
	}
}
