package api

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
)

// TKT-654. Commerce forwards inventory's `hold_spent` on a SEATED reserve, and only
// there. Each predicate of seatedHoldSpent has its own case below, and each case
// satisfies every other predicate, so removing one predicate turns its own case red.
//
// The public cases go through Router(nil, true): the response validator is ON, so a
// missing `hold_spent` in commerce's Error.code enum turns the forwarded body into a
// 500 here, at the commerce tier (ADR-028).

const (
	inventoryHoldSpent = `{"error":"conflicting terminal state: seat claim is spent","code":"hold_spent"}`
	commerceHoldSpent  = `{"code":"hold_spent","error":"the hold for this reservation has ended"}`
	holdSpentSeats     = `["A/1/1"]`
)

// reserveSeatedAgainst reserves one seat against an inventory that answers every hold
// with invStatus and invBody. It also checks that the reserve reached inventory's seat
// hold route, so a refusal for another reason cannot pass as the intended one.
func reserveSeatedAgainst(t *testing.T, invStatus int, invBody string) *httptest.ResponseRecorder {
	t.Helper()
	s, path, _, done := seatedStack(t, invStatus, invBody)
	defer done()
	res := reserveSeats(t, s, "hold-spent-"+t.Name(), holdSpentSeats)
	if *path != "/holds/seats" {
		t.Fatalf("seated reserve reached inventory at %q, want /holds/seats", *path)
	}
	return res
}

// Positive case: every predicate holds. The body is rebuilt, not forwarded, so
// inventory's message never reaches a public caller.
func TestASeatedHoldSpentRefusalIsForwarded(t *testing.T) {
	res := reserveSeatedAgainst(t, http.StatusConflict, inventoryHoldSpent)
	assertReserveAnswer(t, res, http.StatusConflict, commerceHoldSpent)
}

// Status predicate: the code counts only on inventory's 409.
func TestAHoldSpentBodyOnAnotherStatusIsNotForwarded(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			res := reserveSeatedAgainst(t, status, inventoryHoldSpent)
			assertReserveAnswer(t, res, http.StatusConflict, commerceCodeless)
		})
	}
}

// Transport predicate. call() returns a nil body with any error and status 0 on a
// transport error, so the HTTP case below is also refused by the status and body
// predicates. The direct helper subtest is the only case that isolates `err != nil`:
// it gives the helper a 409 and a valid hold_spent body together with an error.
// It proves the helper only. Passing err at the two call sites is wiring that no
// HTTP-tier test can tell apart today (the same limit publicGASoldOut records).
func TestAnUnreachableInventoryIsNotHoldSpent(t *testing.T) {
	t.Run("unreachable inventory", func(t *testing.T) {
		s, _, _, done := seatedStack(t, http.StatusConflict, inventoryHoldSpent)
		defer done()
		s.inventoryURL = "http://127.0.0.1:1"
		res := reserveSeats(t, s, "hold-spent-"+t.Name(), holdSpentSeats)
		assertReserveAnswer(t, res, http.StatusConflict, commerceCodeless)
	})
	t.Run("helper refuses an error with a hold_spent 409", func(t *testing.T) {
		if seatedHoldSpent(errors.New("transport"), http.StatusConflict, []byte(inventoryHoldSpent)) {
			t.Fatal("seatedHoldSpent accepted a call that returned an error")
		}
		if !seatedHoldSpent(nil, http.StatusConflict, []byte(inventoryHoldSpent)) {
			t.Fatal("control: seatedHoldSpent refused a clean hold_spent 409")
		}
	})
}

// Body predicate: the whole body must decode, with a string `error` and a string
// `code`. A malformed body is not evidence that the key is spent.
func TestAMalformedHoldSpentBodyIsNotForwarded(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON":             `hold_spent`,
		"error missing":        `{"code":"hold_spent"}`,
		"error not a string":   `{"error":7,"code":"hold_spent"}`,
		"code of another type": `{"error":"conflicting terminal state: seat claim is spent","code":1}`,
		"code null":            `{"error":"conflicting terminal state: seat claim is spent","code":null}`,
		"empty body":           ``,
		"truncated":            `{"error":"conflicting terminal state: seat claim is spent","code":"hold_spent"`,
		// The input class that separates the decode check from the field checks:
		// json.Unmarshal fills `error` and the first `code` and THEN reports the type
		// error on the second `code`.
		"repeated code of another type": `{"error":"conflicting terminal state: seat claim is spent","code":"hold_spent","code":5}`,
	} {
		t.Run(name, func(t *testing.T) {
			res := reserveSeatedAgainst(t, http.StatusConflict, body)
			assertReserveAnswer(t, res, http.StatusConflict, commerceCodeless)
		})
	}
}

// Code predicate: exactly `hold_spent`. Every keep-class, as inventory really sends it,
// keeps the code-less answer. A transient pin failure keeps the hold live (ADR-031),
// so it must never look spent.
func TestEveryOtherSeatedInventoryRefusalStaysCodeless(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"transient pin failure":    {http.StatusServiceUnavailable, `{"error":"seat pin temporarily unavailable, retry","code":"pin_unavailable"}`},
		"deterministic pin reject": {http.StatusConflict, `{"error":"one or more seats are not available in the current seat map","code":"seat_unavailable"}`},
		"capacity refusal":         {http.StatusConflict, `{"error":"insufficient capacity"}`},
		"idempotency mismatch":     {http.StatusConflict, `{"error":"idempotency key reused with different request"}`},
		"pool kind mismatch":       {http.StatusConflict, `{"error":"claim kind does not match pool kind"}`},
		"bare conflict":            {http.StatusConflict, `{"error":"conflicting terminal state"}`},
		"code in another case":     {http.StatusConflict, `{"error":"conflicting terminal state: seat claim is spent","code":"HOLD_SPENT"}`},
		"code with padding":        {http.StatusConflict, `{"error":"conflicting terminal state: seat claim is spent","code":"hold_spent "}`},
	} {
		t.Run(name, func(t *testing.T) {
			res := reserveSeatedAgainst(t, tc.status, tc.body)
			assertReserveAnswer(t, res, http.StatusConflict, commerceCodeless)
		})
	}
}

// GA isolation: the GA path never calls seatedHoldSpent, so a GA reserve keeps its
// code-less answer even when inventory says `hold_spent`.
//
// The partner half is structural, not a predicate test: partner and exchange-target
// bodies cannot reach seatedInventoryRefusal (PartnerReservationCreate has no
// seat_identities, and the exchange target hold uses the GA route). It stays as a
// regression check and no mutation of seatedHoldSpent can turn it red.
func TestAGAReserveNeverForwardsHoldSpent(t *testing.T) {
	t.Run("public GA", func(t *testing.T) {
		res := reservePublicGA(t, soldOutStack(t, http.StatusConflict, inventoryHoldSpent))
		assertReserveAnswer(t, res, http.StatusConflict, commerceCodeless)
	})
	t.Run("partner GA", func(t *testing.T) {
		s := soldOutStackFor(t, ptr("reseller-acme"), http.StatusConflict, inventoryHoldSpent)
		body := `{"organizer_id":"` + pricingOrg + `","ticket_type_id":"` + pricingTT + `","quantity":2}`
		req := httptest.NewRequest(http.MethodPost, "/reservations", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "hold-spent-"+t.Name())
		res := httptest.NewRecorder()
		s.reserveWithScope(res, req, &partnerScope{
			OrganizerID: uuid.MustParse(pricingOrg),
			ChannelCode: "reseller-acme",
			ResellerID:  uuid.MustParse(pricingReseller),
		})
		assertReserveAnswer(t, res, http.StatusConflict, commerceCodeless)
	})
}
