package store

import (
	"testing"

	"github.com/google/uuid"
)

// The spelling of a minted key is stored in orders and in Payments, so a change makes a retry miss
// its own operation. Each literal here is written out for that reason. Checkout must refuse every
// one of them (TKT-586).
func TestReservedCheckoutKeysCoverEveryMintedKey(t *testing.T) {
	exchange := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	organizer := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	reseller := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	for _, tc := range []struct{ name, got, want string }{
		{"exchange charge key", ExchangeChargeKey(exchange, 0), "exchange-charge:22222222-2222-2222-2222-222222222222"},
		{"exchange charge key of the second attempt", ExchangeChargeKey(exchange, 1), "exchange-charge:22222222-2222-2222-2222-222222222222:1"},
		{"replacement order key", ReplacementOrderKey(exchange), "exchange:22222222-2222-2222-2222-222222222222"},
		{"partner order key", PartnerOrderKey(organizer, reseller, "abc"),
			"partner:33333333-3333-3333-3333-333333333333:44444444-4444-4444-4444-444444444444:" +
				"ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
		if !ReservedCheckoutKey(tc.got) {
			t.Errorf("checkout accepts the %s %q", tc.name, tc.got)
		}
	}
	if ReservedCheckoutKey("my-exchange:1") {
		t.Error("checkout refuses a key that only contains a reserved prefix")
	}
}

// Inventory has the key of a target in its claims and its own copy of the prefix, so the bytes must not change (TKT-699).
func TestExchangeTargetKeySpelling(t *testing.T) {
	const want = "exchange-target:22222222-2222-2222-2222-222222222222"
	got := ExchangeTargetKey(uuid.MustParse("22222222-2222-2222-2222-222222222222"))
	if got != want {
		t.Errorf("exchange target key = %q, want %q", got, want)
	}
	for key, reserved := range map[string]bool{got: true, "exchange-target:": true, "Exchange-Target:x": false, "my-exchange-target:x": false} {
		if ReservedReservationKey(key) != reserved {
			t.Errorf("reserved(%q) = %t, want %t", key, !reserved, reserved)
		}
	}
}

// Stored reservations have this id, and ReservationOwnsHold uses it to know the exchange's own replacement.
func TestReplacementReservationIDKeepsItsBytes(t *testing.T) {
	const want = "cd06b15f-7ca4-5b4f-99d3-b3ede0e3f6b5"
	if got := ReplacementReservationID(uuid.MustParse("00000000-0000-0000-0000-000000000001")); got.String() != want {
		t.Errorf("replacement reservation id = %s, want %s", got, want)
	}
}
