//go:build smoke

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/payments/internal/psp"
	"ticketing/services/payments/internal/store"
)

// A provider can capture a payment and lose the answer. Status resolution then proves the capture, and
// Commerce completes the order from it. That capture must reach the journal and the settlement ledger
// exactly as a capture on the charge path does (ADR-048 §3f).

// settledCharge is one charge of 5600 with a passed-on fee, an absorbed fee and two payees.
type settledCharge struct {
	refusedCharge
	venue, partner uuid.UUID
}

func newSettledCharge() settledCharge {
	c := settledCharge{refusedCharge: newRefusedCharge(), venue: uuid.New(), partner: uuid.New()}
	c.key = "settled-" + c.org.String()
	c.body = c.withVenueName("The venue")
	return c
}

func (c settledCharge) withVenueName(name string) string {
	return c.chargeOf("fake-ok", 5600, fmt.Sprintf(`"settlement":{"face_value":5000,"passed_on":600,"absorbed":400,"total_amount":5600,"currency":"EUR","fees":[
		{"fee_code":"booking","incidence":"passed_on","amount":600,"currency":"EUR","parts":[
			{"payee_id":"%s","kind":"venue","display_name":"%s","external_reference":"acct-venue","share_bps":7500},
			{"payee_id":"%s","kind":"partner","display_name":"The partner","share_bps":2500}]},
		{"fee_code":"service","incidence":"absorbed","amount":400,"currency":"EUR","parts":[
			{"payee_id":"%s","kind":"venue","display_name":"%s","external_reference":"acct-venue","share_bps":10000}]}]}`,
		c.venue, name, c.partner, c.venue, name))
}

// wantLedger is the attribution that the plan above requires: the organizer gets the face value less the
// absorbed fee, and each payee gets its share of each fee.
func (c settledCharge) wantLedger() []string {
	want := []string{
		"face_value|||||4600|EUR",
		"fee|booking|passed_on|" + c.venue.String() + "|venue/The venue/acct-venue|450|EUR",
		"fee|booking|passed_on|" + c.partner.String() + "|partner/The partner/|150|EUR",
		"fee|service|absorbed|" + c.venue.String() + "|venue/The venue/acct-venue|400|EUR",
	}
	slices.Sort(want)
	return want
}

func (c settledCharge) factID(kind string) uuid.UUID {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+c.org.String()+":"+c.key+":payment."+kind))
}

func (c settledCharge) facts(t *testing.T, db *sql.DB, ctx context.Context) []string {
	t.Helper()
	return queryStrings(t, db, ctx, `SELECT concat_ws('|',fact_type,fact_id,amount,currency,buyer_id,payload->>'order_id')
		FROM journal_entries WHERE organizer_id=$1 ORDER BY sequence`, c.org)
}

func (c settledCharge) wantFacts() []string {
	line := func(kind string) string {
		return fmt.Sprintf("payment.%s|%s|5600|EUR|%s|%s", kind, c.factID(kind), c.buyer, c.order)
	}
	return []string{line("authorized"), line("captured")}
}

func (c settledCharge) ledger(t *testing.T, db *sql.DB, ctx context.Context) []string {
	t.Helper()
	got := queryStrings(t, db, ctx, `SELECT concat(entry_kind,'|',fee_code,'|',incidence,'|',payee_id,'|',
		CASE WHEN payee_id IS NOT NULL THEN concat(payee_kind,'/',payee_display_name,'/',payee_external_ref) END,'|',amount,'|',currency)
		FROM settlement_entries WHERE organizer_id=$1`, c.org)
	slices.Sort(got)
	return got
}

func queryStrings(t *testing.T, db *sql.DB, ctx context.Context, query string, args ...any) []string {
	t.Helper()
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// assertCaptured requires the complete record of one capture: the resolved operation, its two facts and its
// ledger lines. The store tests verify the hash chain: other tests write to this database under other keys.
func (c settledCharge) assertCaptured(t *testing.T, db *sql.DB, ctx context.Context) {
	t.Helper()
	if got, want := c.facts(t, db, ctx), c.wantFacts(); !slices.Equal(got, want) {
		t.Errorf("facts = %v\nwant %v", got, want)
	}
	if got, want := c.ledger(t, db, ctx), c.wantLedger(); !slices.Equal(got, want) {
		t.Errorf("ledger = %v\nwant %v", got, want)
	}
	c.assertRecord(t, db, ctx, "captured", c.factID("captured"), 0)
}

func (c settledCharge) assertNoCaptureRecord(t *testing.T, db *sql.DB, ctx context.Context) {
	t.Helper()
	if got := c.facts(t, db, ctx); len(got) != 0 {
		t.Errorf("facts = %v, want none", got)
	}
	if got := c.ledger(t, db, ctx); len(got) != 0 {
		t.Errorf("ledger = %v, want none", got)
	}
}

func (c settledCharge) assertStatusCaptured(t *testing.T, name string, h http.Handler) {
	t.Helper()
	res := statusRequest(t, h, c.org, c.key)
	body := decodeEvidence(t, res)
	if res.Code != http.StatusOK || body["outcome"] != "captured" || body["captured_amount"] != float64(5600) ||
		body["confirmed_captured_amount"] != float64(5600) || body["confirmed_currency"] != "EUR" {
		t.Errorf("%s = %d %v, want a confirmed capture of 5600 EUR", name, res.Code, body)
	}
}

// lostReplyPSP lets the provider do each charge and loses the answer.
type lostReplyPSP struct{ psp.PSP }

func (p lostReplyPSP) Authorize(ctx context.Context, req psp.AuthorizeRequest) (psp.Result, error) {
	if _, err := p.PSP.Authorize(ctx, req); err != nil {
		return psp.Result{}, err
	}
	return psp.Result{}, errors.New("no answer")
}

// The defect: the provider took the money, recovery proved it, and the journal and the ledger stayed empty.
func TestACaptureThatStatusResolvesIsJournaledAndSettled(t *testing.T) {
	db, ctx := refundDB(t)
	c := newSettledCharge()
	h := refundServerWithPSP(t, db, lostReplyPSP{psp.NewFake()})

	assertInternalError(t, "charge with a lost answer", postCharge(t, h, c.key, c.body), "payment provider error")
	c.assertNoCaptureRecord(t, db, ctx)

	c.assertStatusCaptured(t, "first status", h)
	c.assertCaptured(t, db, ctx)

	// Neither a second status nor a later charge adds a fact or a line.
	c.assertStatusCaptured(t, "second status", h)
	assertResolvedReplay(t, "later charge", postCharge(t, h, c.key, c.body), http.StatusOK, "captured", c.factID("captured"))
	c.assertCaptured(t, db, ctx)
}

// The two paths must agree on the complete record, or one of them is wrong.
func TestTheChargePathWritesTheSameCaptureRecord(t *testing.T) {
	db, ctx := refundDB(t)
	c := newSettledCharge()
	if res := postCharge(t, refundServerWithPSP(t, db, psp.NewFake()), c.key, c.body); res.Code != http.StatusOK {
		t.Fatalf("charge = %d %s", res.Code, res.Body.String())
	}
	c.assertCaptured(t, db, ctx)
}

// duringPSP runs a step while the provider call of a charge is open.
type duringPSP struct {
	psp.PSP
	during func()
}

func (p duringPSP) Authorize(ctx context.Context, req psp.AuthorizeRequest) (psp.Result, error) {
	p.during()
	return p.PSP.Authorize(ctx, req)
}

// Recovery can resolve the operation while its charge still waits. The charge then answers with the
// recorded capture and adds nothing.
func TestAStatusDuringAChargeRecordsTheCaptureOnce(t *testing.T) {
	db, ctx := refundDB(t)
	c := newSettledCharge()
	var h http.Handler
	h = refundServerWithPSP(t, db, duringPSP{PSP: psp.NewFake(), during: func() { c.assertStatusCaptured(t, "status during the charge", h) }})

	res := postCharge(t, h, c.key, c.body)
	body := decodeEvidence(t, res)
	if res.Code != http.StatusOK || body["status"] != "captured" || body["payment_id"] != c.factID("captured").String() || body["replay"] != true {
		t.Errorf("charge = %d %v, want a replay of the recorded capture", res.Code, body)
	}
	c.assertCaptured(t, db, ctx)
}

// failCompletion makes each write of a captured status fail for this organizer, as a crash between the
// journal and the operation would.
func (c settledCharge) failCompletion(t *testing.T, db *sql.DB, ctx context.Context) (repair func()) {
	t.Helper()
	name := "fail_completion_" + strings.ReplaceAll(c.org.String(), "-", "")
	if _, err := db.ExecContext(ctx, `CREATE FUNCTION `+name+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$;
		CREATE TRIGGER `+name+` BEFORE UPDATE ON payment_operations FOR EACH ROW
		WHEN (NEW.organizer_id='`+c.org.String()+`' AND NEW.status='captured') EXECUTE FUNCTION `+name+`()`); err != nil {
		t.Fatal(err)
	}
	repair = func() {
		if _, err := db.Exec(`DROP TRIGGER IF EXISTS ` + name + ` ON payment_operations; DROP FUNCTION IF EXISTS ` + name); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(repair)
	return repair
}

// The facts, the ledger and the operation commit together or not at all, on both paths.
func TestAFailedCaptureWriteLeavesNoPartOfTheRecord(t *testing.T) {
	for _, path := range []string{"charge", "status"} {
		t.Run(path, func(t *testing.T) {
			db, ctx := refundDB(t)
			c := newSettledCharge()
			provider := psp.PSP(psp.NewFake())
			if path == "status" {
				provider = lostReplyPSP{provider}
				assertInternalError(t, "charge with a lost answer", postCharge(t, refundServerWithPSP(t, db, provider), c.key, c.body), "payment provider error")
			}
			h := refundServerWithPSP(t, db, provider)
			repair := c.failCompletion(t, db, ctx)

			if path == "charge" {
				assertInternalError(t, "charge", postCharge(t, h, c.key, c.body), "persist payment result")
			} else if res := statusRequest(t, h, c.org, c.key); res.Code != http.StatusInternalServerError {
				t.Errorf("status = %d %s, want 500", res.Code, res.Body.String())
			}
			c.assertNoCaptureRecord(t, db, ctx)
			c.assertRecord(t, db, ctx, "NULL", uuid.Nil, 0)

			repair()
			c.assertStatusCaptured(t, "status after the repair", h)
			c.assertCaptured(t, db, ctx)
		})
	}
}

// A stored state that says "no money is held" is stronger than a late answer of the provider. Status then
// answers from the record and writes nothing, also when the late answer is a capture.
func TestALateCaptureAnswerDoesNotReplaceAStoredState(t *testing.T) {
	db, ctx := refundDB(t)
	c := newSettledCharge()
	h := refundServerWithPSP(t, db, lostReplyPSP{psp.NewFake()})
	assertInternalError(t, "charge with a lost answer", postCharge(t, h, c.key, c.body), "payment provider error")
	if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET provider_state='voided',authorized_amount=0,captured_amount=0 WHERE organizer_id=$1`, c.org); err != nil {
		t.Fatal(err)
	}

	logs := captureLog(t)
	res := statusRequest(t, h, c.org, c.key)
	if line := logs.String(); strings.Count(line, "level=ERROR") != 1 || !strings.Contains(line, c.order.String()) {
		t.Errorf("log = %q, want one error that names the order", line)
	}
	if body := decodeEvidence(t, res); res.Code != http.StatusOK || body["outcome"] != "voided" || body["captured"] != false || body["captured_amount"] != float64(0) {
		t.Errorf("status = %d %v, want the stored void", res.Code, body)
	}
	c.assertNoCaptureRecord(t, db, ctx)
	c.assertRecord(t, db, ctx, "NULL", uuid.Nil, 0)
}

// An operation that an older build bound has a digest and no plan, so Payments cannot attribute its
// money. Status keeps the evidence, writes no fact, and says so: one error in the log and one row in the
// report. The plan can still arrive with a repeated charge, which then writes the complete record.
func TestACaptureWithoutAStoredPlanIsReportedAndCanStillSettle(t *testing.T) {
	db, ctx := refundDB(t)
	c := newSettledCharge()
	h := refundServerWithPSP(t, db, &failingOncePSP{PSP: psp.NewFake()})
	assertInternalError(t, "charge with a lost answer", postCharge(t, h, c.key, c.body), "payment provider error")
	if _, err := db.ExecContext(ctx, `UPDATE payment_operations SET settlement_plan=NULL WHERE organizer_id=$1`, c.org); err != nil {
		t.Fatal(err)
	}
	if got := c.unjournaled(t, db, ctx); len(got) != 0 {
		t.Errorf("report before the capture is known = %v, want none", got)
	}

	logs := captureLog(t)
	c.assertStatusCaptured(t, "status", h)
	c.assertNoCaptureRecord(t, db, ctx)
	c.assertRecord(t, db, ctx, "NULL", uuid.Nil, 0)
	line := logs.String()
	if strings.Count(line, "level=ERROR") != 1 || !strings.Contains(line, c.org.String()) || !strings.Contains(line, c.order.String()) {
		t.Errorf("log = %q, want one error that names the organizer and the order", line)
	}
	if strings.Contains(line, "fake-ok") {
		t.Errorf("log = %q, want no payment token", line)
	}
	report := c.unjournaled(t, db, ctx)
	if len(report) != 1 || report[0].OrderID != c.order || report[0].IdempotencyKey != c.key || report[0].Amount != 5600 || report[0].Currency != "EUR" || report[0].Repairable {
		t.Errorf("report = %+v, want this operation, which no command can repair", report)
	}

	c.expireLease(t, db, ctx)
	if res := postCharge(t, h, c.key, c.body); res.Code != http.StatusOK {
		t.Fatalf("repeated charge = %d %s, want 200", res.Code, res.Body.String())
	}
	c.assertCaptured(t, db, ctx)
	if got := c.unjournaled(t, db, ctx); len(got) != 0 {
		t.Errorf("report after the repeated charge = %v, want none", got)
	}
}

func (c settledCharge) unjournaled(t *testing.T, db *sql.DB, ctx context.Context) []store.UnjournaledCapture {
	t.Helper()
	all, err := store.ListUnjournaledCaptures(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(u store.UnjournaledCapture) bool { return u.OrganizerID != c.org })
}

// The digest does not cover a payee's name. A retry with a new name is the same plan, and the ledger
// must keep the name of the first bind.
func TestARetryKeepsThePayeeNamesOfTheFirstBind(t *testing.T) {
	db, ctx := refundDB(t)
	c := newSettledCharge()
	h := refundServerWithPSP(t, db, &failingOncePSP{PSP: psp.NewFake()})
	assertInternalError(t, "charge with a lost answer", postCharge(t, h, c.key, c.body), "payment provider error")
	c.expireLease(t, db, ctx)
	if res := postCharge(t, h, c.key, c.withVenueName("Another name")); res.Code != http.StatusOK {
		t.Fatalf("retry = %d %s, want 200", res.Code, res.Body.String())
	}
	c.assertCaptured(t, db, ctx)
}
