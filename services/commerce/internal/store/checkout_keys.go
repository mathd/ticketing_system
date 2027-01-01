package store

import (
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// These prefixes start the keys that Commerce mints for itself. Payments stores one operation for
// each (organizer, key), so a client that could send such a key would share an operation with the
// exchange or the partner order that owns it. A new minted key needs its prefix here and in
// ReservedCheckoutKey.
const (
	ExchangeChargeKeyPrefix   = "exchange-charge:"
	ReplacementOrderKeyPrefix = "exchange:"
	PartnerOrderKeyPrefix     = "partner:"
)

// ExchangeChargeKey is the Payments key of one attempt at an exchange's upgrade charge. Attempt 0 has the key without a
// number, because exchanges from before migration 0034 use it. Read the attempt from the exchange's row: a key of another
// attempt names a refused charge, or no charge.
func ExchangeChargeKey(exchangeID uuid.UUID, attempt int32) string {
	key := ExchangeChargeKeyPrefix + exchangeID.String()
	if attempt > 0 {
		key += ":" + strconv.Itoa(int(attempt))
	}
	return key
}

// ExchangeRefundKey is the Payments refund key of an exchange's downgrade. Settlement sends it, and the unwind looks it up,
// so the two must build the same bytes. It names a refund leg and not an operation, so ReservedCheckoutKey does not need it.
func ExchangeRefundKey(exchangeID uuid.UUID) string { return "exchange-refund:" + exchangeID.String() }

// ExchangeTargetKeyPrefix starts the Inventory key of the hold on an exchange's target. It is not a Payments key, so
// ReservedCheckoutKey does not need it. Inventory has its own copy of this prefix.
const ExchangeTargetKeyPrefix = "exchange-target:"

// ExchangeTargetKey is the Inventory key of the hold on an exchange's target.
func ExchangeTargetKey(exchangeID uuid.UUID) string {
	return ExchangeTargetKeyPrefix + exchangeID.String()
}

// ReservedReservationKey reports that key, already trimmed, has the prefix of an exchange target. A reservation sends its
// key to Inventory without a change, so with such a key it would share the claim of the exchange (ADR-024 §Decision 10).
func ReservedReservationKey(key string) bool { return strings.HasPrefix(key, ExchangeTargetKeyPrefix) }

// ReplacementOrderKey is the idempotency key of an exchange's replacement order.
func ReplacementOrderKey(exchangeID uuid.UUID) string {
	return ReplacementOrderKeyPrefix + exchangeID.String()
}

// PartnerOrderKey is the idempotency key of a partner order. It holds the organizer and the
// reseller, so two partners that send the same raw key do not collide.
func PartnerOrderKey(organizerID, resellerID uuid.UUID, rawKey string) string {
	return fmt.Sprintf("%s%s:%s:%x", PartnerOrderKeyPrefix, organizerID, resellerID, sha256.Sum256([]byte(rawKey)))
}

// ReservedCheckoutKey reports that key, already trimmed, has a prefix that only Commerce may mint.
func ReservedCheckoutKey(key string) bool {
	return strings.HasPrefix(key, ExchangeChargeKeyPrefix) ||
		strings.HasPrefix(key, ReplacementOrderKeyPrefix) ||
		strings.HasPrefix(key, PartnerOrderKeyPrefix)
}
