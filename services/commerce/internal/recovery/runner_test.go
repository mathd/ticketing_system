package recovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/peerevidence"
	"ticketing/services/commerce/internal/store"
)

// These tests assert ADR-016 §Decision 3's decision table at the runner level: given
// the evidence, which transition does the runner choose? The store's smoke tests cover
// what each transition writes; what they cannot show is the choice itself.
//
// The rule under test throughout is §Decision 2: decide from durable evidence, never
// from an inference about what a failed transport did.

// fakeStore records the transitions the runner chose. It is not a database simulator:
// every method exists to answer "was this transition taken, with what arguments".
type fakeStore struct {
	tr    *trace
	claim []store.StuckOrder

	claims    int                // ClaimStuckOrders calls
	outcomes  []string           // RecordTerminalOutcome
	parked    []string           // ParkForReconciliation reasons
	queued    []string           // QueueForCompensation reasons
	refunded  []store.StuckOrder // MarkRefunded
	cleared   int                // ClearRecoveryClaim
	released  []store.StuckOrder // MarkReleased
	failed    []error            // ReleaseStuckOrder causes
	abandoned []abandonCall      // AbandonRecoveryClaim calls (shutdown hand-back), in call order

	// recorded answers OrderFactRecorded: the fact types commerce holds for an order. The
	// default (nil) is "no fact", which no pre-TKT-285 path reads.
	recorded    map[string]bool
	recordedErr error

	// releaseParked and releaseErr are the result ReleaseStuckOrder reports, and each case
	// sets them. They are not computed from the snapshot's attempt count: parking is the
	// decision under test, so a fake that derived it from Attempts would hand the runner the
	// same arithmetic it is being checked against (TKT-322).
	releaseParked bool
	releaseErr    error
	releases      []releaseCall // ReleaseStuckOrder calls, in order

	// abandonErrs scripts AbandonRecoveryClaim's failures by the claim id the caller passed, not
	// by call position. A hand-back that passed the wrong claim id then misses the script, and
	// the exact (order, claim) assertions in the tests see it (TKT-322).
	abandonErrs map[uuid.UUID]error
}

// abandonCall is one AbandonRecoveryClaim call as the fake received it: the order and the claim
// the caller passed, and the context observed at the call.
type abandonCall struct {
	orderID, claimID uuid.UUID
	ctx              ctxObservation
}

// releaseCall is one ReleaseStuckOrder call as the fake received it.
type releaseCall struct {
	orderID, claimID uuid.UUID
	cause            error
	ctx              ctxObservation
}

// ctxObservation is what a fake saw of a context at the moment a store call was made. The
// runner cancels its own bounded contexts before returning, so reading the context after the
// call would show that cancellation, not the one the call was given.
type ctxObservation struct {
	live        bool          // ctx.Err() was nil
	hasDeadline bool          // the context carried a deadline
	remaining   time.Duration // time until that deadline, when there is one
}

func observe(ctx context.Context) ctxObservation {
	o := ctxObservation{live: ctx.Err() == nil}
	if d, ok := ctx.Deadline(); ok {
		o.hasDeadline = true
		o.remaining = time.Until(d)
	}
	return o
}

// boundedFiveSeconds reports whether the context was live with a deadline at most five
// seconds away: the fresh shutdown context that fail() and releaseUndriven both use.
func (o ctxObservation) boundedFiveSeconds() bool {
	return o.live && o.hasDeadline && o.remaining > 0 && o.remaining <= 5*time.Second
}

func (f *fakeStore) OrderFactRecorded(_ context.Context, _ uuid.UUID, factType string) (bool, error) {
	f.tr.add("store.OrderFactRecorded:" + factType)
	return f.recorded[factType], f.recordedErr
}

// Backlog is observability-only and no recovery decision reads it, so the transition
// tests leave it at the zero value. The gauges' behaviour is proven in metrics_test.go
// against a real SDK meter, not here.
func (f *fakeStore) Backlog(context.Context) (store.RecoveryBacklog, error) {
	return store.RecoveryBacklog{}, nil
}

func (f *fakeStore) ClaimStuckOrders(context.Context, int, time.Duration) ([]store.StuckOrder, error) {
	f.claims++
	out := f.claim
	f.claim = nil // one pass only: the runner leases rows, it does not re-read them
	return out, nil
}

func (f *fakeStore) RecordTerminalOutcome(_ context.Context, _, _ uuid.UUID, outcome string) error {
	f.tr.add("store.RecordTerminalOutcome")
	f.outcomes = append(f.outcomes, outcome)
	return nil
}

func (f *fakeStore) ParkForReconciliation(_ context.Context, _, _ uuid.UUID, reason string) error {
	f.tr.add("store.ParkForReconciliation")
	f.parked = append(f.parked, reason)
	return nil
}

func (f *fakeStore) QueueForCompensation(_ context.Context, _, _ uuid.UUID, reason string) error {
	f.tr.add("store.QueueForCompensation")
	f.queued = append(f.queued, reason)
	return nil
}

func (f *fakeStore) MarkRefunded(_ context.Context, s store.StuckOrder) error {
	f.tr.add("store.MarkRefunded")
	f.refunded = append(f.refunded, s)
	return nil
}

func (f *fakeStore) ClearRecoveryClaim(context.Context, uuid.UUID, uuid.UUID) error {
	f.tr.add("store.ClearRecoveryClaim")
	f.cleared++
	return nil
}

func (f *fakeStore) AbandonRecoveryClaim(ctx context.Context, orderID, claimID uuid.UUID) error {
	f.tr.add("store.AbandonRecoveryClaim")
	f.abandoned = append(f.abandoned, abandonCall{orderID: orderID, claimID: claimID, ctx: observe(ctx)})
	return f.abandonErrs[claimID]
}

func (f *fakeStore) MarkReleased(_ context.Context, s store.StuckOrder) error {
	f.tr.add("store.MarkReleased")
	f.released = append(f.released, s)
	return nil
}

func (f *fakeStore) ReleaseStuckOrder(ctx context.Context, orderID, claimID uuid.UUID, cause error) (bool, error) {
	f.tr.add("store.ReleaseStuckOrder")
	f.failed = append(f.failed, cause)
	f.releases = append(f.releases, releaseCall{orderID: orderID, claimID: claimID, cause: cause, ctx: observe(ctx)})
	return f.releaseParked, f.releaseErr
}

type fakePayments struct {
	tr *trace
	// ready answers Ready. It is not a trace step: the runner asks once for each pass, before any
	// order.
	ready error
	op    Operation
	found bool
	err   error
	calls int
	asked []operationQuery // LookupOperation arguments, in call order

	status    PSPStatus
	statusErr error
	// readStatus answers Status when it is set. It lets a test put the real status client behind
	// the runner.
	readStatus   func(context.Context, uuid.UUID, string) (PSPStatus, error)
	statusCalls  int
	voidResult   CompensationResult
	voidErr      error
	voidCalls    int
	refundResult CompensationResult
	refundErr    error
	refundCalls  int
}

// operationQuery is one LookupOperation call as the fake received it.
type operationQuery struct {
	organizerID, orderID uuid.UUID
	key                  string
}

func (f *fakePayments) Ready(context.Context) error { return f.ready }

func (f *fakePayments) LookupOperation(_ context.Context, organizerID, orderID uuid.UUID, key string) (Operation, bool, error) {
	f.tr.add("payments.LookupOperation")
	f.calls++
	f.asked = append(f.asked, operationQuery{organizerID, orderID, key})
	return f.op, f.found, f.err
}

func (f *fakePayments) Status(ctx context.Context, organizerID uuid.UUID, key string) (PSPStatus, error) {
	f.tr.add("payments.Status")
	f.statusCalls++
	if f.readStatus != nil {
		return f.readStatus(ctx, organizerID, key)
	}
	return f.status, f.statusErr
}

func (f *fakePayments) Void(context.Context, uuid.UUID, string) (CompensationResult, error) {
	f.tr.add("payments.Void")
	f.voidCalls++
	return f.voidResult, f.voidErr
}

func (f *fakePayments) Refund(context.Context, uuid.UUID, string) (CompensationResult, error) {
	f.tr.add("payments.Refund")
	f.refundCalls++
	return f.refundResult, f.refundErr
}

type fakeInventory struct {
	tr         *trace
	confirmErr error
	releaseErr error
	confirmed  int
	releases   int
}

func (f *fakeInventory) Confirm(context.Context, uuid.UUID, uuid.UUID) error {
	f.tr.add("inventory.Confirm")
	f.confirmed++
	return f.confirmErr
}

func (f *fakeInventory) Release(context.Context, uuid.UUID, uuid.UUID) error {
	f.tr.add("inventory.Release")
	f.releases++
	return f.releaseErr
}

type fakeJournal struct {
	tr    *trace
	facts []store.StuckOrder
	err   error

	// TKT-285: the zero-total completion's two facts, with their own failure switches so a
	// case can fail one without the other.
	created, completed       []store.StuckOrder
	createdErr, completedErr error
}

func (f *fakeJournal) OrderCreated(_ context.Context, s store.StuckOrder) error {
	f.tr.add("journal.OrderCreated")
	if f.createdErr != nil {
		return f.createdErr
	}
	f.created = append(f.created, s)
	return nil
}

func (f *fakeJournal) OrderCompleted(_ context.Context, s store.StuckOrder) error {
	f.tr.add("journal.OrderCompleted")
	if f.completedErr != nil {
		return f.completedErr
	}
	f.completed = append(f.completed, s)
	return nil
}

func (f *fakeJournal) OrderFailed(_ context.Context, s store.StuckOrder) error {
	f.tr.add("journal.OrderFailed")
	if f.err != nil {
		return f.err
	}
	f.facts = append(f.facts, s)
	return nil
}

type fakeCompleter struct {
	tr         *trace
	completed  []store.StuckOrder
	err        error
	onComplete func() // fires after the first completion; used to cancel mid-batch
}

func (f *fakeCompleter) Complete(_ context.Context, s store.StuckOrder) error {
	f.tr.add("completer.Complete")
	if f.onComplete != nil {
		f.onComplete()
	}
	if f.err != nil {
		return f.err
	}
	f.completed = append(f.completed, s)
	return nil
}

type ports struct {
	store     *fakeStore
	payments  *fakePayments
	inventory *fakeInventory
	journal   *fakeJournal
	completer *fakeCompleter
	trace     *trace
}

// trace is one ordered log across every port. Per-port counters cannot express
// "recorded the outcome BEFORE releasing", and that ordering is the whole reason the
// release is restartable — so it needs an assertion that can actually see order.
type trace struct {
	steps []string
}

func (t *trace) add(step string) { t.steps = append(t.steps, step) }

// externalCalls counts the trace steps that leave the process — the calls
// MaxCallsPerOrder budgets and LeaseFor must outlast. Store writes are local.
func (t *trace) externalCalls() int {
	var n int
	for _, s := range t.steps {
		if strings.HasPrefix(s, "payments.") || strings.HasPrefix(s, "inventory.") || strings.HasPrefix(s, "journal.") {
			n++
		}
	}
	return n
}

func (t *trace) indexOf(step string) int {
	for i, s := range t.steps {
		if s == step {
			return i
		}
	}
	return -1
}

// mustPrecede fails unless both steps happened, in this order.
func (t *trace) mustPrecede(tb testing.TB, first, second string) {
	tb.Helper()
	i, j := t.indexOf(first), t.indexOf(second)
	if i < 0 {
		tb.Fatalf("%q never happened; trace=%v", first, t.steps)
	}
	if j < 0 {
		tb.Fatalf("%q never happened; trace=%v", second, t.steps)
	}
	if i > j {
		tb.Errorf("%q must precede %q; trace=%v", first, second, t.steps)
	}
}

func stuck(status string) store.StuckOrder {
	return store.StuckOrder{
		OrderID: uuid.New(), ReservationID: uuid.New(), OrganizerID: uuid.New(),
		HoldID: uuid.New(), BuyerID: uuid.New(), SlotID: uuid.New(), TicketTypeID: uuid.New(),
		Quantity: 2, Amount: 5000, Currency: "CAD", Status: status,
		IdempotencyKey: "key-" + uuid.NewString(), ClaimID: uuid.New(),
	}
}

// run drives exactly one pass over the given orders and returns the ports for assertion.
func run(t *testing.T, orders []store.StuckOrder, tune func(*ports)) (*ports, int) {
	t.Helper()
	p, resolved, _ := runLogged(t, orders, tune)
	return p, resolved
}

// runLogged is run with the runner's log captured as text. The handler is at DEBUG so no
// record is filtered out. The capture is returned because the release-outcome tests assert
// which messages were written, and an absence assertion means nothing unless the logger
// demonstrably wrote something.
func runLogged(t *testing.T, orders []store.StuckOrder, tune func(*ports)) (*ports, int, string) {
	t.Helper()
	tr := &trace{}
	p := &ports{
		store:     &fakeStore{tr: tr, claim: orders},
		payments:  &fakePayments{tr: tr},
		inventory: &fakeInventory{tr: tr},
		journal:   &fakeJournal{tr: tr},
		completer: &fakeCompleter{tr: tr},
		trace:     tr,
	}
	if tune != nil {
		tune(p)
	}
	lease, err := LeaseFor(8, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var captured strings.Builder
	r, err := New(p.store, p.payments, p.inventory, p.journal, p.completer,
		time.Minute, 8, lease, slog.New(slog.NewTextHandler(&captured, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	resolved := r.RunOnce(context.Background())
	return p, resolved, captured.String()
}

// logLine is one record of the runner's text log, reduced to what these tests assert: the
// level, the message, and the whole line for attribute checks such as the order id.
type logLine struct {
	level, msg, raw string
}

var logLinePattern = regexp.MustCompile(`level=(\S+) msg="([^"]*)"`)

// parseLog reads a text-handler capture, one record per line. A line that does not parse fails
// the test: silently skipping it would make every absence assertion weaker than it reads.
func parseLog(t testing.TB, out string) []logLine {
	t.Helper()
	var lines []logLine
	for _, raw := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if raw == "" {
			continue
		}
		m := logLinePattern.FindStringSubmatch(raw)
		if m == nil {
			t.Fatalf("log line does not parse as a text record: %q", raw)
		}
		lines = append(lines, logLine{level: m[1], msg: m[2], raw: raw})
	}
	return lines
}

// loggedAs returns the records with this level and message.
func loggedAs(lines []logLine, level, msg string) []logLine {
	var out []logLine
	for _, l := range lines {
		if l.level == level && l.msg == msg {
			out = append(out, l)
		}
	}
	return out
}

// A lease must cover every sequential call in its batch. The claim token fences the
// database write, but it cannot stop a second claimant from repeating an outbound call.
func TestLeaseOutlastsTheBatchsWorstCaseIO(t *testing.T) {
	for _, tc := range []struct {
		batch   int
		timeout time.Duration
	}{{1, 10 * time.Second}, {16, 10 * time.Second}, {64, 30 * time.Second}} {
		worst := time.Duration(tc.batch) * MaxCallsPerOrder * tc.timeout
		got, err := LeaseFor(tc.batch, tc.timeout)
		if err != nil {
			t.Fatal(err)
		}
		if got <= worst {
			t.Errorf("LeaseFor(%d, %s) = %s, which does not outlast the worst-case pass of %s",
				tc.batch, tc.timeout, got, worst)
		}
	}
}

// COS6: MaxCallsPerOrder is pinned by ENUMERATING the longest external-call chain, not
// by referencing the constant back at itself. The TKT-115 worst case is the compensation
// re-derivation chain: operation lookup → PSP status → first compensation refused with
// 409 → status re-derivation → correct compensation (or release) → order.failed journal
// submission = 6 calls. LeaseFor derives from the same constant, so the two grow
// together by construction — this test exists so a future shortening of the constant
// fails loudly against the enumerated chain (ADR-032 §Consequences).
func TestMaxCallsPerOrderCoversTheLongestChain(t *testing.T) {
	longestChain := []string{
		"payments.LookupOperation",
		"payments.Status",
		"payments.Refund (409 wrong compensation)",
		"payments.Status (re-derivation)",
		"payments.Void or inventory.Release",
		"journal.OrderFailed",
	}
	if MaxCallsPerOrder < len(longestChain) {
		t.Fatalf("MaxCallsPerOrder = %d cannot cover the %d-call chain %v",
			MaxCallsPerOrder, len(longestChain), longestChain)
	}
}

// Zero/negative sizing inputs use this domain's one-item and 10-second defaults.
func TestLeaseForRejectsDegenerateInputs(t *testing.T) {
	got, err := LeaseFor(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got < time.Minute {
		t.Errorf("LeaseFor(0,0) = %s, want at least the 60s margin", got)
	}
	got, err = LeaseFor(-5, -1)
	if err != nil {
		t.Fatal(err)
	}
	if got < time.Minute {
		t.Errorf("LeaseFor(-5,-1) = %s, want at least the 60s margin", got)
	}
}

func TestNewRequiresAValidatedLease(t *testing.T) {
	for _, lease := range []time.Duration{0, -time.Second} {
		if _, err := New(nil, nil, nil, nil, nil, time.Minute, 1, lease, nil); err == nil {
			t.Fatalf("New() accepted lease %s", lease)
		}
	}
}

// Shutdown mid-batch must hand back the claims it never drove. The whole batch is
// leased up front, so walking away parks every undriven order behind the full lease —
// with the default batch that is nine minutes of nothing happening to orders whose seats
// are already leaking. The lease is there to survive a crash, not to be the price of an
// orderly restart.
func TestShutdownHandsBackUndrivenClaims(t *testing.T) {
	orders := []store.StuckOrder{
		stuck("confirmation_pending"), stuck("confirmation_pending"), stuck("confirmation_pending"),
	}
	tr := &trace{}
	p := &ports{
		store: &fakeStore{tr: tr, claim: orders}, payments: &fakePayments{tr: tr},
		inventory: &fakeInventory{tr: tr}, journal: &fakeJournal{tr: tr},
		completer: &fakeCompleter{tr: tr}, trace: tr,
	}

	// Cancel as soon as the first order is driven: the remaining two are claimed but
	// undriven, which is exactly the shutdown case.
	ctx, cancel := context.WithCancel(context.Background())
	p.completer.onComplete = cancel

	lease, err := LeaseFor(8, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(p.store, p.payments, p.inventory, p.journal, p.completer,
		time.Minute, 8, lease, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	resolved := r.RunOnce(ctx)

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1 (cancelled after the first order)", resolved)
	}
	if len(p.store.abandoned) != 2 {
		t.Fatalf("handed back %d undriven claims, want 2; abandoned=%v", len(p.store.abandoned), p.store.abandoned)
	}
	// The exact claims that were never driven, not just any two: each undriven order, with the
	// claim it was leased under. An order id alone would miss a hand-back of the wrong claim.
	for i, want := range []store.StuckOrder{orders[1], orders[2]} {
		if got := p.store.abandoned[i]; got.orderID != want.OrderID || got.claimID != want.ClaimID {
			t.Errorf("abandoned[%d] = order %s claim %s, want order %s claim %s",
				i, got.orderID, got.claimID, want.OrderID, want.ClaimID)
		}
	}
	// The driven order completed: its claim is cleared, not abandoned.
	for _, got := range p.store.abandoned {
		if got.orderID == orders[0].OrderID {
			t.Error("handed back the claim of an order that was fully driven")
		}
	}
}

// TKT-322. ReleaseStuckOrder reports whether its own UPDATE parked the row, and fail() decides
// from that report. The cases below separate the release's answer from the snapshot's count,
// which is the pair of readings that used to be indistinguishable.

// COS2. A release that finds its claim superseded means the row belongs to a successor. The
// runner says so once, at INFO, and stops: no parking line, no failed-release ERROR and no
// retry WARN. The order sits at the boundary, where a count-based runner would park it.
func TestSupersededReleaseLogsOnceAndNeverParks(t *testing.T) {
	order := stuck("created")
	order.Attempts = store.MaxRecoveryAttempts - 1
	p, resolved, out := runLogged(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.err = errors.New("psp unreachable")
		p.store.releaseErr = fmt.Errorf("release: %w", store.ErrRecoveryConflict)
	})
	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if len(p.store.releases) != 1 {
		t.Fatalf("ReleaseStuckOrder calls = %d, want 1", len(p.store.releases))
	}
	if c := p.store.releases[0]; c.orderID != order.OrderID || c.claimID != order.ClaimID {
		t.Fatalf("released order %s claim %s, want order %s claim %s", c.orderID, c.claimID, order.OrderID, order.ClaimID)
	}
	lines := parseLog(t, out)
	if len(lines) == 0 {
		t.Fatal("the runner logged nothing; the record count below would pass vacuously")
	}
	superseded := loggedAs(lines, "INFO", "recovery claim superseded")
	if len(superseded) != 1 || !strings.Contains(superseded[0].raw, order.OrderID.String()) {
		t.Fatalf("want exactly one INFO superseded record naming order %s; logged %v", order.OrderID, lines)
	}
	if len(lines) != 1 {
		t.Fatalf("logged %d records, want only the superseded one: %v", len(lines), lines)
	}
}

// COS3. An ordinary write error is a failed release, not a decision about parking. It is logged
// as the failed release it is and goes no further, even when the release also reports parked:
// the error takes precedence over the bool.
func TestReleaseWriteErrorIsALogFailureNeverAParking(t *testing.T) {
	order := stuck("created")
	order.Attempts = store.MaxRecoveryAttempts - 1
	_, _, out := runLogged(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.err = errors.New("psp unreachable")
		p.store.releaseErr = errors.New("connection reset by peer")
		p.store.releaseParked = true
	})
	lines := parseLog(t, out)
	if len(lines) == 0 {
		t.Fatal("the runner logged nothing; the record count below would pass vacuously")
	}
	failed := loggedAs(lines, "ERROR", "release stuck order")
	if len(failed) != 1 || !strings.Contains(failed[0].raw, "connection reset by peer") {
		t.Fatalf("want one ERROR release record carrying the write error; logged %v", lines)
	}
	if len(lines) != 1 {
		t.Fatalf("logged %d records, want only the release failure: %v", len(lines), lines)
	}
}

// COS4. Whether the runner logs a parking is the release's answer, not the snapshot's
// arithmetic. The rows separate the two readings: a low snapshot released as parked must park,
// and a boundary snapshot released as not parked must retry.
func TestParkingIsDecidedByTheReleaseNotTheSnapshot(t *testing.T) {
	const parkedMsg = "stuck order parked after exhausting recovery attempts"
	boundary := store.MaxRecoveryAttempts - 1
	for _, tc := range []struct {
		name     string
		attempts int
		parked   bool
		level    string
		msg      string
	}{
		{"boundary snapshot, released as parked", boundary, true, "ERROR", parkedMsg},
		{"low snapshot, released as parked", 0, true, "ERROR", parkedMsg},
		{"boundary snapshot, released as not parked", boundary, false, "WARN", "re-drive stuck order"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := stuck("created")
			order.Attempts = tc.attempts
			_, _, out := runLogged(t, []store.StuckOrder{order}, func(p *ports) {
				p.payments.err = errors.New("psp unreachable")
				p.store.releaseParked = tc.parked
			})
			lines := parseLog(t, out)
			if len(lines) != 1 {
				t.Fatalf("logged %d records, want exactly one: %v", len(lines), lines)
			}
			if got := lines[0]; got.level != tc.level || got.msg != tc.msg || !strings.Contains(got.raw, order.OrderID.String()) {
				t.Fatalf("logged %s %q, want %s %q for order %s", got.level, got.msg, tc.level, tc.msg, order.OrderID)
			}
		})
	}
}

// COS6. A drive that fails because shutdown cancelled it must still release its claim. The
// release gets a context that is live and bounded to five seconds, not the cancelled one the
// drive ran under, and the one call carries the order, claim and cause it was given.
func TestReleaseAfterShutdownRunsOnAFreshBoundedContext(t *testing.T) {
	order := stuck("confirmation_pending")
	st := &fakeStore{tr: &trace{}}
	r, err := New(st, nil, nil, nil, nil, time.Minute, 1, time.Second,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("drive interrupted by shutdown")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	r.fail(cancelled, order, cause)

	if len(st.releases) != 1 {
		t.Fatalf("ReleaseStuckOrder calls = %d, want 1", len(st.releases))
	}
	c := st.releases[0]
	if c.orderID != order.OrderID || c.claimID != order.ClaimID || !errors.Is(c.cause, cause) {
		t.Fatalf("released order %s claim %s cause %v; want order %s claim %s cause %v",
			c.orderID, c.claimID, c.cause, order.OrderID, order.ClaimID, cause)
	}
	if !c.ctx.boundedFiveSeconds() {
		t.Fatalf("release context = %+v; want live, with a deadline at most five seconds away: "+
			"a cancelled context leaves the claim leased for the full lease", c.ctx)
	}
}

// Caller compatibility. A superseded claim is one failed hand-back among several: the shared
// loop must keep going, count only the claims it really returned, and give every call a live
// five-second context. This pins behaviour the release change must not disturb, so it passes
// before and after the change. Its mutations are the regressions it exists to catch.
func TestShutdownHandsBackASupersededClaimAndContinues(t *testing.T) {
	orders := []store.StuckOrder{
		stuck("confirmation_pending"), stuck("confirmation_pending"), stuck("confirmation_pending"),
	}
	tr := &trace{}
	p := &ports{
		store: &fakeStore{tr: tr, claim: orders}, payments: &fakePayments{tr: tr},
		inventory: &fakeInventory{tr: tr}, journal: &fakeJournal{tr: tr},
		completer: &fakeCompleter{tr: tr}, trace: tr,
	}
	// Cancel as soon as the first order is driven, so the other two are claimed but undriven.
	ctx, cancel := context.WithCancel(context.Background())
	p.completer.onComplete = cancel
	// The first undriven claim is found superseded when it is handed back.
	p.store.abandonErrs = map[uuid.UUID]error{
		orders[1].ClaimID: fmt.Errorf("abandon: %w", store.ErrRecoveryConflict),
	}

	var captured strings.Builder
	lease, err := LeaseFor(8, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(p.store, p.payments, p.inventory, p.journal, p.completer, time.Minute, 8, lease,
		slog.New(slog.NewTextHandler(&captured, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	resolved := r.RunOnce(ctx)

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1 (cancelled after the first order)", resolved)
	}
	if len(p.store.abandoned) != 2 {
		t.Fatalf("hand-back calls = %d, want 2: a superseded claim must not stop the loop", len(p.store.abandoned))
	}
	// Each undriven order is handed back under its own claim. The conflict is scripted for the
	// first undriven claim, so a hand-back that passed any other claim would miss it.
	for i, want := range []store.StuckOrder{orders[1], orders[2]} {
		if got := p.store.abandoned[i]; got.orderID != want.OrderID || got.claimID != want.ClaimID {
			t.Errorf("hand-back %d = order %s claim %s, want order %s claim %s",
				i, got.orderID, got.claimID, want.OrderID, want.ClaimID)
		}
	}
	for i, got := range p.store.abandoned {
		if !got.ctx.boundedFiveSeconds() {
			t.Errorf("hand-back %d context = %+v, want live with a deadline at most five seconds away", i, got.ctx)
		}
	}
	lines := parseLog(t, captured.String())
	if len(lines) == 0 {
		t.Fatal("the runner logged nothing")
	}
	if n := len(loggedAs(lines, "WARN", "abandon undriven recovery claim")); n != 1 {
		t.Errorf("hand-back WARN records = %d, want 1 for the superseded claim", n)
	}
	summary := loggedAs(lines, "INFO", "released undriven recovery claims on shutdown")
	if len(summary) != 1 || !strings.Contains(summary[0].raw, "released=1 of=2") {
		t.Fatalf("shutdown summary = %v, want one INFO record with released=1 of=2", summary)
	}
}

// Row: confirmation_pending — capture returned 200, money is KNOWN captured.
func TestConfirmationPendingConfirmsAndCompletes(t *testing.T) {
	order := stuck("confirmation_pending")
	p, resolved := run(t, []store.StuckOrder{order}, nil)

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	// The evidence is already in hand. Asking payments would be a pointless round trip
	// against a question already answered — and the ADR calls that lookup out as "No".
	if p.payments.calls != 0 {
		t.Errorf("payments lookup called %d times; known-captured needs no lookup", p.payments.calls)
	}
	if p.inventory.confirmed != 1 {
		t.Errorf("confirmed = %d, want 1", p.inventory.confirmed)
	}
	if len(p.completer.completed) != 1 {
		t.Fatalf("completed %d orders, want 1", len(p.completer.completed))
	}
	if p.completer.completed[0].OrderID != order.OrderID {
		t.Errorf("completed the wrong order")
	}
	if p.store.cleared != 1 {
		t.Errorf("recovery claim cleared %d times, want 1", p.store.cleared)
	}
	if len(p.store.released) != 0 || len(p.store.parked) != 0 {
		t.Errorf("captured order must not be released or parked: released=%v parked=%v",
			p.store.released, p.store.parked)
	}
	// The seat is secured first, then the journal has order.completed, then the order is complete.
	// The claim is released last: clearing it first would drop the lease on an order that still
	// owes its completion.
	assertTrace(t, p, "inventory.Confirm", "journal.OrderCompleted", "completer.Complete", "store.ClearRecoveryClaim")
	if len(p.journal.completed) != 1 || p.journal.completed[0] != order {
		t.Errorf("order.completed facts = %v, want one for this order", p.journal.completed)
	}
}

// A paid order is not complete while the journal does not have its fact. The next pass confirms
// again and sends the same fact.
func TestAPaidOrderWaitsForItsCompletionFact(t *testing.T) {
	refused := errors.New("journal refused")
	p, resolved := run(t, []store.StuckOrder{stuck("confirmation_pending")}, func(p *ports) {
		p.journal.completedErr = refused
	})
	assertTrace(t, p, "inventory.Confirm", "journal.OrderCompleted", "store.ReleaseStuckOrder")
	if resolved != 0 || !errors.Is(p.store.failed[0], refused) {
		t.Errorf("resolved = %d, cause = %v, want 0 and the journal error", resolved, p.store.failed)
	}
}

// While Payments is down, a pass claims nothing, so an outage of any length charges no attempt and
// parks no order (ADR-016, amendment of 2026-12-29).
func TestAPassClaimsNothingWhilePaymentsIsDown(t *testing.T) {
	p, resolved, logs := runLogged(t, []store.StuckOrder{stuck("confirmation_pending")}, func(p *ports) {
		p.payments.ready = errors.New("payments readiness: HTTP 503")
	})
	assertTrace(t, p)
	if resolved != 0 || p.store.claims != 0 {
		t.Errorf("resolved = %d, claims = %d, want 0 and 0", resolved, p.store.claims)
	}
	if lines := loggedAs(parseLog(t, logs), "WARN", "recovery pass skipped: payments is not ready"); len(lines) != 1 || !strings.Contains(lines[0].raw, "HTTP 503") {
		t.Errorf("log = %q, want one WARN with the cause", logs)
	}
}

// Row: confirmation_pending + confirm terminally impossible — captured money, no seat.
// Since TKT-115 the runner refunds in the SAME pass: queue for compensation (keeping
// the claim), re-derive from PSP status, refund, and only after payments' 200 mark the
// order refunded. Payments appends payment.refunded; commerce never touches the journal
// beyond its own order.failed.
func TestCapturedOrderWithGoneClaimIsRefundedSamePass(t *testing.T) {
	order := stuck("confirmation_pending")
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.inventory.confirmErr = ErrClaimGone
		p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
			AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
		p.payments.refundResult = CompensationResult{Status: "refunded"}
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	if len(p.store.queued) != 1 {
		t.Fatalf("queued %d orders for compensation, want 1", len(p.store.queued))
	}
	if p.payments.statusCalls != 1 {
		t.Fatalf("status calls = %d, want 1: the compensation kind is re-derived from evidence", p.payments.statusCalls)
	}
	if p.payments.refundCalls != 1 {
		t.Fatalf("refund calls = %d, want 1", p.payments.refundCalls)
	}
	if len(p.store.refunded) != 1 || p.store.refunded[0].OrderID != order.OrderID {
		t.Fatalf("MarkRefunded = %v, want exactly this order", p.store.refunded)
	}
	if len(p.journal.facts) != 1 {
		t.Errorf("journalled %d order.failed facts, want 1", len(p.journal.facts))
	}
	if len(p.completer.completed) != 0 {
		t.Error("must not complete an order whose claim is gone")
	}
	if len(p.store.parked) != 0 {
		t.Error("a refundable order must be refunded, not parked")
	}
	if len(p.store.outcomes) != 0 {
		t.Errorf("recorded outcomes %v; refunded money is NOT a no-side-effect outcome (ADR-032)", p.store.outcomes)
	}
	// F4 (plan-final): only a payments refund success may precede MarkRefunded, and the
	// order.failed fact must be durable before the terminal transition.
	p.trace.mustPrecede(t, "payments.Status", "payments.Refund")
	p.trace.mustPrecede(t, "payments.Refund", "store.MarkRefunded")
	p.trace.mustPrecede(t, "journal.OrderFailed", "store.MarkRefunded")
	// The EXECUTED chain must fit the budget the lease is derived from (ai-review B6:
	// the enumerating test alone is a hand-maintained list; this counts the real trace).
	if calls := p.trace.externalCalls(); calls > MaxCallsPerOrder {
		t.Fatalf("refund chain made %d external calls, exceeding MaxCallsPerOrder=%d — the lease no longer covers its own pass", calls, MaxCallsPerOrder)
	}
}

// Refund 502: the compensation stays bound in payments and the order stays claimable —
// never terminal, never parked, and above all never marked refunded (COS2).
func TestRefundProviderUnresolvedRetriesLater(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("reconciliation_required")}, func(p *ports) {
		p.payments.found = true
		p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
			AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
		p.payments.refundErr = ErrProviderUnresolved
	})

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0 (retry later)", resolved)
	}
	if len(p.store.failed) != 1 {
		t.Fatalf("ReleaseStuckOrder calls = %d, want 1 (backoff)", len(p.store.failed))
	}
	if len(p.store.refunded) != 0 {
		t.Fatal("a 502 must never mark the order refunded")
	}
	if len(p.store.parked) != 0 {
		t.Fatal("a recoverable 502 must not park")
	}
	if len(p.store.outcomes) != 0 || p.inventory.releases != 0 {
		t.Fatal("an unresolved compensation proves nothing; no outcome, no release")
	}
}

func TestTerminalRefundParksOnFirstAnswer(t *testing.T) {
	order := stuck("reconciliation_required")
	refusal := &ProviderRefundFailedError{ProviderRef: "re_terminal"}
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.found = true
		p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
			AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
		p.payments.refundErr = refusal
	})

	if resolved != 1 || p.payments.refundCalls != 1 {
		t.Fatalf("resolved=%d refund calls=%d, want one terminal decision", resolved, p.payments.refundCalls)
	}
	want := "provider_refund_failed: provider refused the refund (re_terminal); manual reconciliation required"
	if len(p.store.parked) != 1 || p.store.parked[0] != want {
		t.Fatalf("parked=%v, want [%q]", p.store.parked, want)
	}
	if len(p.store.failed) != 0 || p.inventory.releases != 0 || len(p.journal.facts) != 0 || len(p.store.refunded) != 0 {
		t.Fatalf("terminal refusal took another action: failed=%v releases=%d facts=%v refunded=%v",
			p.store.failed, p.inventory.releases, p.journal.facts, p.store.refunded)
	}
}

// TestRunnerReparksAnUnparkedTerminalRefundInOnePass in the store smoke suite is the
// connected COS4 proof: runner, real store, unpark, and re-park on one order. This unit
// test only proves the runner's park decision is independent of attempt history.
func TestTerminalRefundParksRegardlessOfAttemptHistory(t *testing.T) {
	tests := []struct {
		name     string
		attempts int
	}{
		{name: "unparked", attempts: 0},
		{name: "prior attempt", attempts: 1},
		{name: "one before exhaustion", attempts: store.MaxRecoveryAttempts - 1},
	}

	wantReason := "provider_refund_failed: provider refused the refund (re_terminal); manual reconciliation required"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			order := stuck("reconciliation_required")
			order.Attempts = tt.attempts
			p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
				p.payments.found = true
				p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
					AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
				p.payments.refundErr = &ProviderRefundFailedError{ProviderRef: "re_terminal"}
			})

			if resolved != 1 || p.payments.refundCalls != 1 {
				t.Fatalf("resolved=%d refund calls=%d, want one terminal decision and one refund", resolved, p.payments.refundCalls)
			}
			if len(p.store.parked) != 1 || p.store.parked[0] != wantReason {
				t.Fatalf("parked=%v, want [%q]", p.store.parked, wantReason)
			}
			if len(p.store.failed) != 0 {
				t.Fatalf("ReleaseStuckOrder calls=%d, want 0", len(p.store.failed))
			}
			if p.inventory.releases != 0 || len(p.journal.facts) != 0 || len(p.store.refunded) != 0 {
				t.Fatalf("terminal refusal took another action: releases=%d facts=%v refunded=%v",
					p.inventory.releases, p.journal.facts, p.store.refunded)
			}
		})
	}
}

// Refund 409 = wrong compensation for the current evidence: re-derive next pass (the
// evidence moved between status and refund), never success, never a terminal park.
func TestRefundWrongCompensationReDerivesNextPass(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("reconciliation_required")}, func(p *ports) {
		p.payments.found = true
		p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
			AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
		p.payments.refundErr = ErrWrongCompensation
	})

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if len(p.store.failed) != 1 {
		t.Fatalf("ReleaseStuckOrder calls = %d, want 1", len(p.store.failed))
	}
	if len(p.store.refunded) != 0 || len(p.store.parked) != 0 {
		t.Fatal("a 409 is neither success nor a terminal park — the next pass re-derives")
	}
}

// F1 (plan-final): a captured operation with a ZERO captured amount has no refund basis, so a
// refund against it 409s forever. Recognize the shape and park in ONE pass, without burning the
// retry budget. A real row from before payments migration 0002 also has no owner, and the entry
// lookup refuses it before this guard (TKT-586).
func TestAnOwnedOperationWithoutACaptureAmountParksInOnePass(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("reconciliation_required")}, func(p *ports) {
		p.payments.found = true
		p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
			AuthorizedAmount: 0, CapturedAmount: 0, Currency: "EUR"}
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1 (parking is the decision)", resolved)
	}
	if p.payments.refundCalls != 0 {
		t.Fatal("a zero-evidence operation must not be refunded — the basis would be 0")
	}
	if len(p.store.parked) != 1 || !strings.Contains(p.store.parked[0], "predates durable provider evidence") {
		t.Fatalf("parked = %v, want the self-describing pre-0002 reason", p.store.parked)
	}
}

// A reconciliation_required order whose evidence is captured money is refunded (COS2).
func TestReconciliationRequiredRefundsCapturedMoney(t *testing.T) {
	order := stuck("reconciliation_required")
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.found = true
		p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
			AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
		p.payments.refundResult = CompensationResult{Status: "refunded"}
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	if p.payments.refundCalls != 1 || len(p.store.refunded) != 1 {
		t.Fatalf("refund calls = %d, refunded = %v; want the refund driven to MarkRefunded",
			p.payments.refundCalls, p.store.refunded)
	}
	p.trace.mustPrecede(t, "payments.Refund", "store.MarkRefunded")
	// Lookup, status, refund, release, fact. A second lookup would not fit MaxCallsPerOrder on
	// the longest chain.
	if calls := p.trace.externalCalls(); calls != 5 {
		t.Errorf("external calls = %d, want 5; trace=%v", calls, p.trace.steps)
	}
}

// The negative twin of the test above, and the intersection ADR-016's TKT-262 amendment
// records: the same reconciliation_required row, the same captured evidence, the same
// successful refund — but inventory refuses the release because the claim is CONFIRMED.
// The refund is already irreversible by then, which is the deliberate ordering (money
// back to the buyer beats money stranded), so the guarantee is about what commerce
// RECORDS, not about the two external effects: the pass must end in exactly one state,
// parked for a human, and never in a second one that contradicts it.
//
// The exact reason string is load-bearing, not decoration. resolveReconciliation parks
// this population twice for different causes — a capture without an amount parks with
// "predates durable provider evidence" BEFORE any refund is attempted — so a fixture
// that never reaches finishRefunded would still produce len(parked) == 1 and pass a
// count-only assertion while proving nothing about this branch.
func TestReconciliationRequiredRefundAgainstConfirmedClaimIsParkedOnly(t *testing.T) {
	order := stuck("reconciliation_required")
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.found = true
		p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
			AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
		p.payments.refundResult = CompensationResult{Status: "refunded"}
		p.inventory.releaseErr = ErrClaimNotReleasable
	})

	// Parking is the resolution: `confirmed` is terminal, so no later pass can improve
	// on it. Deleting the ErrClaimNotReleasable branch in finishRefunded turns this into
	// a returned error, which RunOnce counts as a failure — resolved drops to 0.
	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1 (parking is a terminal decision)", resolved)
	}
	// A resolution, not a retry: re-queueing this order would spend its recovery budget
	// on a state that cannot change.
	if len(p.store.failed) != 0 {
		t.Errorf("re-queued the order %d times; a parked order must not stay claimable", len(p.store.failed))
	}
	if p.payments.refundCalls != 1 {
		t.Fatalf("refund calls = %d, want 1: the fixture must actually reach the refund", p.payments.refundCalls)
	}
	if len(p.store.parked) != 1 ||
		p.store.parked[0] != "refunded money against a confirmed claim; manual reconciliation required" {
		t.Fatalf("parked = %v, want exactly the confirmed-claim reconciliation reason", p.store.parked)
	}

	// The three records that must NOT exist. Each is a state that would contradict the
	// park: "refunded" and "released" are terminal transitions this order never earned,
	// and an order.failed fact would attach a failed order to a seat inventory sold.
	if len(p.store.refunded) != 0 {
		t.Errorf("MarkRefunded = %v; an order parked for reconciliation is not refunded", p.store.refunded)
	}
	if len(p.store.released) != 0 {
		t.Errorf("MarkReleased = %v; inventory refused the release", p.store.released)
	}
	if len(p.journal.facts) != 0 {
		t.Error("must not journal order.failed against a confirmed claim")
	}

	// The refusal must be OBSERVED, not predicted (ADR-062 §2): the runner learns the
	// claim is confirmed by attempting the release, which means the attempt happened.
	p.trace.mustPrecede(t, "payments.Refund", "inventory.Release")
	p.trace.mustPrecede(t, "inventory.Release", "store.ParkForReconciliation")
}

// Row: created + no operation — payments never bound a charge, so no side effect exists.
func TestCreatedWithNoOperationIsNotAttemptedThenReleased(t *testing.T) {
	order := stuck("created")
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.found = false
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	if p.payments.calls != 1 {
		t.Fatalf("payments lookup called %d times, want 1: `created` is ambiguous and must be resolved", p.payments.calls)
	}
	// `not_attempted`, never `timeout`: nothing timed out. Overloading a PSP answer to
	// mean "we never called it" makes the audit column lie to whoever reads it next.
	if len(p.store.outcomes) != 1 || p.store.outcomes[0] != "not_attempted" {
		t.Fatalf("outcomes = %v, want exactly [not_attempted]", p.store.outcomes)
	}
	if p.inventory.releases != 1 {
		t.Errorf("releases = %d, want 1", p.inventory.releases)
	}
	if len(p.journal.facts) != 1 {
		t.Errorf("journalled %d order.failed facts, want 1", len(p.journal.facts))
	}
	if len(p.store.released) != 1 {
		t.Fatalf("marked released %d times, want 1", len(p.store.released))
	}
	// The outcome must reach MarkReleased: it is what makes the release restartable,
	// and it is what the terminal status is derived from.
	if p.store.released[0].TerminalOutcome != "not_attempted" {
		t.Errorf("MarkReleased got TerminalOutcome %q, want not_attempted",
			p.store.released[0].TerminalOutcome)
	}
	if len(p.completer.completed) != 0 {
		t.Error("must not complete an order that never charged")
	}
	// Evidence, then answer, then act: the lookup must precede the recorded outcome, and
	// the outcome must be durable before the seat is released.
	p.trace.mustPrecede(t, "payments.LookupOperation", "store.RecordTerminalOutcome")
	p.trace.mustPrecede(t, "store.RecordTerminalOutcome", "inventory.Release")
	p.trace.mustPrecede(t, "journal.OrderFailed", "store.MarkReleased")
}

// Row: created + payments resolved `captured` — crashed before persisting the state.
func TestCreatedResolvedCapturedConfirmsAndCompletes(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("created")}, func(p *ports) {
		p.payments.found = true
		p.payments.op = Operation{Resolved: true, Status: "captured"}
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	if p.inventory.confirmed != 1 {
		t.Errorf("confirmed = %d, want 1", p.inventory.confirmed)
	}
	if len(p.completer.completed) != 1 {
		t.Errorf("completed %d orders, want 1: captured money must buy the seat", len(p.completer.completed))
	}
	// The money is captured, so no terminal-failure outcome may be recorded and the
	// claim must not be released.
	if len(p.store.outcomes) != 0 {
		t.Errorf("recorded outcomes %v for a captured order", p.store.outcomes)
	}
	if p.inventory.releases != 0 {
		t.Error("must not release the claim of a captured order")
	}
}

// Row: created + payments resolved `declined`/`timeout`/`invalid_instrument` — a durable answer
// proving no side effect.
func TestCreatedResolvedTerminalFailureRecordsOutcomeThenReleases(t *testing.T) {
	for _, status := range []string{"declined", "timeout", "invalid_instrument"} {
		t.Run(status, func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck("created")}, func(p *ports) {
				p.payments.found = true
				p.payments.op = Operation{Resolved: true, Status: status}
			})

			if resolved != 1 {
				t.Fatalf("resolved = %d, want 1", resolved)
			}
			// The recorded outcome is the PSP's own answer, not a substitute for it.
			if len(p.store.outcomes) != 1 || p.store.outcomes[0] != status {
				t.Fatalf("outcomes = %v, want exactly [%s]", p.store.outcomes, status)
			}
			if p.inventory.releases != 1 {
				t.Errorf("releases = %d, want 1", p.inventory.releases)
			}
			if len(p.store.released) != 1 || p.store.released[0].TerminalOutcome != status {
				t.Errorf("MarkReleased outcome = %v, want %s", p.store.released, status)
			}
			if len(p.completer.completed) != 0 {
				t.Error("must not complete a declined/timed-out order")
			}
			// The ordering IS the invariant: the outcome must be durable before the
			// release is attempted, or a crash mid-release leaves no evidence the answer
			// was ever known and the release is not restartable. Per-port counters cannot
			// see this — they pass just as well with the order reversed.
			p.trace.mustPrecede(t, "store.RecordTerminalOutcome", "inventory.Release")
			p.trace.mustPrecede(t, "inventory.Release", "journal.OrderFailed")
			p.trace.mustPrecede(t, "journal.OrderFailed", "store.MarkReleased")
		})
	}
}

// Rows: created/payment_unknown + operation bound but unresolved — resolved against
// real PSP status since TKT-115. The decision table below is ADR-032's: captured buys
// the seat; an exact decline, timeout or refused token records ITSELF (never blurred into
// no_side_effect — the audit column keeps them distinguishable, G1);
// authorized voids FIRST (an authorization is not terminal-no-side-effect); an already-
// voided hold records no_side_effect (P2-3: no synthetic payment.voided — commerce never
// initiated a compensation); refunded finishes as a refunded order; unknown retries.
func TestUnresolvedOperationStatusDecisionTable(t *testing.T) {
	for _, status := range []string{"created", "payment_unknown"} {
		t.Run(status+"/captured confirms and completes", func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
				p.payments.found = true
				p.payments.op = Operation{Resolved: false}
				p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
					AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
			})
			if resolved != 1 {
				t.Fatalf("resolved = %d, want 1", resolved)
			}
			if p.inventory.confirmed != 1 || len(p.completer.completed) != 1 {
				t.Fatal("captured money must buy the seat: confirm + complete")
			}
			if len(p.store.outcomes) != 0 || p.inventory.releases != 0 {
				t.Fatal("captured is not a terminal-failure outcome")
			}
			p.trace.mustPrecede(t, "payments.Status", "inventory.Confirm")
		})

		t.Run(status+"/authorized voids before releasing", func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
				p.payments.found = true
				p.payments.op = Operation{Resolved: false}
				p.payments.status = PSPStatus{Outcome: "authorized", Authorized: true,
					AuthorizedAmount: 5000, Currency: "CAD"}
				p.payments.voidResult = CompensationResult{Status: "voided"}
			})
			if resolved != 1 {
				t.Fatalf("resolved = %d, want 1", resolved)
			}
			if p.payments.voidCalls != 1 {
				t.Fatal("an authorized hold is NOT terminal-no-side-effect: it must be voided first")
			}
			if len(p.store.outcomes) != 1 || p.store.outcomes[0] != "no_side_effect" {
				t.Fatalf("outcomes = %v, want [no_side_effect]", p.store.outcomes)
			}
			// The void must be durable at the provider before the outcome is recorded,
			// and the outcome durable before the seat is released (ADR-016 ordering).
			p.trace.mustPrecede(t, "payments.Void", "store.RecordTerminalOutcome")
			p.trace.mustPrecede(t, "store.RecordTerminalOutcome", "inventory.Release")
			if calls := p.trace.externalCalls(); calls > MaxCallsPerOrder {
				t.Fatalf("void chain made %d external calls, exceeding MaxCallsPerOrder=%d", calls, MaxCallsPerOrder)
			}
		})

		for _, terminal := range []string{"declined", "timeout", "invalid_instrument"} {
			t.Run(status+"/"+terminal+" records the exact outcome", func(t *testing.T) {
				p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
					p.payments.found = true
					p.payments.op = Operation{Resolved: false}
					p.payments.status = PSPStatus{Outcome: terminal, TerminalNoSideEffect: true}
				})
				if resolved != 1 {
					t.Fatalf("resolved = %d, want 1", resolved)
				}
				if len(p.store.outcomes) != 1 || p.store.outcomes[0] != terminal {
					t.Fatalf("outcomes = %v, want [%s]: the provider's exact answer, never blurred", p.store.outcomes, terminal)
				}
				if p.payments.voidCalls != 0 || p.payments.refundCalls != 0 {
					t.Fatal("a terminal provider decision needs no compensation")
				}
				assertTrace(t, p, "payments.LookupOperation", "payments.Status", "store.RecordTerminalOutcome",
					"inventory.Release", "journal.OrderFailed", "store.MarkReleased")
			})
		}

		t.Run(status+"/voided records no_side_effect without compensating", func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
				p.payments.found = true
				p.payments.op = Operation{Resolved: false}
				p.payments.status = PSPStatus{Outcome: "voided", TerminalNoSideEffect: true}
			})
			if resolved != 1 {
				t.Fatalf("resolved = %d, want 1", resolved)
			}
			if len(p.store.outcomes) != 1 || p.store.outcomes[0] != "no_side_effect" {
				t.Fatalf("outcomes = %v, want [no_side_effect]", p.store.outcomes)
			}
			// P2-3: the hold was released without commerce's involvement. No journal fact
			// beyond order.failed is fabricated, and no compensation is driven.
			if p.payments.voidCalls != 0 || p.payments.refundCalls != 0 {
				t.Fatal("an externally-released hold needs no compensation call")
			}
			if len(p.journal.facts) != 1 {
				t.Errorf("journalled %d order.failed facts, want 1", len(p.journal.facts))
			}
		})

		t.Run(status+"/refunded finishes as a refunded order", func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
				p.payments.found = true
				p.payments.op = Operation{Resolved: false}
				p.payments.status = PSPStatus{Outcome: "refunded"}
			})
			if resolved != 1 {
				t.Fatalf("resolved = %d, want 1", resolved)
			}
			if len(p.store.refunded) != 1 {
				t.Fatalf("MarkRefunded calls = %d, want 1", len(p.store.refunded))
			}
			if len(p.store.outcomes) != 0 {
				t.Fatalf("outcomes = %v; refunded money moved and came back — never a no-side-effect outcome", p.store.outcomes)
			}
			if p.payments.refundCalls != 0 {
				t.Fatal("the refund already completed; driving another is a duplicate compensation")
			}
		})

		t.Run(status+"/unknown retries without acting", func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
				p.payments.found = true
				p.payments.op = Operation{Resolved: false}
				p.payments.status = PSPStatus{Outcome: "unknown"}
			})
			if resolved != 0 {
				t.Fatalf("resolved = %d, want 0 (retry later)", resolved)
			}
			if len(p.store.failed) != 1 {
				t.Fatalf("ReleaseStuckOrder calls = %d, want 1", len(p.store.failed))
			}
			if len(p.store.outcomes) != 0 || p.inventory.releases != 0 || len(p.store.parked) != 0 {
				t.Fatal("unknown proves nothing: no outcome, no release, no park")
			}
		})
	}
}

// COS3: the status-replay deadline. Past it, the runner parks BEFORE calling status —
// a replay would mint a second PaymentIntent — and a payments-side 409 (defense in
// depth) parks in one pass too, never burning the retry budget.
func TestExpiredReplayDeadlineParksWithoutCallingStatus(t *testing.T) {
	expired := time.Now().Add(-time.Hour)
	p, resolved := run(t, []store.StuckOrder{stuck("payment_unknown")}, func(p *ports) {
		p.payments.found = true
		p.payments.op = Operation{Resolved: false, OccurredAt: expired.Add(-24 * time.Hour), StatusReplayDeadlineAt: &expired}
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1 (parking is the decision)", resolved)
	}
	if p.payments.statusCalls != 0 {
		t.Fatal("an expired replay window must park BEFORE the status call — the call is the hazard")
	}
	if len(p.store.parked) != 1 || !strings.Contains(p.store.parked[0], "replay window expired") {
		t.Fatalf("parked = %v, want the self-describing expired-window reason", p.store.parked)
	}
	if len(p.store.outcomes) != 0 || p.inventory.releases != 0 {
		t.Fatal("expiry proves nothing about the money: no outcome, no release")
	}
}

func TestStatusReplayExpired409ParksInOnePass(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("payment_unknown")}, func(p *ports) {
		p.payments.found = true
		p.payments.op = Operation{Resolved: false}
		p.payments.statusErr = ErrReplayWindowExpired
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	if len(p.store.parked) != 1 || !strings.Contains(p.store.parked[0], "replay window expired") {
		t.Fatalf("parked = %v, want the expired-window park", p.store.parked)
	}
	if len(p.store.failed) != 0 {
		t.Fatal("expiry is not retryable — retrying cannot un-expire the idempotency key")
	}
}

// A within-window unresolved operation IS resolved via status (the deadline gates the
// hazard, not the resolution).
func TestWithinWindowUnresolvedOperationCallsStatus(t *testing.T) {
	future := time.Now().Add(23 * time.Hour)
	p, resolved := run(t, []store.StuckOrder{stuck("payment_unknown")}, func(p *ports) {
		p.payments.found = true
		p.payments.op = Operation{Resolved: false, OccurredAt: time.Now().Add(-time.Hour), StatusReplayDeadlineAt: &future}
		p.payments.status = PSPStatus{Outcome: "declined", TerminalNoSideEffect: true}
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	if p.payments.statusCalls != 1 {
		t.Fatalf("status calls = %d, want 1", p.payments.statusCalls)
	}
	if len(p.store.parked) != 0 {
		t.Fatalf("parked = %v; a within-window operation is resolvable", p.store.parked)
	}
}

// release_pending is the restart case: the outcome was recorded before the release was
// attempted, so the re-drive must reuse it rather than resolve anything again. The lookup proves
// only the owner: the status that it returns replaces nothing.
func TestReleasePendingReusesTheRecordedOutcome(t *testing.T) {
	order := stuck("release_pending")
	order.TerminalOutcome = "declined"
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.found = true
		p.payments.op = Operation{Resolved: true, Status: "captured"}
	})

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1", resolved)
	}
	if p.payments.calls != 1 || p.payments.statusCalls != 0 {
		t.Errorf("payments lookups = %d, status calls = %d, want 1 and 0", p.payments.calls, p.payments.statusCalls)
	}
	if len(p.store.outcomes) != 0 {
		t.Errorf("re-recorded outcome %v; it was already durable", p.store.outcomes)
	}
	if p.inventory.releases != 1 {
		t.Errorf("releases = %d, want 1", p.inventory.releases)
	}
	if len(p.store.released) != 1 || p.store.released[0].TerminalOutcome != "declined" {
		t.Errorf("released = %+v, want one release with the recorded outcome declined", p.store.released)
	}
}

// A release_pending row with no outcome is not self-describing. It must not be resolved
// by guessing an outcome — it goes back for a human.
func TestReleasePendingWithoutOutcomeFailsRatherThanGuess(t *testing.T) {
	order := stuck("release_pending")
	order.TerminalOutcome = ""
	p, resolved := run(t, []store.StuckOrder{order}, nil)

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if len(p.store.failed) != 1 {
		t.Fatalf("recorded %d failures, want 1", len(p.store.failed))
	}
	if p.inventory.releases != 0 || len(p.store.released) != 0 {
		t.Error("must not release on an order whose recorded outcome is missing")
	}
}

// An order the runner cannot re-drive must be handed back, not silently dropped. This
// is the guard that keeps a status outside the decision table (a terminal row that
// somehow reached the claim set) from being resolved by guesswork.
func TestUnrecoverableStatusIsHandedBack(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("completed")}, nil)

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if len(p.store.failed) != 1 {
		t.Fatalf("recorded %d failures, want 1", len(p.store.failed))
	}
	if len(p.completer.completed) != 0 || len(p.store.released) != 0 || len(p.store.parked) != 0 {
		t.Error("an unrecoverable status must produce no transition at all")
	}
}

// A port failure must leave the order re-claimable rather than resolved: the next pass
// retries it. This is what makes every re-drive restartable.
func TestPortFailureLeavesTheOrderForTheNextPass(t *testing.T) {
	boom := errors.New("inventory unreachable")
	p, resolved := run(t, []store.StuckOrder{stuck("confirmation_pending")}, func(p *ports) {
		p.inventory.confirmErr = boom
	})

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if len(p.store.failed) != 1 {
		t.Fatalf("recorded %d failures, want 1", len(p.store.failed))
	}
	if !errors.Is(p.store.failed[0], boom) {
		t.Errorf("failure cause = %v, want it to wrap %v", p.store.failed[0], boom)
	}
	if len(p.completer.completed) != 0 {
		t.Error("must not complete when the claim confirmation failed")
	}
}

// A transport failure to the lookup is NOT evidence that no charge exists. Treating it
// as `not_attempted` would release a seat whose money may have been captured — exactly
// the inference §Decision 2 forbids.
func TestLookupFailureIsNotTreatedAsNoOperation(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("created")}, func(p *ports) {
		p.payments.err = errors.New("payments unreachable")
	})

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if len(p.store.outcomes) != 0 {
		t.Errorf("recorded outcome %v from a failed lookup", p.store.outcomes)
	}
	if p.inventory.releases != 0 || len(p.store.released) != 0 {
		t.Error("must not release a claim on the strength of a failed lookup")
	}
	if len(p.store.failed) != 1 {
		t.Errorf("recorded %d failures, want 1", len(p.store.failed))
	}
}

// Inventory answers 200 for an already-released claim, so a 409 on release is NOT
// "already gone" — it means the claim is confirmed and the seat is sold, while this
// order's payment did not capture. Journalling order.failed against a confirmed claim
// would remove the seat from availability forever, attached to a failed order.
func TestFailedOrderWithConfirmedClaimIsParkedNotJournalled(t *testing.T) {
	order := stuck("release_pending")
	order.TerminalOutcome = "declined"
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.found = true
		p.inventory.releaseErr = ErrClaimNotReleasable
	})

	// Parking is the resolution: `confirmed` is terminal, so retrying cannot help.
	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1 (parking is a terminal decision)", resolved)
	}
	if len(p.store.parked) != 1 {
		t.Fatalf("parked %d orders, want 1", len(p.store.parked))
	}
	if len(p.journal.facts) != 0 {
		t.Error("must not journal order.failed against a confirmed claim")
	}
	if len(p.store.released) != 0 {
		t.Error("must not mark released an order whose claim is confirmed")
	}
}

// A journal failure must not let the order reach a terminal state: MarkReleased is what
// makes the release final, and an order.failed fact that was never recorded would leave
// the buyer's failed checkout absent from the journal for good. The next pass retries
// both — the release is idempotent and the fact write collapses on its deterministic id.
func TestJournalFailureLeavesTheOrderUnreleased(t *testing.T) {
	order := stuck("release_pending")
	order.TerminalOutcome = "declined"
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
		p.payments.found = true
		p.journal.err = errors.New("journal unavailable")
	})

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if len(p.store.released) != 0 {
		t.Error("must not mark released when the order.failed fact was not journalled")
	}
	if len(p.store.failed) != 1 {
		t.Errorf("recorded %d failures, want 1 (the order must stay re-claimable)", len(p.store.failed))
	}
}

// A completion failure must not clear the recovery claim: the order still owes its
// completion, and clearing the claim would stop anything from ever re-driving it.
func TestCompletionFailureLeavesTheClaimForTheNextPass(t *testing.T) {
	p, resolved := run(t, []store.StuckOrder{stuck("confirmation_pending")}, func(p *ports) {
		p.completer.err = errors.New("completion conflict")
	})

	if resolved != 0 {
		t.Fatalf("resolved = %d, want 0", resolved)
	}
	if p.store.cleared != 0 {
		t.Error("must not clear the recovery claim of an order that never completed")
	}
	if len(p.store.failed) != 1 {
		t.Errorf("recorded %d failures, want 1", len(p.store.failed))
	}
}

// Every order in a batch is driven, and one order's failure does not abort the pass.
func TestBatchContinuesPastAFailedOrder(t *testing.T) {
	orders := []store.StuckOrder{stuck("completed"), stuck("confirmation_pending")}
	p, resolved := run(t, orders, nil)

	if resolved != 1 {
		t.Fatalf("resolved = %d, want 1 (the second order must still be driven)", resolved)
	}
	if len(p.completer.completed) != 1 {
		t.Errorf("completed %d orders, want 1", len(p.completer.completed))
	}
	if len(p.store.failed) != 1 {
		t.Errorf("recorded %d failures, want 1", len(p.store.failed))
	}
}

// releasing is a release_pending order with its recorded outcome.
func releasing(outcome string) store.StuckOrder {
	s := stuck("release_pending")
	s.TerminalOutcome = outcome
	return s
}

// refundable makes every later payments call succeed on captured money, so a path that wrongly
// goes on leaves its calls in the trace.
func refundable(p *ports) {
	p.payments.status = PSPStatus{Outcome: "captured", Captured: true, Authorized: true,
		AuthorizedAmount: 5000, CapturedAmount: 5000, Currency: "CAD"}
	p.payments.refundResult = CompensationResult{Status: "refunded"}
}

func assertTrace(t *testing.T, p *ports, want ...string) {
	t.Helper()
	if !slices.Equal(p.trace.steps, want) {
		t.Errorf("trace = %v, want %v", p.trace.steps, want)
	}
}

// The key of an order can name the payment operation of another order (TKT-586). No state may act
// on that operation: the order parks in one pass, with no money call and no claim call.
func TestAnotherOrdersOperationIsParkedAndNeverActedOn(t *testing.T) {
	const reason = "payment operation belongs to another order; manual reconciliation required"
	for _, tc := range []struct {
		name  string
		order store.StuckOrder
	}{
		{"created", stuck("created")},
		{"payment_unknown", stuck("payment_unknown")},
		{"zero-total created", zeroStuck("created")},
		{"zero-total confirmation_pending", zeroStuck("confirmation_pending")},
		{"reconciliation_required", stuck("reconciliation_required")},
		{"release_pending, declined", releasing("declined")},
		{"release_pending, timeout", releasing("timeout")},
		{"release_pending, no_side_effect", releasing("no_side_effect")},
		{"release_pending, invalid_instrument", releasing("invalid_instrument")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{tc.order}, func(p *ports) {
				refundable(p)
				p.payments.err = fmt.Errorf("payments operation read: %w", peerevidence.ErrOtherOrder)
			})
			assertTrace(t, p, "payments.LookupOperation", "store.ParkForReconciliation")
			if resolved != 1 || !slices.Equal(p.store.parked, []string{reason}) {
				t.Errorf("resolved = %d, parked = %q, want 1 and [%q]", resolved, p.store.parked, reason)
			}
			want := []operationQuery{{tc.order.OrganizerID, tc.order.OrderID, tc.order.IdempotencyKey}}
			if !slices.Equal(p.payments.asked, want) {
				t.Errorf("lookups = %v, want %v", p.payments.asked, want)
			}
		})
	}
}

// An answer without an owner can come from an older Payments build, and a later pass can then
// succeed. So it is a failed read, not a proof that the operation belongs to another order.
func TestAMissingOwnerIsRetried(t *testing.T) {
	missing := errors.New("payments operation read: the operation has no valid order id")
	for _, order := range []store.StuckOrder{stuck("created"), stuck("reconciliation_required"), releasing("declined")} {
		t.Run(order.Status, func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) {
				refundable(p)
				p.payments.err = missing
			})
			assertTrace(t, p, "payments.LookupOperation", "store.ReleaseStuckOrder")
			assertFailedRead(t, p, resolved, missing)
		})
	}
}

func assertFailedRead(t *testing.T, p *ports, resolved int, cause error) {
	t.Helper()
	want := "lookup payment operation: " + cause.Error()
	if resolved != 0 || len(p.store.failed) != 1 || p.store.failed[0].Error() != want {
		t.Errorf("resolved = %d, stored errors = %v, want 0 and [%s]", resolved, p.store.failed, want)
	}
}

// Status and Refund act by key alone, so the entry lookup of a queued compensation must decide
// before them.
func TestTheReconciliationEntryLookupDecidesBeforeStatus(t *testing.T) {
	t.Run("failed read", func(t *testing.T) {
		unreachable := errors.New("payments unreachable")
		p, resolved := run(t, []store.StuckOrder{stuck("reconciliation_required")}, func(p *ports) {
			refundable(p)
			p.payments.err = unreachable
		})
		assertTrace(t, p, "payments.LookupOperation", "store.ReleaseStuckOrder")
		assertFailedRead(t, p, resolved, unreachable)
	})
	t.Run("no operation", func(t *testing.T) {
		p, resolved := run(t, []store.StuckOrder{stuck("reconciliation_required")}, refundable)
		assertTrace(t, p, "payments.LookupOperation", "store.ParkForReconciliation")
		const want = "reconciliation_required order has no payment operation; manual reconciliation required"
		if resolved != 1 || !slices.Equal(p.store.parked, []string{want}) {
			t.Errorf("resolved = %d, parked = %q, want 1 and [%q]", resolved, p.store.parked, want)
		}
	})
	t.Run("own operation, refused token", func(t *testing.T) {
		p, resolved := run(t, []store.StuckOrder{stuck("reconciliation_required")}, func(p *ports) {
			p.payments.found = true
			p.payments.op = Operation{Resolved: true, Status: "invalid_instrument"}
			p.payments.status = PSPStatus{Outcome: "invalid_instrument", TerminalNoSideEffect: true}
		})
		assertTrace(t, p, "payments.LookupOperation", "payments.Status", "store.RecordTerminalOutcome",
			"inventory.Release", "journal.OrderFailed", "store.MarkReleased")
		if resolved != 1 || !slices.Equal(p.store.outcomes, []string{"invalid_instrument"}) {
			t.Errorf("resolved = %d, outcomes = %q, want 1 and [invalid_instrument]", resolved, p.store.outcomes)
		}
	})
}

// A status answer that contradicts itself is an unresolved error (TestStatusRejectsContradictoryEvidence).
// Each state that asks for the status must then record nothing and release nothing. The fake also
// returns a releasable status beside the error, so a path that ignores the error leaves its calls.
func TestAnUnresolvedStatusAnswerChangesNothing(t *testing.T) {
	for _, status := range []string{"created", "payment_unknown", "reconciliation_required"} {
		t.Run(status, func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
				p.payments.found = true
				p.payments.status = PSPStatus{Outcome: "declined", TerminalNoSideEffect: true}
				p.payments.statusErr = ErrProviderUnresolved
			})
			assertTrace(t, p, "payments.LookupOperation", "payments.Status", "store.ReleaseStuckOrder")
			if resolved != 0 {
				t.Errorf("resolved = %d, want 0", resolved)
			}
		})
	}
}

// Payments always states the three flags of a status answer (TKT-712). A missing or null flag is not
// false: the pass charges a retry and does nothing else. The real client reads the answer here.
// The stored cause must name the flag, because consistentStatus also refuses some of these answers
// and the trace cannot show which check did it.
func TestAnIncompleteStatusAnswerChangesNothing(t *testing.T) {
	outcomes := []string{"captured", "authorized", "declined", "timeout", "voided", "invalid_instrument", "refunded", "unknown"}
	for _, status := range []string{"created", "reconciliation_required"} {
		for _, outcome := range outcomes {
			for _, flag := range []string{"terminal_no_side_effect", "captured", "authorized"} {
				for _, defect := range []string{"missing", "null"} {
					t.Run(fmt.Sprintf("%s/%s/%s %s", status, outcome, flag, defect), func(t *testing.T) {
						answer := paymentsStatus(outcome)
						if defect == "null" {
							answer[flag] = nil
						} else {
							delete(answer, flag)
						}
						p, resolved := run(t, []store.StuckOrder{stuck(status)}, func(p *ports) {
							p.payments.found = true
							p.payments.readStatus = answering(encode(t, answer)).Status
						})
						assertTrace(t, p, "payments.LookupOperation", "payments.Status", "store.ReleaseStuckOrder")
						if resolved != 0 {
							t.Errorf("resolved = %d, want 0", resolved)
						}
						want := flag + " is missing or null"
						if len(p.store.failed) != 1 || !errors.Is(p.store.failed[0], ErrProviderUnresolved) ||
							!strings.Contains(p.store.failed[0].Error(), want) {
							t.Errorf("stored causes = %v, want one ErrProviderUnresolved with %q", p.store.failed, want)
						}
					})
				}
			}
		}
	}
}

// A recorded outcome releases the claim only when the operation is the order's own or does not
// exist. not_attempted was recorded on that absence, so it needs no lookup.
func TestAReleaseResumesOnOwnOrAbsentEvidenceOnly(t *testing.T) {
	release := []string{"inventory.Release", "journal.OrderFailed", "store.MarkReleased"}
	unreachable := errors.New("payments unreachable")
	for _, tc := range []struct {
		name    string
		outcome string
		found   bool
		err     error
		lookups int
		then    []string
	}{
		{"own operation", "declined", true, nil, 1, release},
		{"no operation", "declined", false, nil, 1, release},
		{"failed read", "declined", false, unreachable, 1, []string{"store.ReleaseStuckOrder"}},
		{"not_attempted", "not_attempted", false, unreachable, 0, release},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{releasing(tc.outcome)}, func(p *ports) {
				p.payments.found, p.payments.err = tc.found, tc.err
			})
			if p.payments.calls != tc.lookups {
				t.Errorf("payments lookups = %d, want %d", p.payments.calls, tc.lookups)
			}
			assertTrace(t, p, append(slices.Repeat([]string{"payments.LookupOperation"}, tc.lookups), tc.then...)...)
			if tc.err != nil && tc.lookups == 1 {
				assertFailedRead(t, p, resolved, tc.err)
			}
		})
	}
}

// A value that Payments sends is not written to recovery_last_error. fail() stores the cause, and
// a peer can put any text in an unrecognized outcome or operation status.
func TestAPaymentsValueStaysOutOfTheStoredCause(t *testing.T) {
	const secret = "card 4242424242424242"
	for _, tc := range []struct {
		name, status string
		op           Operation
		outcome      string
	}{
		{"unrecognized outcome from created", "created", Operation{Resolved: false}, secret},
		{"unrecognized outcome from reconciliation_required", "reconciliation_required", Operation{Resolved: false}, secret},
		{"unrecognized operation status", "created", Operation{Resolved: true, Status: secret}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, resolved := run(t, []store.StuckOrder{stuck(tc.status)}, func(p *ports) {
				p.payments.found = true
				p.payments.op = tc.op
				p.payments.status = PSPStatus{Outcome: tc.outcome}
			})
			if resolved != 0 || len(p.store.failed) != 1 {
				t.Fatalf("resolved = %d, stored causes = %v; want one retry", resolved, p.store.failed)
			}
			if got := p.store.failed[0].Error(); strings.Contains(got, "4242") {
				t.Fatalf("stored cause %q quotes the Payments value", got)
			}
		})
	}
}

// Recovery recorded "not attempted", because no payment operation exists, and then parked the order on a confirmed
// claim. After an operator unparks it, the operation is still absent. That is the recorded proof, not a new problem.
func TestAnUnparkedOrderThatWasNeverChargedIsReleased(t *testing.T) {
	order := stuck("reconciliation_required")
	order.TerminalOutcome = "not_attempted"
	p, resolved := run(t, []store.StuckOrder{order}, func(p *ports) { p.payments.found = false })
	if resolved != 1 || !slices.Equal(p.store.outcomes, []string{"not_attempted"}) {
		t.Errorf("resolved = %d, outcomes = %v, want one release with not_attempted", resolved, p.store.outcomes)
	}
	p.trace.mustPrecede(t, "store.RecordTerminalOutcome", "inventory.Release")
}
