package exchanges

import (
	"database/sql"
	"errors"
	"math"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/refunds"
	commercestore "ticketing/services/commerce/internal/store"
)

// Which number each exchange money fact carries (ai-review pass 2).
//
// The previous evidence for this was a smoke assertion that the gross COLUMN is
// populated — which proves the column exists, not that the fact uses it. That is
// a real gap between what a test showed and what a comment claimed, and it is the
// kind that survives because the two look the same in a diff.
//
// FIXTURE NOTE: face and gross MUST differ here, and the target must differ from
// both. A fixture where any two coincide cannot tell the legs apart.
func TestExchangeFactLegsReverseTheGrossAndSellTheTarget(t *testing.T) {
	ex := commercestore.Exchange{
		ID:               uuid.New(),
		SourceTotal:      9100, // face
		SourceGrossTotal: 9400, // what was captured
	}
	gross, err := replacementGross(ex, 8000)
	if err != nil {
		t.Fatal(err)
	}
	legs := factLegs(ex, gross)
	if len(legs) != 2 {
		t.Fatalf("want two legs, got %d", len(legs))
	}
	byType := map[string]int64{}
	for _, l := range legs {
		byType[l.kind] = l.amount
	}
	if got := byType["order.exchange.reversed"]; got != 9400 {
		t.Errorf("reversed leg = %d, want the CAPTURED 9400. The face value 9100 leaves the "+
			"payments journal disagreeing with the original charge by exactly the fee", got)
	}
	// The retained fee travels with the order, so the sold leg is the target plus
	// the fee the buyer keeps paying: 8000 + (9400-9100).
	if got := byType["order.exchange.sold"]; got != 8300 {
		t.Errorf("sold leg = %d, want 8300 — the target 8000 plus the 300 fee the buyer "+
			"retains. Selling the bare target records a refund the provider never made", got)
	}

	// The invariant that ties the two legs to reality (ai-review pass 2): the
	// journal's net movement must equal what the provider actually moved. The
	// delta is computed from FACE values, so this is the check that stops the two
	// numbers drifting apart again.
	delta := commercestore.ExchangeDelta(ex.SourceTotal, 8000)
	if net := byType["order.exchange.sold"] - byType["order.exchange.reversed"]; net != delta {
		t.Errorf("journal net = %d but the provider delta is %d — the audit trail asserts money "+
			"movement that did not happen", net, delta)
	}
}

// The same invariant on the case that matters most, because it is the one where
// nothing moves and an inconsistency is therefore invisible in the PSP: an EVEN
// exchange of a fee-carrying order.
func TestExchangeFactLegsBalanceAgainstTheProviderDelta(t *testing.T) {
	for name, tc := range map[string]struct{ face, gross, target int64 }{
		"even exchange, fee carried": {face: 9100, gross: 9400, target: 9100},
		"upgrade, fee carried":       {face: 9100, gross: 9400, target: 12000},
		"downgrade, fee carried":     {face: 9100, gross: 9400, target: 5000},
		"no fee at all":              {face: 9100, gross: 9100, target: 9100},
		"a fee-free order upgrading": {face: 9100, gross: 9100, target: 12000},
	} {
		t.Run(name, func(t *testing.T) {
			ex := commercestore.Exchange{ID: uuid.New(), SourceTotal: tc.face, SourceGrossTotal: tc.gross}
			gross, err := replacementGross(ex, tc.target)
			if err != nil {
				t.Fatalf("a representable exchange must not be refused: %v", err)
			}
			legs := factLegs(ex, gross)
			var reversed, sold int64
			for _, l := range legs {
				switch l.kind {
				case "order.exchange.reversed":
					reversed = l.amount
				case "order.exchange.sold":
					sold = l.amount
				}
			}
			// Pin WHICH number each leg carries, not only that they balance:
			// reversing the face and selling the target also balances, and the
			// balance check alone would accept it (ai-review pass 3).
			if reversed != tc.gross {
				t.Errorf("reversed = %d, want the captured gross %d", reversed, tc.gross)
			}
			// Compare through big.Int so a WRAPPED result cannot satisfy the
			// check: two wrapped int64s can differ by exactly the right amount,
			// which is how the first version of this test accepted an overflow.
			delta := commercestore.ExchangeDelta(tc.face, tc.target)
			gotNet := new(big.Int).Sub(big.NewInt(sold), big.NewInt(reversed))
			wantSold := new(big.Int).Add(big.NewInt(tc.target),
				new(big.Int).Sub(big.NewInt(tc.gross), big.NewInt(tc.face)))
			if gotNet.Cmp(big.NewInt(delta)) != 0 {
				t.Errorf("reversed=%d sold=%d net=%s, but the provider moves %d",
					reversed, sold, gotNet, delta)
			}
			if wantSold.Cmp(big.NewInt(sold)) != 0 {
				t.Errorf("sold = %d, want %s (target + carried fee), computed without wrapping",
					sold, wantSold)
			}
		})
	}
}

// replacementGross is the number the journal's sold leg AND the replacement
// reservation must both use, so it gets its own assertions (ai-review pass 3).
//
// The overflow row is the one that matters: the first version added the two
// unchecked and wrapped negative, and the balance test accepted it because the
// difference wrapped back to the right answer.
func TestReplacementGrossCarriesTheFeeAndRefusesOverflow(t *testing.T) {
	for name, tc := range map[string]struct {
		face, gross, target int64
		want                int64
		wantErr             bool
	}{
		"a carried fee":             {face: 9100, gross: 9400, target: 8000, want: 8300},
		"no fee at all":             {face: 9100, gross: 9100, target: 8000, want: 8000},
		"an even exchange":          {face: 9100, gross: 9400, target: 9100, want: 9400},
		"a target of zero":          {face: 9100, gross: 9400, target: 0, want: 300},
		"the sum overflows int64":   {face: 0, gross: math.MaxInt64, target: 1, wantErr: true},
		"gross below face is bogus": {face: 9400, gross: 9100, target: 1, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			ex := commercestore.Exchange{SourceTotal: tc.face, SourceGrossTotal: tc.gross}
			got, err := replacementGross(ex, tc.target)
			if tc.wantErr {
				if !errors.Is(err, ErrTotalOutOfRange) {
					t.Fatalf("want ErrTotalOutOfRange, got %v (value %d). A wrapped sum here is "+
						"journalled AFTER the provider has already moved money", err, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("replacementGross = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestExchangeProviderRefundFailureRequiresValidTerminalBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"valid", http.StatusUnprocessableEntity, `{"code":"provider_refund_failed","provider_ref":"re_terminal"}`, true},
		{"wrong code", http.StatusUnprocessableEntity, `{"code":"other","provider_ref":"re_terminal"}`, false},
		{"missing reference", http.StatusUnprocessableEntity, `{"code":"provider_refund_failed"}`, false},
		{"malformed", http.StatusUnprocessableEntity, `{`, false},
		{"wrong status", http.StatusBadGateway, `{"code":"provider_refund_failed","provider_ref":"re_terminal"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := providerRefundFailure(tc.status, []byte(tc.body))
			if tc.want != errors.Is(err, refunds.ErrProviderRefundFailed) {
				t.Fatalf("providerRefundFailure = %v, want terminal=%t", err, tc.want)
			}
			if tc.want && !strings.Contains(err.Error(), "re_terminal") {
				t.Fatalf("terminal error lost provider reference: %v", err)
			}
		})
	}
}

// ai-review pass 4. The exchange hold is keyed on the exchange IDENTITY, so two concurrent
// requests sharing an idempotency key and target share the hold. On ErrExchangeConflict the
// OTHER request owns that exchange and is about to finalize this very claim — releasing it
// would break the winner and leave a durable exchange bound to a released claim. Every
// other bind error means nothing bound under this identity, so the hold is ours to return.
func TestAHoldIsOursUnlessTheBindConflicts(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"conflict — the winner shares this hold": {commercestore.ErrExchangeConflict, false},
		"order already exchanged":                {commercestore.ErrOrderNotExchangeable, true},
		"unknown order":                          {sql.ErrNoRows, true},
		"anything else":                          {errors.New("connection reset"), true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := holdIsOurs(tc.err); got != tc.want {
				t.Fatalf("shouldRelease(%v) = %t, want %t", tc.err, got, tc.want)
			}
		})
	}
}
