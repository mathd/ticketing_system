package store

import (
	"testing"

	"github.com/google/uuid"
)

// An order is a replacement only when its key and its reservation both come from one exchange (TKT-734). The key alone is
// not enough: before TKT-586 a checkout could use a key with the same prefix.
func TestReplacementIdentity(t *testing.T) {
	exchange, other := uuid.New(), uuid.New()
	own := ReplacementReservationID(exchange)
	for _, tc := range []struct {
		name, key   string
		reservation uuid.UUID
		want        bool
	}{
		{"its own pair", ReplacementOrderKey(exchange), own, true},
		{"an old checkout with the key of an exchange", ReplacementOrderKey(exchange), uuid.New(), false},
		{"the reservation of another exchange", ReplacementOrderKey(exchange), ReplacementReservationID(other), false},
		{"an ordinary key", "checkout-" + exchange.String(), own, false},
		{"a key that is not an exchange id", ReplacementOrderKeyPrefix + "1", own, false},
		{"a key without an id", ReplacementOrderKeyPrefix, ReplacementReservationID(uuid.Nil), false},
	} {
		if got := isReplacementOrder(tc.key, tc.reservation); got != tc.want {
			t.Errorf("%s: replacement = %t, want %t", tc.name, got, tc.want)
		}
	}
}
