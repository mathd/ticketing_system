//go:build smoke

package smoke_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// TKT-115 (ADR-032 Slice 3): commerce recovery drains the states TKT-114's endpoints
// exist for, against the composed stack — real PostgreSQL (commerce migration 0005),
// the real recovery runner (RECOVERY_INTERVAL=2s in the smoke override), real payments,
// fake PSP. The fake-auth-hold token is the offline crashed-provider-flow testbed: the
// charge 500s, the operation stays bound-unresolved, and the runner must resolve it via
// status → void without a human.

func commerceDB(t *testing.T, ctx context.Context) *pgx.Conn {
	t.Helper()
	db, err := pgx.Connect(ctx, dsn("commerce", "commerce"))
	if err != nil {
		t.Fatalf("connect commerce db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	return db
}

// A payment_unknown order (auth-hold charge died mid-protocol) is resolved end to end:
// the runner asks PSP status (authorized), voids the hold, records `no_side_effect`,
// releases the seat, and the order presents to the buyer as a timed-out checkout while
// the audit column keeps the real resolution (COS1).
func TestRecoveryDrainsPaymentUnknownViaStatusAndVoid(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, ticketType := setupCheckoutOffer(t, "psprecov")
	reservation := reserveCheckout(t, ticketType, "psp-recov-reserve-"+uuid.NewString())

	code, body := postWithKey(t, gatewayURL+"/api/commerce/orders", "psp-recov-order-"+uuid.NewString(),
		map[string]any{"reservation_id": reservation["reservation_id"], "name": "Hold Buyer",
			"email": "hold@example.test", "payment_token": "fake-auth-hold"})
	if code != 202 {
		t.Fatalf("auth-hold checkout = %d %s, want 202 (recovery pending)", code, body)
	}
	var pending struct {
		OrderID string `json:"order_id"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal(body, &pending); err != nil {
		t.Fatal(err)
	}
	if pending.Status != "payment_unknown" {
		t.Fatalf("checkout status = %q, want payment_unknown", pending.Status)
	}

	// Age the order past the in-flight grace period so the 2s-interval runner claims it
	// now instead of two minutes from now. The runner's own predicates stay untouched.
	db := commerceDB(t, ctx)
	tag, err := db.Exec(ctx, `UPDATE orders SET updated_at=now()-interval '10 minutes',
		recovery_next_attempt_at=now() WHERE id=$1`, pending.OrderID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("age order: %v (rows=%d)", err, tag.RowsAffected())
	}

	retry(t, 45*time.Second, func() error {
		code, body, _ := getWithHeaders(t, gatewayURL+"/api/commerce/orders/"+pending.OrderID)
		if code != http.StatusOK {
			return fmt.Errorf("order state = %d %s", code, body)
		}
		var state struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(body, &state); err != nil {
			return err
		}
		if state.Status != "timeout" {
			return fmt.Errorf("order status = %q, want timeout (recovery not done)", state.Status)
		}
		return nil
	})

	// The audit column keeps the PSP-status-proven resolution distinct (G1/COS1) …
	var outcome string
	var idempotencyKey string
	var organizerID string
	if err := db.QueryRow(ctx, `SELECT o.terminal_outcome, o.idempotency_key, r.organizer_id::text
		FROM orders o JOIN reservations r ON r.id=o.reservation_id WHERE o.id=$1`,
		pending.OrderID).Scan(&outcome, &idempotencyKey, &organizerID); err != nil {
		t.Fatal(err)
	}
	if outcome != "no_side_effect" {
		t.Fatalf("terminal_outcome = %q, want no_side_effect", outcome)
	}
	// … the seat obligation is discharged …
	var resStatus string
	if err := db.QueryRow(ctx, `SELECT r.status FROM reservations r JOIN orders o ON o.reservation_id=r.id
		WHERE o.id=$1`, pending.OrderID).Scan(&resStatus); err != nil {
		t.Fatal(err)
	}
	if resStatus != "failed" {
		t.Fatalf("reservation status = %q, want failed", resStatus)
	}
	// … and payments' durable evidence shows the completed void superseding the stale
	// authorized state (payment.voided was appended by payments, not commerce).
	statusURL := paymentsURL + "/internal/psp/status?organizer_id=" + organizerID + "&idempotency_key=" + idempotencyKey
	code, body = internalJSON(t, http.MethodGet, statusURL, "", nil)
	if code != http.StatusOK {
		t.Fatalf("psp status = %d: %s", code, body)
	}
	var st struct {
		Outcome              string `json:"outcome"`
		TerminalNoSideEffect bool   `json:"terminal_no_side_effect"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if st.Outcome != "voided" || !st.TerminalNoSideEffect {
		t.Fatalf("psp status = %+v, want voided/terminal-no-side-effect", st)
	}
}

// COS2 composed (ai-review B7): captured money whose inventory claim is gone is
// REFUNDED by the real runner through the real payments compensation surface — not a
// fabricated status flip. The mid-protocol crash (commerce died between capture and
// confirm) is staged by construction: a real reservation + a real captured payments
// operation under the order's idempotency key + a fabricated confirmation_pending order
// row + an expired hold. The runner must confirm → ErrClaimGone → queue → status →
// refund → payment.refunded (payments-owned) → order.failed → refunded.
func TestRecoveryRefundsCapturedMoneyWithGoneClaim(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, ticketType := setupCheckoutOffer(t, "psprefund")
	reservation := reserveCheckout(t, ticketType, "psp-refund-reserve-"+uuid.NewString())
	orderID := uuid.NewString()
	chargeKey := "psp-refund-order-" + uuid.NewString()

	// The money side really happened: a captured operation with durable evidence.
	code, body := internalJSON(t, http.MethodPost, paymentsURL+"/internal/charges", chargeKey,
		map[string]any{"order_id": orderID, "organizer_id": organizerID,
			"buyer_id": reservation["buyer_id"], "amount": 2500, "currency": "EUR",
			"payment_token": "fake-ok", "settlement": feeFreeSettlement(2500)})
	if code != http.StatusOK {
		t.Fatalf("charge = %d: %s", code, body)
	}

	// The seat is gone: the hold expired while the order was stuck.
	//
	// This has to commit BEFORE the order row exists — do not restore the production
	// chronology here (TKT-132). The row below is staged already past the recovery
	// grace period, so it is sweep-eligible the instant it lands; if the expiry is
	// still in flight the 2s runner confirms a live claim, completes the order, and
	// the confirm → ErrClaimGone → refund path this test exists to pin never runs.
	// `completed` is terminal, so the poll below then burns its whole deadline.
	// Expiry is lazy in inventory (evaluated on read, no reaper), so nothing observes
	// the expired claim in the window this opens.
	expireInventoryHold(t, fmt.Sprint(reservation["hold_id"]))

	// The commerce side died after the capture 200, before confirm: exactly the row
	// state the crash leaves behind (aged past the grace period).
	db := commerceDB(t, ctx)
	if _, err := db.Exec(ctx, `INSERT INTO orders(id,reservation_id,status,idempotency_key,request_fingerprint,updated_at)
		VALUES($1,$2,'confirmation_pending',$3,'smoke-crash-fp',now()-interval '10 minutes')`,
		orderID, reservation["reservation_id"], chargeKey); err != nil {
		t.Fatalf("stage crashed order: %v", err)
	}

	retry(t, 45*time.Second, func() error {
		code, body, _ := getWithHeaders(t, gatewayURL+"/api/commerce/orders/"+orderID)
		if code != http.StatusOK {
			return fmt.Errorf("order state = %d %s", code, body)
		}
		var state struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(body, &state); err != nil {
			return err
		}
		// A terminal status other than refunded can never converge, so polling on is
		// dead time: fail now and say which branch recovery took. The terminal set is
		// the complement of orders_recovery_claimable_idx (commerce migration 0005) —
		// `reconciliation_required` is NOT terminal, it is the queued compensation this
		// test expects to pass through (TKT-132).
		switch state.Status {
		case "completed", "declined", "timeout":
			t.Fatalf("order status = %q is terminal, want refunded: recovery resolved this order "+
				"without hitting ErrClaimGone, so the captured-money-with-gone-claim path never ran",
				state.Status)
		}
		if state.Status != "refunded" {
			return fmt.Errorf("order status = %q, want refunded", state.Status)
		}
		return nil
	})

	// Payments owns the compensating fact: its evidence now answers refunded.
	statusURL := paymentsURL + "/internal/psp/status?organizer_id=" + organizerID + "&idempotency_key=" + chargeKey
	code, body = internalJSON(t, http.MethodGet, statusURL, "", nil)
	if code != http.StatusOK {
		t.Fatalf("psp status = %d: %s", code, body)
	}
	var st struct {
		Outcome              string `json:"outcome"`
		TerminalNoSideEffect bool   `json:"terminal_no_side_effect"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if st.Outcome != "refunded" || st.TerminalNoSideEffect {
		t.Fatalf("psp status = %+v, want refunded and NOT terminal-no-side-effect", st)
	}
	// The seat obligation is discharged, never sold.
	var resStatus string
	if err := db.QueryRow(ctx, `SELECT status FROM reservations WHERE id=$1`,
		reservation["reservation_id"]).Scan(&resStatus); err != nil {
		t.Fatal(err)
	}
	if resStatus != "failed" {
		t.Fatalf("reservation status = %q, want failed", resStatus)
	}
}

// COS3: past the provider's idempotency-key retention (injected as 24h for the fake via
// PAYMENTS_STATUS_REPLAY_RETENTION), a ref-less unresolved operation's status answers
// 409 — never a replay that could mint a second PaymentIntent — and the operation
// lookup exposes the deadline commerce's pre-check reads. The same charge, sent again, gets the
// coded 409 (TKT-703), while the lease of the first one is live and also after it ends. The
// operation stays without a result.
func TestStatusReplayWindowExpiryAnswers409(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	organizer := uuid.NewString()
	chargeKey := "psp-expiry-smoke-" + uuid.NewString()

	// An auth-hold charge 500s and leaves the operation bound-unresolved, ref-less.
	charge := map[string]any{"order_id": uuid.NewString(), "organizer_id": organizer, "buyer_id": uuid.NewString(),
		"amount": 1250, "currency": "EUR", "payment_token": "fake-auth-hold", "settlement": feeFreeSettlement(1250)}
	code, body := internalJSON(t, http.MethodPost, paymentsURL+"/internal/charges", chargeKey, charge)
	if code != http.StatusInternalServerError {
		t.Fatalf("auth-hold charge = %d %s, want 500 (bound, unresolved)", code, body)
	}

	// Within the window: the lookup exposes the deadline, and status resolves.
	lookupURL := paymentsURL + "/internal/operations?organizer_id=" + organizer + "&idempotency_key=" + chargeKey
	code, body = internalJSON(t, http.MethodGet, lookupURL, "", nil)
	if code != http.StatusOK {
		t.Fatalf("lookup = %d: %s", code, body)
	}
	var op struct {
		Resolved               bool       `json:"resolved"`
		OccurredAt             *time.Time `json:"occurred_at"`
		StatusReplayDeadlineAt *time.Time `json:"status_replay_deadline_at"`
	}
	if err := json.Unmarshal(body, &op); err != nil {
		t.Fatal(err)
	}
	if op.Resolved || op.OccurredAt == nil || op.StatusReplayDeadlineAt == nil {
		t.Fatalf("unresolved ref-less operation must expose occurred_at and the replay deadline: %s", body)
	}

	// Expire it: backdate the durable bind time past the 24h retention.
	db, err := pgx.Connect(ctx, dsn("payments", "payments"))
	if err != nil {
		t.Fatalf("connect payments db: %v", err)
	}
	defer func() { _ = db.Close(context.Background()) }()
	tag, err := db.Exec(ctx, `UPDATE payment_operations SET occurred_at=now()-interval '25 hours'
		WHERE organizer_id=$1 AND idempotency_key=$2`, organizer, chargeKey)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("backdate operation: %v (rows=%d)", err, tag.RowsAffected())
	}

	const expired = `{"code":"charge_window_expired","error":"charge window expired; manual reconciliation required"}`
	code, body = internalJSON(t, http.MethodPost, paymentsURL+"/internal/charges", chargeKey, charge)
	if code != http.StatusConflict || strings.TrimSpace(string(body)) != expired {
		t.Errorf("repeated charge with a live lease = %d %s, want 409 %s", code, body, expired)
	}
	tag, err = db.Exec(ctx, `UPDATE payment_operations SET lease_until=now()-interval '1 minute'
		WHERE organizer_id=$1 AND idempotency_key=$2`, organizer, chargeKey)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("end the lease: %v (rows=%d)", err, tag.RowsAffected())
	}
	code, body = internalJSON(t, http.MethodPost, paymentsURL+"/internal/charges", chargeKey, charge)
	if code != http.StatusConflict || strings.TrimSpace(string(body)) != expired {
		t.Errorf("repeated charge after the lease = %d %s, want 409 %s", code, body, expired)
	}
	code, body = internalJSON(t, http.MethodGet, lookupURL, "", nil)
	var after map[string]json.RawMessage
	if err := json.Unmarshal(body, &after); err != nil || code != http.StatusOK {
		t.Fatalf("lookup after the refusals = %d %s: %v", code, body, err)
	}
	if string(after["resolved"]) != "false" || after["status"] != nil || after["fact_id"] != nil {
		t.Errorf("operation after the refusals = %s, want no result", body)
	}

	statusURL := paymentsURL + "/internal/psp/status?organizer_id=" + organizer + "&idempotency_key=" + chargeKey
	code, body = internalJSON(t, http.MethodGet, statusURL, "", nil)
	if code != http.StatusConflict {
		t.Fatalf("expired status = %d %s, want 409", code, body)
	}
}

// F3/R4 (plan-final): a byte-identical checkout replay against an order recovery has
// already resolved answers the terminal truth — it must never fall through to
// re-journal order.created and finalize against a hold recovery released.
func TestCheckoutReplayAgainstRecoveredOrders(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, ticketType := setupCheckoutOffer(t, "pspreplay")
	reservation := reserveCheckout(t, ticketType, "psp-replay-reserve-"+uuid.NewString())
	checkoutKey := "psp-replay-order-" + uuid.NewString()
	checkoutBody := map[string]any{"reservation_id": reservation["reservation_id"], "name": "Replay Buyer",
		"email": "replay@example.test", "payment_token": "fake-decline"}

	code, body := postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != 402 {
		t.Fatalf("declined checkout = %d %s, want 402", code, body)
	}
	var declined struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(body, &declined); err != nil {
		t.Fatal(err)
	}

	// Recovery later refunded this order (fabricated directly: manufacturing a real
	// captured-then-claim-gone order needs a mid-protocol crash the composed stack
	// cannot stage deterministically; the runner path is pinned by unit + store tests).
	db := commerceDB(t, ctx)
	if _, err := db.Exec(ctx, `UPDATE orders SET status='refunded', terminal_outcome=NULL WHERE id=$1`, declined.OrderID); err != nil {
		t.Fatalf("fabricate refunded order: %v", err)
	}
	code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != 402 {
		t.Fatalf("replay against refunded = %d %s, want 402", code, body)
	}
	var replay struct {
		Status string `json:"status"`
		Replay bool   `json:"replay"`
	}
	if err := json.Unmarshal(body, &replay); err != nil {
		t.Fatal(err)
	}
	if replay.Status != "refunded" || !replay.Replay {
		t.Fatalf("replay = %+v, want status=refunded replay=true", replay)
	}

	// Mid-compensation, the same replay is a conflict, not a re-drive.
	if _, err := db.Exec(ctx, `UPDATE orders SET status='reconciliation_required' WHERE id=$1`, declined.OrderID); err != nil {
		t.Fatalf("fabricate reconciliation_required order: %v", err)
	}
	code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != 409 {
		t.Fatalf("replay against reconciliation_required = %d %s, want 409", code, body)
	}

	// TKT-503. A released checkout: the storefront's not-completed copy depends on this
	// exact replay answer. The initial decline already released this
	// reservation's hold. The row is fabricated as above; the runner and store smoke
	// tests cover the transition that writes it.
	tag, err := db.Exec(ctx, `UPDATE orders SET status='timeout', terminal_outcome='not_attempted' WHERE id=$1`, declined.OrderID)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("fabricate released timeout order: %v (rows=%d)", err, tag.RowsAffected())
	}
	code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != http.StatusRequestTimeout {
		t.Fatalf("replay against released timeout = %d %s, want 408", code, body)
	}
	// A fresh value: the refunded replay above already set Replay.
	var released struct {
		OrderID string `json:"order_id"`
		Status  string `json:"status"`
		Replay  bool   `json:"replay"`
	}
	if err := json.Unmarshal(body, &released); err != nil {
		t.Fatal(err)
	}
	if released.Status != "timeout" || released.OrderID != declined.OrderID || !released.Replay {
		t.Fatalf("released replay = %+v, want status=timeout order_id=%s replay=true", released, declined.OrderID)
	}
}

// TKT-116 item 3. A checkout retry that arrives at `release_pending` after the recovery
// lease has lapsed used to fall straight through to the normal order.created -> finalize
// orchestration: `claimOrder` returns errRecoveryInProgress only while the lease is LIVE,
// and the top-of-checkout replay branches covered completed / declined|timeout / refunded /
// reconciliation_required but not this one. So the buyer's retry could re-finalize a claim
// recovery was concurrently releasing — or, once inventory had released it, collect a
// misleading 409 "hold expired".
//
// `release_pending` is not ambiguous: RecordTerminalOutcome writes terminal_outcome and the
// status in ONE statement, so the outcome is already decided and only the inventory release
// is outstanding. Checkout must answer from that durable evidence and orchestrate nothing.
//
// It answers 202 (not 402/408) deliberately: from release_pending the release can still
// find a CONFIRMED claim and park the order for reconciliation (runner.releaseAndFail), so
// the buyer-visible outcome is not yet final. 202 is also exactly what Service.Recovered
// already returns for this state, so both paths agree without changing either.
func TestCheckoutReplayAtReleasePendingAnswersPendingWithoutFinalize(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, ticketType := setupCheckoutOffer(t, "pendingreplay")
	reservation := reserveCheckout(t, ticketType, "release-pending-reserve-"+uuid.NewString())
	checkoutKey := "release-pending-order-" + uuid.NewString()
	checkoutBody := map[string]any{"reservation_id": reservation["reservation_id"], "name": "Pending Buyer",
		"email": "pending@example.test", "payment_token": "fake-decline"}

	// A declined checkout releases the hold and marks the order terminal — which leaves the
	// claim genuinely released, so a fall-through finalize below hits a real released claim
	// rather than a fabricated one.
	code, body := postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != 402 {
		t.Fatalf("declined checkout = %d %s, want 402", code, body)
	}
	var declined struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(body, &declined); err != nil {
		t.Fatal(err)
	}

	// The faithful residue of an ambiguous release: outcome decided and durable, lease
	// lapsed, release outstanding. recovery_next_attempt_at is pushed out so the live runner
	// (RECOVERY_INTERVAL=2s in the smoke override) holds still while the CHECKOUT path is
	// what is under test — checkout never reads that column, so this cannot mask the bug.
	db := commerceDB(t, ctx)
	if _, err := db.Exec(ctx, `UPDATE orders SET status='release_pending', terminal_outcome='declined',
		recovery_lease_until=NULL, recovery_claim_id=NULL,
		recovery_next_attempt_at=now()+interval '1 hour',
		updated_at=now()-interval '10 minutes' WHERE id=$1`, declined.OrderID); err != nil {
		t.Fatalf("stage release_pending order: %v", err)
	}
	var before time.Time
	if err := db.QueryRow(ctx, `SELECT updated_at FROM orders WHERE id=$1`, declined.OrderID).Scan(&before); err != nil {
		t.Fatalf("read staged updated_at: %v", err)
	}

	code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != 202 {
		t.Fatalf("replay against release_pending = %d %s, want 202 (409 means it fell through to inventory finalize)", code, body)
	}
	var replay struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(body, &replay); err != nil {
		t.Fatal(err)
	}
	if replay.Status != "release_pending" {
		t.Fatalf("replay = %+v, want the durable status echoed back", replay)
	}

	// Load-bearing for convergence: recovery only claims orders whose updated_at is older
	// than its 2-minute grace period. If a retry refreshed updated_at, every buyer retry
	// would postpone eligibility and the order would sit at 202 forever.
	var after time.Time
	if err := db.QueryRow(ctx, `SELECT updated_at FROM orders WHERE id=$1`, declined.OrderID).Scan(&after); err != nil {
		t.Fatalf("re-read updated_at: %v", err)
	}
	if !after.Equal(before) {
		t.Fatalf("retry refreshed updated_at (%s -> %s): recovery eligibility is postponed by every retry and the order never drains", before, after)
	}
}

// ai-review F2 (TKT-116). The 202 above promises that something will advance the order.
// That promise is false once recovery has PARKED it: ReleaseStuckOrder sets
// recovery_parked_at when recovery_attempts hits MaxRecoveryAttempts and deliberately
// leaves the status alone, and ClaimStuckOrders excludes parked rows — so no worker will
// ever pick it up again. Answering 202 forever would be a pending state with no path out
// of it. Parked means a human must act, which is exactly what reconciliation_required
// already tells buyers, so it gets the same 409.
func TestCheckoutReplayAtParkedReleasePendingIsNotPending(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, ticketType := setupCheckoutOffer(t, "parkedpending")
	reservation := reserveCheckout(t, ticketType, "parked-pending-reserve-"+uuid.NewString())
	checkoutKey := "parked-pending-order-" + uuid.NewString()
	checkoutBody := map[string]any{"reservation_id": reservation["reservation_id"], "name": "Parked Buyer",
		"email": "parked@example.test", "payment_token": "fake-decline"}

	code, body := postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != 402 {
		t.Fatalf("declined checkout = %d %s, want 402", code, body)
	}
	var declined struct {
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(body, &declined); err != nil {
		t.Fatal(err)
	}

	db := commerceDB(t, ctx)
	// Same residue as the test above, plus the park: attempts exhausted, recovery_parked_at
	// set, status still release_pending — exactly what ReleaseStuckOrder leaves behind.
	if _, err := db.Exec(ctx, `UPDATE orders SET status='release_pending', terminal_outcome='declined',
		recovery_lease_until=NULL, recovery_claim_id=NULL, recovery_parked_at=now(),
		updated_at=now()-interval '10 minutes' WHERE id=$1`, declined.OrderID); err != nil {
		t.Fatalf("stage parked release_pending order: %v", err)
	}

	code, body = postWithKey(t, gatewayURL+"/api/commerce/orders", checkoutKey, checkoutBody)
	if code != 409 {
		t.Fatalf("replay against a PARKED release_pending = %d %s, want 409 — 202 would promise progress no worker can make", code, body)
	}
}

// TKT-298 COS1, composed. An operation left BOUND-UNRESOLVED by a crash on a `fake-ok`
// charge resolves via status instead of 502ing forever, and its order does not park.
//
// WHY THIS TIER, given the payments-side answer is already pinned at the api tier
// (psp_status_confirmation_smoke_test.go). What that test proves is that `pspStatus` returns
// 200; what the ticket is about is that commerce's recovery runner then DRAINS the order.
// Those are different claims and only the composed stack holds both: payments answers, the
// real runner consumes the answer, and the order's terminal state and `recovery_parked_at`
// are commerce's rows. A payments-only test would have been green while orders kept parking.
//
// THE GAP THIS DEMONSTRATES. Before this ticket `Fake.Status` returned Captured with NO
// confirmation; `pspStatus` refuses any Captured resolution that does not Agrees, and a nil
// confirmation never agrees — so payments answered 502 on every attempt, the runner treated
// only a decoded 200 as evidence, and `ReleaseStuckOrder` parked the order once its attempts
// ran out. The suite never saw it because no fixture built an unresolved fake-ok operation:
// the two tests above use `fake-auth-hold`, whose Authorized answer needs no confirmation.
//
// STAGING THE CRASH. The bind must exist without the completion, which no live request
// leaves behind for `fake-ok` (the charge succeeds and completes in one call). So the
// operation row is written directly — bound, `status IS NULL`, no fact — which is exactly
// what a payments crash between BindOperation and CompleteOperation leaves, and exactly the
// row the recovery runner is built to resolve.
func TestRecoveryResolvesAnUnresolvedFakeOKChargeInsteadOfParking(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	_, ticketType := setupCheckoutOffer(t, "pspfakeok")
	reservation := reserveCheckout(t, ticketType, "psp-fakeok-reserve-"+uuid.NewString())
	orderID := uuid.NewString()
	chargeKey := "psp-fakeok-order-" + uuid.NewString()
	const amount = 2500

	// The crashed charge: bound under the order's idempotency key, carrying the durable
	// request the status replay resolves against, and never completed.
	pdb, err := pgx.Connect(ctx, dsn("payments", "payments"))
	if err != nil {
		t.Fatalf("connect payments db: %v", err)
	}
	defer func() { _ = pdb.Close(context.Background()) }()
	if _, err := pdb.Exec(ctx, `
		INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,order_id,buyer_id,
		                               request_amount,request_currency,payment_method_ref)
		VALUES($1,$2,'smoke-crash-fp',$3,$4,$5,'EUR','fake-ok')`,
		organizerID, chargeKey, orderID, reservation["buyer_id"], int64(amount)); err != nil {
		t.Fatalf("stage crashed charge: %v", err)
	}

	// Prove the fixture reached the state it claims BEFORE relying on it: an operation that
	// silently failed to insert, or that arrived already resolved, would make the assertions
	// below pass for a reason that has nothing to do with this ticket.
	var resolved bool
	if err := pdb.QueryRow(ctx, `SELECT status IS NOT NULL FROM payment_operations
		WHERE organizer_id=$1 AND idempotency_key=$2`, organizerID, chargeKey).Scan(&resolved); err != nil {
		t.Fatalf("staged operation not found: %v", err)
	}
	if resolved {
		t.Fatal("staged operation is already resolved; the crash state was not constructed")
	}

	// Commerce's side of the same crash: the order believes its payment is unknown, aged
	// past the recovery grace period so the 2s runner claims it now.
	cdb := commerceDB(t, ctx)
	if _, err := cdb.Exec(ctx, `INSERT INTO orders(id,reservation_id,status,idempotency_key,request_fingerprint,updated_at)
		VALUES($1,$2,'payment_unknown',$3,'smoke-crash-fp',now()-interval '10 minutes')`,
		orderID, reservation["reservation_id"], chargeKey); err != nil {
		t.Fatalf("stage crashed order: %v", err)
	}

	// The runner must DRAIN it. `completed` is the honest outcome: status proves the money
	// was captured, the hold is still live, so the sale stands.
	retry(t, 60*time.Second, func() error {
		var status string
		var parked *time.Time
		if err := cdb.QueryRow(ctx, `SELECT status, recovery_parked_at FROM orders WHERE id=$1`,
			orderID).Scan(&status, &parked); err != nil {
			return err
		}
		// THE ASSERTION THE TICKET IS ABOUT. A parked row is the defect's signature: no
		// worker will ever claim it again, so this can never become true later — fail now
		// and say so rather than burning the deadline.
		if parked != nil {
			t.Fatalf("order parked at %s with status %q: recovery exhausted its attempts, which is "+
				"what happens when payments cannot status-resolve a fake-ok charge", parked, status)
		}
		if status != "completed" {
			return fmt.Errorf("order status = %q, want completed", status)
		}
		return nil
	})

	// And payments' durable evidence carries the provider's figure, not just the outcome —
	// commerce reads only this endpoint, so an answer without it resolves the operation and
	// still leaves the caller unable to see what was confirmed.
	statusURL := paymentsURL + "/internal/psp/status?organizer_id=" + organizerID + "&idempotency_key=" + chargeKey
	code, body := internalJSON(t, http.MethodGet, statusURL, "", nil)
	if code != http.StatusOK {
		t.Fatalf("psp status = %d: %s", code, body)
	}
	var st struct {
		Outcome           string `json:"outcome"`
		Captured          bool   `json:"captured"`
		ConfirmedAmount   *int64 `json:"confirmed_captured_amount"`
		ConfirmedCurrency string `json:"confirmed_currency"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	if st.Outcome != "captured" || !st.Captured {
		t.Fatalf("psp status = %+v, want captured", st)
	}
	if st.ConfirmedAmount == nil || *st.ConfirmedAmount != amount || st.ConfirmedCurrency != "EUR" {
		t.Fatalf("psp status confirmation = (%v,%q), want (%d,EUR): the offline provider must "+
			"confirm the money it simulated moving", st.ConfirmedAmount, st.ConfirmedCurrency, amount)
	}
}
