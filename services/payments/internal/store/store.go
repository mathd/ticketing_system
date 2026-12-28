package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

//go:embed all:migrations
var migrationsFS embed.FS

func Migrate(ctx context.Context, db *sql.DB) error {
	p, err := migrationProvider(db)
	if err != nil {
		return err
	}
	_, err = p.Up(ctx)
	return err
}

func migrationProvider(db *sql.DB) (*goose.Provider, error) {
	f, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return nil, err
	}
	return goose.NewProvider(goose.DialectPostgres, db, f)
}

// MigrateUpTo applies migrations up to and including version, and MigrateDownTo rolls back
// to it. Both exist so a test can stand a database up at a PAST schema version, apply one
// migration to it, and observe what that migration did to data written under the old shape —
// which is the only way to test a migration rather than to test the schema it leaves behind.
// Inserting an old-shaped row into an already-migrated database proves nothing about the
// migration (TKT-257 ai-review).
func MigrateUpTo(ctx context.Context, db *sql.DB, version int64) error {
	p, err := migrationProvider(db)
	if err != nil {
		return err
	}
	_, err = p.UpTo(ctx, version)
	return err
}

// MigrateDownTo rolls back to version, running each Down in turn — including its guards.
func MigrateDownTo(ctx context.Context, db *sql.DB, version int64) error {
	p, err := migrationProvider(db)
	if err != nil {
		return err
	}
	_, err = p.DownTo(ctx, version)
	return err
}

type Fact struct {
	ID          uuid.UUID         `json:"fact_id"`
	OrganizerID uuid.UUID         `json:"organizer_id"`
	Type        string            `json:"fact_type"`
	OccurredAt  time.Time         `json:"occurred_at"`
	BuyerID     uuid.UUID         `json:"buyer_id"`
	Amount      int64             `json:"amount"`
	Currency    string            `json:"currency"`
	Payload     map[string]string `json:"payload,omitempty"`
}

type Entry struct {
	Fact
	Sequence                           int64
	PreviousHash, EntryHash, Signature []byte
	KeyID                              string
}

type Journal struct {
	db   *sql.DB
	keys *Keyring
}

func loadExistingFact(ctx context.Context, tx *sql.Tx, f Fact) (Entry, bool, error) {
	var existing Entry
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT organizer_id,sequence,fact_type,occurred_at,buyer_id,amount,currency,payload,previous_hash,entry_hash,key_id,signature FROM journal_entries WHERE fact_id=$1`, f.ID).Scan(&existing.OrganizerID, &existing.Sequence, &existing.Type, &existing.OccurredAt, &existing.BuyerID, &existing.Amount, &existing.Currency, &raw, &existing.PreviousHash, &existing.EntryHash, &existing.KeyID, &existing.Signature)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, err
	}
	existing.ID = f.ID
	if err := json.Unmarshal(raw, &existing.Payload); err != nil {
		return Entry{}, false, err
	}
	want, _ := canonical(f, existing.Sequence)
	got, _ := canonical(existing.Fact, existing.Sequence)
	if !hmac.Equal(want, got) {
		return Entry{}, false, refuse("fact id reused with different content")
	}
	return existing, true, nil
}

// New builds a journal over an already-validated keyring. There is deliberately no
// single-key constructor: it would keep the pre-rotation model (one key, all
// history invalid the moment it changes) constructible for no caller that exists.
func New(db *sql.DB, keys *Keyring) *Journal {
	if keys == nil {
		// Fail here rather than on the first Append: a nil ring otherwise surfaces as a
		// nil-map panic deep inside a money write, where the stack says nothing about
		// the actual mistake (a caller that skipped NewKeyring).
		panic("store.New: journal keyring is required")
	}
	return &Journal{db: db, keys: keys}
}

func canonical(f Fact, seq int64) ([]byte, error) {
	payload, err := json.Marshal(f.Payload)
	if err != nil {
		return nil, err
	}
	return []byte(fmt.Sprintf("1\n%s\n%d\n%s\n%s\n%s\n%s\n%d\n%s\n%s", f.OrganizerID, seq, f.ID, f.Type, f.OccurredAt.UTC().Format(time.RFC3339Nano), f.BuyerID, f.Amount, f.Currency, payload)), nil
}
func hash(prev, canonical []byte) []byte {
	h := sha256.New()
	_, _ = h.Write(prev)
	_, _ = h.Write(canonical)
	return h.Sum(nil)
}
func sign(key, sum []byte) []byte {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write(sum)
	return h.Sum(nil)
}

// Refusal marks an error whose TEXT is safe to hand back to the caller: it was
// written here, in Go, and names nothing about the database.
//
// The handlers used to echo `err.Error()` on every 400 and 409 arm. Most of those
// arms are reached by hand-written refusals, but not all of them — `Append` and
// `BindRefundLeg` return a wrapped pgx error from any failing statement down the
// same path, and that error carries table, column and constraint names. Marking
// the safe ones is what lets a handler tell the two apart without also flattening
// a useful refusal into "internal error" (ai-review S10).
//
// A wrapper rather than a sentinel to wrap WITH, so the message the caller reads
// is unchanged from before.
type Refusal struct{ error }

// Unwrap keeps errors.Is working through the marker for anything ever wrapped in one.
func (r Refusal) Unwrap() error { return r.error }

func refuse(msg string) error { return Refusal{errors.New(msg)} }

// IsRefusal reports whether err's text may be shown to the caller.
func IsRefusal(err error) bool {
	var r Refusal
	return errors.As(err, &r)
}

// OperationInProgressError refuses a bind because another attempt holds the lease of an unresolved operation. It
// carries the original bind time, so that the caller can see that the operation is too old to charge.
type OperationInProgressError struct {
	error
	OccurredAt time.Time
}

// Unwrap returns the Refusal, so IsRefusal still reports that the text is safe to show.
func (e OperationInProgressError) Unwrap() error { return e.error }

// SupportedCurrencies is the set the money paths are proven for.
//
// A SET rather than a bare `== "EUR"` because the shape is what makes adding one
// a decision instead of an edit: every code here has exponent 2 — one minor unit
// is 1/100 — and this platform's integer minor units assume that everywhere,
// silently. JPY has exponent 0 and KWD has 3, so admitting either without first
// carrying a per-currency exponent through pricing, fees, splits, settlement and
// every formatter is a 100x or 1000x error in the ledger, not a validation gap
// (ai-review S13).
//
// The journal is where this is enforced because the journal is what has to be
// true. The charge boundary hard-coded EUR while this accepted any three-letter
// code, so the assumption was pinned at the outer edge and open at the durable
// one — exactly backwards for an append-only trail nothing can go back and fix.
var SupportedCurrencies = map[string]bool{"EUR": true}

// moneyMovingTypes are the facts that assert money actually moved. They must
// carry a POSITIVE amount: a zero-amount capture or refund is not a fact about
// money, it is a caller-side quantity guard that failed open, and the journal is
// append-only so it cannot be taken back (ai-review S13).
//
// Deliberately NOT every type. `order.created`, `order.completed` and
// `order.failed` are legitimately zero — a comp ticket is a real order that moves
// no money — and `payment.declined` / `payment.timeout` / `payment.invalid_instrument`
// carry the amount that was ATTEMPTED, which says nothing about what moved.
// Requiring positivity there would refuse honest facts, and a journal that refuses
// honest facts gets worked around.
//
// `order.exchange.reversed` / `.sold` are excluded for the same reason, and one
// more. They are legitimately zero — exchange a comp, or exchange down to a
// zero-price replacement with no retained fee, and one leg carries 0 — and they
// are a PAIR that commerce writes SEQUENTIALLY (exchanges.go exchangeFacts).
// Refusing the second leg after the first is already appended does not prevent a
// bad trail, it CREATES one: a permanent unmatched reversal in an append-only
// journal, which is worse than the zero it refused.
var moneyMovingTypes = map[string]bool{
	"payment.authorized": true,
	"payment.captured":   true,
	"payment.voided":     true,
	"payment.refunded":   true,
	"order.refunded":     true,
}

func validate(f Fact) error {
	if f.ID == uuid.Nil || f.OrganizerID == uuid.Nil || f.BuyerID == uuid.Nil || f.Amount < 0 {
		return refuse("invalid journal fact")
	}
	if !SupportedCurrencies[f.Currency] {
		return refuse(fmt.Sprintf("currency %q is not supported: this platform's integer minor units assume exponent 2 (see store.SupportedCurrencies)", f.Currency))
	}
	// payment.voided / payment.refunded are compensating facts (ADR-016 §Decision 4): a
	// void or refund is an appended entry, never a mutation of the authorize/capture it
	// reverses. Added in TKT-56 Slice 1; the compensation slice is what emits them.
	// order.refunded joins the vocabulary (TKT-156): the compensating fact commerce
	// appends when a completed order is refunded, in whole or in part. ADR-003 —
	// corrections are new entries, never edits to the sale fact.
	//
	// order.exchange.reversed / .sold join it for TKT-158. They are a PAIR and both are
	// written whichever way the money went: the provider moves only the difference, but
	// the trail records that a line worth X was reversed and one worth Y was sold. What
	// the provider does and what the trail records are not the same fact (ADR-039 §1).
	//
	// order.exchange.abandoned joins it for TKT-498: the compensating entry for a settled
	// exchange that was abandoned after its source was admitted (ADR-003, corrections are new
	// entries). It is the only type with more payload keys than `order_id`; see
	// validateExchangeAbandoned.
	allowedTypes := map[string]bool{"order.created": true, "order.completed": true, "order.failed": true, "order.refunded": true, "order.exchange.reversed": true, "order.exchange.sold": true, exchangeAbandonedType: true, "payment.authorized": true, "payment.captured": true, "payment.declined": true, "payment.timeout": true, "payment.invalid_instrument": true, "payment.voided": true, "payment.refunded": true}
	if !allowedTypes[f.Type] {
		return refuse("unsupported journal fact type")
	}
	for k := range f.Payload {
		l := strings.ToLower(k)
		if strings.Contains(l, "email") || strings.Contains(l, "name") || strings.Contains(l, "pan") || strings.Contains(l, "cvv") {
			return refuse(fmt.Sprintf("PII/payment field %q forbidden in journal", k))
		}
		if k != "order_id" && f.Type != exchangeAbandonedType {
			return refuse(fmt.Sprintf("payload field %q is not allowed", k))
		}
	}
	if f.Type == exchangeAbandonedType {
		return validateExchangeAbandoned(f)
	}
	if _, err := uuid.Parse(f.Payload["order_id"]); err != nil {
		return refuse("valid order_id payload required")
	}
	if moneyMovingTypes[f.Type] && f.Amount <= 0 {
		return refuse(fmt.Sprintf("%s must carry a positive amount", f.Type))
	}
	return nil
}

// exchangeAbandonedType is the compensating fact Commerce appends when it abandons a
// settled exchange whose source tickets were already admitted (TKT-498).
const exchangeAbandonedType = "order.exchange.abandoned"

// validateExchangeAbandoned checks the payload of an `order.exchange.abandoned` fact.
//
// The fact's amount is the target gross the abandonment removes. The payload names the source
// order, the exchange, the source gross it restores and the signed delta, and then the evidence
// for how the delta was settled, which depends on its sign:
//
//	delta > 0 (upgrade)    refund_fact_id: the payments fact of the refund of the delta
//	delta < 0 (downgrade)  written_off_amount: exactly -delta_amount
//	delta = 0 (even)       neither
//
// The key set is exact, so a fact cannot carry evidence for the wrong sign. UUIDs and integers
// must be in canonical form: the journal signs the payload bytes, and two spellings of one value
// would let a retry with different bytes collide with the first fact under one id.
//
// Validation only. The type adds no settlement ledger entries.
func validateExchangeAbandoned(f Fact) error {
	// The delta decides which evidence key is allowed, so it is read first.
	delta, err := canonicalInt(f.Payload["delta_amount"])
	if err != nil {
		return refuse(fmt.Sprintf("%s payload field %q must be a base-10 integer in minor units", exchangeAbandonedType, "delta_amount"))
	}
	allowed := map[string]bool{"order_id": true, "exchange_id": true, "source_gross": true, "delta_amount": true}
	kind := "an even"
	switch {
	case delta > 0:
		allowed["refund_fact_id"], kind = true, "an upgrade"
	case delta < 0:
		allowed["written_off_amount"], kind = true, "a downgrade"
	}
	for k := range f.Payload {
		if !allowed[k] {
			return refuse(fmt.Sprintf("payload field %q is not allowed on %s for %s exchange", k, exchangeAbandonedType, kind))
		}
	}
	for k := range allowed {
		if _, ok := f.Payload[k]; !ok {
			return refuse(fmt.Sprintf("%s requires payload field %q", exchangeAbandonedType, k))
		}
	}
	for _, k := range []string{"order_id", "exchange_id", "refund_fact_id"} {
		v, ok := f.Payload[k]
		if !ok {
			continue
		}
		if id, err := uuid.Parse(v); err != nil || id == uuid.Nil || id.String() != v {
			return refuse(fmt.Sprintf("%s payload field %q must be a canonical non-nil UUID", exchangeAbandonedType, k))
		}
	}
	sourceGross, err := canonicalInt(f.Payload["source_gross"])
	if err != nil || sourceGross < 0 {
		return refuse(fmt.Sprintf("%s payload field %q must be a non-negative base-10 integer in minor units", exchangeAbandonedType, "source_gross"))
	}
	// validate already refused a negative amount, and source_gross is non-negative, so the
	// subtraction cannot overflow.
	if f.Amount-sourceGross != delta {
		return refuse(fmt.Sprintf("%s payload field %q must equal amount - source_gross", exchangeAbandonedType, "delta_amount"))
	}
	if delta < 0 {
		written, err := canonicalInt(f.Payload["written_off_amount"])
		if err != nil || written != -delta {
			return refuse(fmt.Sprintf("%s payload field %q must equal -delta_amount", exchangeAbandonedType, "written_off_amount"))
		}
	}
	return nil
}

// canonicalInt parses a base-10 int64 and refuses every other spelling of it: a sign on a
// positive value, leading zeros, "-0", spaces, or a value out of range.
func canonicalInt(s string) (int64, error) {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if strconv.FormatInt(v, 10) != s {
		return 0, fmt.Errorf("%q is not a canonical base-10 integer", s)
	}
	return v, nil
}

// Append writes a fact with no settlement. Every caller but CompleteCapture
// uses this.
func (j *Journal) Append(ctx context.Context, f Fact) (Entry, bool, error) {
	return j.AppendWithSettlement(ctx, f, nil)
}

// AppendWithSettlement writes a fact AND its ledger lines in ONE transaction.
//
// `settlement` is nil for every fact that is not a capture. A payment.captured
// fact with nil settlement will be refused at commit by the deferred trigger,
// which is the point: the invariant lives in the database, not in the
// discipline of callers.
func (j *Journal) AppendWithSettlement(ctx context.Context, f Fact, settlement []SettlementEntry) (Entry, bool, error) {
	f, err := prepareFact(f)
	if err != nil {
		return Entry{}, false, err
	}
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return Entry{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	e, replay, err := j.appendTx(ctx, tx, f, settlement)
	if err != nil {
		return Entry{}, false, err
	}
	return e, replay, tx.Commit()
}

// prepareFact validates a fact and fixes its timestamp to the precision the journal stores.
func prepareFact(f Fact) (Fact, error) {
	if err := validate(f); err != nil {
		return Fact{}, err
	}
	if f.OccurredAt.IsZero() {
		f.OccurredAt = time.Now().UTC()
	}
	// PostgreSQL timestamptz stores microseconds. Sign the persisted precision,
	// otherwise verification would canonicalize different bytes after reload.
	f.OccurredAt = f.OccurredAt.UTC().Truncate(time.Microsecond)
	return f, nil
}

// appendTx writes a fact that prepareFact returned, inside the caller's transaction. The
// caller commits. CompleteRefundLeg uses it so a refund leg's fact and its
// completion commit together or not at all (TKT-525, ADR-087 §13).
func (j *Journal) appendTx(ctx context.Context, tx *sql.Tx, f Fact, settlement []SettlementEntry) (Entry, bool, error) {
	existing, found, err := loadExistingFact(ctx, tx, f)
	if err != nil {
		return Entry{}, false, err
	}
	if found {
		return existing, true, nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO journal_heads(organizer_id) VALUES($1) ON CONFLICT DO NOTHING`, f.OrganizerID)
	if err != nil {
		return Entry{}, false, err
	}
	var seq int64
	var prev []byte
	err = tx.QueryRowContext(ctx, `SELECT last_sequence,last_hash FROM journal_heads WHERE organizer_id=$1 FOR UPDATE`, f.OrganizerID).Scan(&seq, &prev)
	if err != nil {
		return Entry{}, false, err
	}
	// A concurrent identical append can pass the optimistic check above while
	// waiting for this organizer lock. Re-read under the lock so the loser is a
	// clean replay rather than a primary-key violation.
	existing, found, err = loadExistingFact(ctx, tx, f)
	if err != nil {
		return Entry{}, false, err
	}
	if found {
		return existing, true, nil
	}
	seq++
	canon, err := canonical(f, seq)
	if err != nil {
		return Entry{}, false, err
	}
	sum := hash(prev, canon)
	sig := j.keys.sign(sum)
	_, err = tx.ExecContext(ctx, `INSERT INTO journal_entries(fact_id,organizer_id,sequence,fact_type,occurred_at,buyer_id,amount,currency,payload,previous_hash,entry_hash,key_id,signature) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, f.ID, f.OrganizerID, seq, f.Type, f.OccurredAt, f.BuyerID, f.Amount, f.Currency, f.Payload, prev, sum, j.keys.ActiveKeyID(), sig)
	if err != nil {
		return Entry{}, false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE journal_heads SET last_sequence=$2,last_hash=$3 WHERE organizer_id=$1`, f.OrganizerID, seq, sum)
	if err != nil {
		return Entry{}, false, err
	}
	// Settlement rides THIS transaction (TKT-217 / ADR-048). Not a separate call
	// and not a later finalizer: the entries then exist if and only if the
	// captured fact does, so "a capture that journals but does not settle" is not
	// a state the database can hold.
	//
	// Replay needs nothing extra. The fact id is deterministic, and the two
	// existing-fact branches above return before reaching here — so a replayed
	// append writes neither the fact nor the entries.
	if err = insertSettlement(ctx, tx, f, settlement); err != nil {
		return Entry{}, false, err
	}
	return Entry{Fact: f, Sequence: seq, PreviousHash: prev, EntryHash: sum, KeyID: j.keys.ActiveKeyID(), Signature: sig}, false, nil
}

func (j *Journal) Verify(ctx context.Context) error {
	return j.verify(ctx, nil)
}

// verifyProbe is the test seam for the read-snapshot contract (TKT-254). It is not a
// hook for "run something in the middle": it reports what each of the two scans
// ACTUALLY OBSERVED, which is the only thing that pins the contract.
//
// The distinction cost a review round. An earlier version was a single `afterEntries
// func()` and a test asserting the interleaved append happened — and that test stayed
// GREEN under a coordinated reversion (transaction removed AND the callback moved above
// the entry scan), because it constrained where the callback ran rather than what the
// verifier saw. A seam that only says "now" can be satisfied by moving "now".
//
// afterEntries runs once the entry scan is consumed and closed, and receives the highest
// sequence that scan saw per organizer. afterHeads runs once the head scan is consumed
// and receives the last_sequence it read. A shared snapshot means the two agree even
// when a concurrent append commits between them; two snapshots means they diverge. The
// test asserts the agreement, so no placement of the callback can fake it.
type verifyProbe struct {
	afterEntries func(seqByOrg map[uuid.UUID]int64)
	afterHeads   func(headByOrg map[uuid.UUID]int64)
}

// verify is Verify with the probe seam above. Production passes nil and pays nothing;
// only TestJournalVerifyReadsEntriesAndHeadsFromOneSnapshot passes a probe, because the
// interleaving it needs cannot be constructed from outside this function.
func (j *Journal) verify(ctx context.Context, probe *verifyProbe) error {
	// Both scans read one snapshot (TKT-254). Without this they were two statements on a
	// pooled *sql.DB -- two snapshots, possibly two connections -- so an append that
	// committed between them made the head scan see a sequence the entry scan never had,
	// and an intact journal was reported as `journal head mismatch`. ADR-003 puts this
	// check in the gate and ADR-021 requires that an integrity claim not cry wolf; a
	// verifier that raises a false alarm against a live database teaches operators to
	// distrust the alarm.
	//
	// This is NOT the fix for TKT-254's smoke flake, and must not be read as one. That
	// flake is a row the harness deleted and never restored -- durable corruption, which
	// a consistent snapshot still reports, correctly. The flake's fix is the commerce
	// quiesce in scripts/smoke.sh. Deleting either change because the other exists
	// reopens a different defect.
	//
	// ReadOnly is enforcement, not decoration: it makes "this transaction exists to take
	// a snapshot, not to write" a rule PostgreSQL applies rather than a comment a future
	// edit can walk past. First REPEATABLE READ in this repo -- every other BeginTx here
	// passes nil, which is READ COMMITTED and correct for the write paths that use it.
	tx, err := j.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT fact_id,organizer_id,sequence,fact_type,occurred_at,buyer_id,amount,currency,payload,previous_hash,entry_hash,key_id,signature FROM journal_entries ORDER BY organizer_id,sequence`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	prevByOrg := map[uuid.UUID][]byte{}
	seqByOrg := map[uuid.UUID]int64{}
	for rows.Next() {
		var e Entry
		var raw []byte
		if err := rows.Scan(&e.ID, &e.OrganizerID, &e.Sequence, &e.Type, &e.OccurredAt, &e.BuyerID, &e.Amount, &e.Currency, &raw, &e.PreviousHash, &e.EntryHash, &e.KeyID, &e.Signature); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &e.Payload); err != nil {
			return err
		}
		prev := prevByOrg[e.OrganizerID]
		if prev == nil {
			prev = make([]byte, 32)
		}
		// Two independent failures, two messages (TKT-254). These used to share one
		// `broken chain` string behind a disjunction, and because `||` short-circuits,
		// the log could not say which condition fired or what was expected — a missing
		// row and an edited link are very different incidents, and telling them apart
		// took a full investigation.
		if want := seqByOrg[e.OrganizerID] + 1; e.Sequence != want {
			return fmt.Errorf("journal sequence gap organizer=%s expected_sequence=%d observed_sequence=%d",
				e.OrganizerID, want, e.Sequence)
		}
		if !hmac.Equal(prev, e.PreviousHash) {
			return fmt.Errorf("journal previous hash mismatch organizer=%s sequence=%d expected_previous_hash=%s observed_previous_hash=%s",
				e.OrganizerID, e.Sequence, Hex(prev), Hex(e.PreviousHash))
		}
		c, _ := canonical(e.Fact, e.Sequence)
		sum := hash(prev, c)
		if !hmac.Equal(sum, e.EntryHash) {
			return fmt.Errorf("invalid hash organizer=%s sequence=%d", e.OrganizerID, e.Sequence)
		}
		// Resolve the key the entry itself names, so a journal spanning a rotation
		// verifies end to end (ADR-016 §Decision 8). An entry naming a key the ring
		// does not hold fails here — that is the retirement consequence made visible,
		// never a skipped entry.
		if err := j.keys.verify(e.KeyID, sum, e.Signature); err != nil {
			return fmt.Errorf("%w organizer=%s sequence=%d", err, e.OrganizerID, e.Sequence)
		}
		prevByOrg[e.OrganizerID] = sum
		seqByOrg[e.OrganizerID] = e.Sequence
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if probe != nil && probe.afterEntries != nil {
		probe.afterEntries(maps.Clone(seqByOrg))
	}
	headRows, err := tx.QueryContext(ctx, `SELECT organizer_id,last_sequence,last_hash FROM journal_heads`)
	if err != nil {
		return err
	}
	defer func() { _ = headRows.Close() }()
	// Recorded for the probe only: the head loop consumes seqByOrg as it goes, so what
	// the head scan READ has to be captured here or it is gone by the time the probe runs.
	// Reported exactly once, on every exit path from the head scan below — including the
	// mismatch return, which is precisely the run where the contract is broken and the
	// test most needs to name the divergence rather than say "the seam did not run".
	// A defer rather than a call at each return: two call sites and a `return` between
	// them is correct here but has to be traced to be believed, and the next edit to add
	// a return would silently skip the report.
	var headByOrg map[uuid.UUID]int64
	if probe != nil && probe.afterHeads != nil {
		headByOrg = map[uuid.UUID]int64{}
		defer func() { probe.afterHeads(headByOrg) }()
	}
	for headRows.Next() {
		var org uuid.UUID
		var seq int64
		var sum []byte
		if err := headRows.Scan(&org, &seq, &sum); err != nil {
			return err
		}
		if headByOrg != nil {
			headByOrg[org] = seq
		}
		if seqByOrg[org] != seq || !hmac.Equal(prevByOrg[org], sum) {
			return fmt.Errorf("journal head mismatch organizer=%s", org)
		}
		delete(seqByOrg, org)
	}
	if err := headRows.Err(); err != nil {
		return err
	}
	if len(seqByOrg) != 0 {
		return errors.New("journal entries missing head")
	}
	return nil
}

// OperationRequest is the durable original charge request bound with the operation
// (TKT-114/S2). It is what lets a compensation fact be built from the row alone
// (buyer/order/amount/currency) and lets Status replay the exact original create when the
// provider reference was lost to a crash. PaymentMethodRef is sensitive operational data:
// stored for replay only, never journalled, logged, or returned by an endpoint.
type OperationRequest struct {
	OrderID          uuid.UUID
	BuyerID          uuid.UUID
	Amount           int64
	Currency         string
	PaymentMethodRef string
	// SettlementDigest identifies the attribution this charge bound with
	// (TKT-219). The request fingerprint deliberately does not cover the
	// settlement plan -- it is not part of what the buyer is being charged -- so
	// without this an unresolved operation whose lease expired could be retried
	// with a different plan and re-attribute money the provider already took.
	SettlementDigest string
	// SettlementPlan is that attribution. CompleteCapture writes the ledger from the stored copy, so
	// status resolution can settle a capture whose charge got no answer (ADR-048 §3f).
	SettlementPlan []SettlementEntry
}

// nullableDigest keeps an empty digest out of the column as NULL, so "no plan
// was recorded" and "a plan resolving to nothing" stay distinguishable.
func nullableDigest(d string) any {
	if d == "" {
		return nil
	}
	return d
}

// nullablePlan is the stored form of a plan, or NULL for a caller that has none.
func nullablePlan(plan []SettlementEntry) (any, error) {
	if len(plan) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(plan)
	if err != nil {
		return nil, fmt.Errorf("marshal settlement plan: %w", err)
	}
	return string(b), nil
}

// BindOperation binds a charge to its key, or takes the lease again on an unresolved operation whose
// lease ended. RefuseOperation reads a second attempt from the lease: a new lease must always end
// later than the one before it, and occurred_at must not change.
//
// It returns the status, the fact ID, the time of the operation, the key that each provider create for
// it must send, and whether the operation has a result. When another attempt has the lease, the error is an
// OperationInProgressError.
func (j *Journal) BindOperation(ctx context.Context, org uuid.UUID, key, fingerprint string, req OperationRequest) (string, uuid.UUID, time.Time, string, bool, error) {
	plan, err := nullablePlan(req.SettlementPlan)
	if err != nil {
		return "", uuid.Nil, time.Time{}, "", false, err
	}
	result, err := j.db.ExecContext(ctx, `INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,order_id,buyer_id,request_amount,request_currency,payment_method_ref,settlement_digest,provider_idempotency_key,settlement_plan) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`, org, key, fingerprint, req.OrderID, req.BuyerID, req.Amount, req.Currency, req.PaymentMethodRef, nullableDigest(req.SettlementDigest), ChargeKey(org, key), plan)
	if err != nil {
		return "", uuid.Nil, time.Time{}, "", false, err
	}
	var stored, providerKey string
	var status sql.NullString
	var factID uuid.NullUUID
	var occurredAt, leaseUntil time.Time
	var storedDigest sql.NullString
	err = j.db.QueryRowContext(ctx, `SELECT request_fingerprint,status,fact_id,occurred_at,lease_until,settlement_digest,`+sentProviderKey+` FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&stored, &status, &factID, &occurredAt, &leaseUntil, &storedDigest, &providerKey)
	if err != nil {
		return "", uuid.Nil, time.Time{}, "", false, err
	}
	if stored != fingerprint {
		return "", uuid.Nil, time.Time{}, "", false, refuse("idempotency key reused with different request")
	}
	inserted, _ := result.RowsAffected()
	if inserted == 0 && !status.Valid {
		// An operation that already bound a plan keeps it. The provider may
		// ALREADY have captured against this key -- an unresolved row is exactly
		// the case where nobody knows -- so letting a retry substitute a different
		// attribution would record that money as owed to someone else. Same
		// disposition as a reused key with a different request, because that is
		// what it is (TKT-219, ADR-048 §3e).
		//
		// A NULL digest is a row bound before the column existed. There is nothing
		// to compare against and nothing to recover it from, so the retry's plan is
		// adopted below -- the behaviour that preceded this check, and no worse.
		//
		// The same UPDATE fills the plan and the request columns of a row that an older build bound
		// without them, because CompleteCapture reads only the row. It replaces no stored value: the
		// digest check above proved the plan, and the fingerprint covers the request columns.
		if storedDigest.Valid && storedDigest.String != req.SettlementDigest {
			return "", uuid.Nil, time.Time{}, "", false, refuse("idempotency key reused with a different settlement plan")
		}
		taken, err := j.db.ExecContext(ctx, `UPDATE payment_operations SET lease_until=now()+interval '30 seconds', settlement_digest=COALESCE(settlement_digest,$3),settlement_plan=COALESCE(settlement_plan,$4),order_id=COALESCE(order_id,$5),buyer_id=COALESCE(buyer_id,$6),request_amount=COALESCE(request_amount,$7),request_currency=COALESCE(request_currency,$8) WHERE organizer_id=$1 AND idempotency_key=$2 AND status IS NULL AND lease_until<=now()`, org, key, nullableDigest(req.SettlementDigest), plan, req.OrderID, req.BuyerID, req.Amount, req.Currency)
		if err != nil {
			return "", uuid.Nil, time.Time{}, "", false, err
		}
		rows, _ := taken.RowsAffected()
		if rows == 0 {
			// Another attempt has the lease, or a result arrived after the read above. Only the first one can be
			// too old to charge. A status never becomes NULL again, so NULL now means that the lease refused.
			var resolved bool
			if err := j.db.QueryRowContext(ctx, `SELECT status IS NOT NULL FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).Scan(&resolved); err != nil {
				return "", uuid.Nil, time.Time{}, "", false, err
			}
			inProgress := refuse("payment operation in progress")
			if resolved {
				return "", uuid.Nil, time.Time{}, "", false, inProgress
			}
			return "", uuid.Nil, time.Time{}, "", false, OperationInProgressError{inProgress, occurredAt}
		}
	}
	return status.String, factID.UUID, occurredAt.UTC().Truncate(time.Microsecond), providerKey, status.Valid, nil
}

// Operation is the recorded outcome of a payment operation, read without binding.
type Operation struct {
	Status     string
	FactID     uuid.UUID
	OccurredAt time.Time
	// Resolved is false when the operation exists but carries no terminal result: the
	// charge was bound and is still in flight, or the process driving it died. Callers
	// must not read that as "no side effect" — it is the payment_unknown case.
	Resolved bool
	// The fingerprint of the request that bound this operation. The charge path
	// compares it BEFORE validating a settlement plan, so a reused key with a
	// different request is still answered with the documented 409 rather than a
	// plan error (TKT-217, third review pass).
	RequestFingerprint string
	// The durable original request (TKT-114/S2). Zero values on rows bound before
	// migration 0002 — a compensation cannot be built from such a row.
	OrderID          uuid.UUID
	BuyerID          uuid.UUID
	RequestAmount    int64
	RequestCurrency  string
	PaymentMethodRef string
	// ProviderKey is the idempotency key that each provider create for this operation must send: the
	// stored key, or the operation's own key when none is stored (TKT-702). Never published (ADR-032).
	ProviderKey string
	// Provider evidence, written by CompleteCapture (each proven capture), CompleteOperation (the other
	// charge results) or RecordProviderState (the other status results). Empty until one has run.
	ProviderPaymentRef string
	ProviderChargeRef  string
	ProviderState      string
	AuthorizedAmount   int64
	CapturedAmount     int64
	// ConfirmedCapturedAmount is what the PROVIDER reported capturing, as distinct from
	// CapturedAmount, which the charge and status paths write from the REQUEST (TKT-257).
	// nil means no provider figure was ever recorded — a legacy row, an unresolved
	// operation, or a provider that did not say. Never zero standing in for absent.
	//
	// A NEW field beside CapturedAmount rather than a repointing of it, deliberately:
	// compensationAllowed, BindRefundLeg's ceiling and commerce's recovery runner all decide
	// from CapturedAmount, and pointing it at a NULL-for-legacy column would make every
	// pre-migration captured operation permanently un-refundable.
	ConfirmedCapturedAmount *int64
	ConfirmedCurrency       string
}

// ProviderResult is the provider evidence persisted onto an operation row: references,
// the normalized provider state, and the amounts that state proves.
type ProviderResult struct {
	PaymentRef       string
	ChargeRef        string
	State            string
	AuthorizedAmount int64
	CapturedAmount   int64
	// ConfirmedCapturedAmount/ConfirmedCurrency are the provider's own figure (TKT-257).
	// nil leaves the stored confirmation untouched rather than clearing it: a status
	// observation that learned nothing about money must not erase a capture's confirmation.
	ConfirmedCapturedAmount *int64
	ConfirmedCurrency       string
}

// ConfirmedCapture is an operation's provider-confirmed captured money: what the provider
// said it moved, as opposed to what payments asked it to move (TKT-257).
type ConfirmedCapture struct {
	Amount   int64
	Currency string
}

// confirmedAmountArg renders the optional confirmation for a SQL parameter: a NULL when the
// provider gave no figure, so the column keeps meaning "never confirmed" rather than
// "confirmed zero".
func (p ProviderResult) confirmedAmountArg() any {
	if p.ConfirmedCapturedAmount == nil {
		return nil
	}
	return *p.ConfirmedCapturedAmount
}

// LookupOperation reads an operation's recorded outcome. Strictly read-only, unlike
// BindOperation, which inserts and takes a lease: commerce's recovery runner calls this
// to resolve an ambiguous order, and binding there would fabricate an operation for an
// order that may never have charged.
//
// Returns found=false when no operation exists for the key — evidence the charge was
// never submitted, which is what lets recovery release the claim safely.
func (j *Journal) LookupOperation(ctx context.Context, org uuid.UUID, key string) (Operation, bool, error) {
	var op Operation
	var status sql.NullString
	var factID, orderID, buyerID uuid.NullUUID
	var occurredAt time.Time
	var reqAmount, authAmount, capAmount, confAmount sql.NullInt64
	var reqCurrency, pmRef, provPayRef, provChRef, provState, confCurrency sql.NullString
	var fingerprint string
	err := j.db.QueryRowContext(ctx, `SELECT status,fact_id,occurred_at,order_id,buyer_id,request_amount,request_currency,payment_method_ref,provider_payment_ref,provider_charge_ref,provider_state,authorized_amount,captured_amount,request_fingerprint,confirmed_captured_amount,confirmed_currency,`+sentProviderKey+` FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2`, org, key).
		Scan(&status, &factID, &occurredAt, &orderID, &buyerID, &reqAmount, &reqCurrency, &pmRef, &provPayRef, &provChRef, &provState, &authAmount, &capAmount, &fingerprint, &confAmount, &confCurrency, &op.ProviderKey)
	if errors.Is(err, sql.ErrNoRows) {
		return Operation{}, false, nil
	}
	if err != nil {
		return Operation{}, false, err
	}
	op.Resolved = status.Valid
	op.RequestFingerprint = fingerprint
	op.Status = status.String
	op.FactID = factID.UUID
	op.OccurredAt = occurredAt.UTC().Truncate(time.Microsecond)
	op.OrderID, op.BuyerID = orderID.UUID, buyerID.UUID
	op.RequestAmount, op.RequestCurrency, op.PaymentMethodRef = reqAmount.Int64, reqCurrency.String, pmRef.String
	op.ProviderPaymentRef, op.ProviderChargeRef, op.ProviderState = provPayRef.String, provChRef.String, provState.String
	op.AuthorizedAmount, op.CapturedAmount = authAmount.Int64, capAmount.Int64
	// NULL stays nil. Reading it through .Int64 would turn "no provider confirmation" into
	// "the provider confirmed zero" — the collapse this whole ticket exists to prevent.
	if confAmount.Valid {
		v := confAmount.Int64
		op.ConfirmedCapturedAmount = &v
	}
	op.ConfirmedCurrency = confCurrency.String
	return op, true, nil
}

// CompleteOperation records a charge's terminal result on its bound operation. A capture does not come
// here: CompleteCapture records it together with its facts. The UPDATE
// is guarded on `status IS NULL`, so it writes nothing whenever the row is already resolved
// — and that has TWO causes needing OPPOSITE answers, which is why this re-reads rather
// than either ignoring the miss or failing outright (TKT-298). Both siblings already do
// this: see CompleteCompensation's zero-row branch below, and CompleteRefundLeg.
//
// Until TKT-298 this discarded the result entirely, collapsing both causes onto "success".
// The charge handler then answered 200 with its own status while the row recorded another
// outcome, or none — a lease-expired re-bind racing the original is the reachable path.
func (j *Journal) CompleteOperation(ctx context.Context, org uuid.UUID, key, status string, factID uuid.UUID, prov ProviderResult) error {
	res, err := j.db.ExecContext(ctx, `UPDATE payment_operations SET status=$3,fact_id=$4,provider_payment_ref=NULLIF($5,''),provider_charge_ref=NULLIF($6,''),provider_state=NULLIF($7,''),authorized_amount=$8,captured_amount=$9,confirmed_captured_amount=$10,confirmed_currency=NULLIF($11,''),provider_state_at=now() WHERE organizer_id=$1 AND idempotency_key=$2 AND status IS NULL`, org, key, status, factID, prov.PaymentRef, prov.ChargeRef, prov.State, prov.AuthorizedAmount, prov.CapturedAmount, prov.confirmedAmountArg(), prov.ConfirmedCurrency)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// The BENIGN cause is a concurrent duplicate: two requests both pass the handler's
		// replay short-circuit, both append the same deterministic fact (the journal
		// dedupes them), and both arrive here. One wins on `status IS NULL`. The loser's
		// work is DONE — same fact id, same provider operation — so answering "not
		// completed" would turn a successful duplicate into a 500 and a pointless retry.
		//
		// The DANGEROUS cause is a row that is missing or still unresolved: the caller has
		// appended a payment fact to an append-only journal and believes the money is
		// durably recorded while nothing records it. That must stay an error.
		existing, found, lookupErr := j.LookupOperation(ctx, org, key)
		if lookupErr != nil {
			return lookupErr
		}
		if !found || !existing.Resolved {
			return ErrOperationNotCompleted
		}
		// Resolved, but by a DIFFERENT completion. Converging on a fact id we did not write
		// would report someone else's result as this call's — the charge handler returns
		// its own `status` to the buyer, so it would state an outcome the row contradicts.
		if existing.FactID != factID {
			return fmt.Errorf("%w: already completed under fact %s", ErrOperationNotCompleted, existing.FactID)
		}
		return nil
	}
	return nil
}

// RefuseOperation resolves an operation whose token the provider refused, and appends f, in one
// transaction. false with a nil error means that the guard matched no row and nothing was written.
//
// A refusal proves only that its own attempt had no side effect. So the operation resolves only when
// it has no result, no provider evidence and no second attempt. The lease shows the last one: the
// defaults of migration 0001 set lease_until to exactly occurred_at + 30 seconds, the re-lease in
// BindOperation always moves it later, and MarkStatusAttempt moves that first value earlier. Change
// the default and the predicates together, or no refusal resolves, and read this predicate before you
// add a writer of lease_until or occurred_at.
//
// The UPDATE comes before the append: a journal fact cannot be taken back.
func (j *Journal) RefuseOperation(ctx context.Context, org uuid.UUID, key string, f Fact) (bool, error) {
	f, err := prepareFact(f)
	if err != nil {
		return false, err
	}
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `UPDATE payment_operations SET status='invalid_instrument',fact_id=$3 WHERE organizer_id=$1 AND idempotency_key=$2 AND status IS NULL AND provider_state IS NULL AND lease_until=occurred_at+interval '30 seconds'`, org, key, f.ID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if _, _, err := j.appendTx(ctx, tx, f, nil); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// MarkStatusAttempt records that a status call is about to reach the provider, which can send the
// create again. RefuseOperation then refuses. false with a nil error means that the operation has a
// result, or does not exist: the caller must answer from the records and call nobody.
//
// The mark moves the first lease one microsecond earlier, so it never delays the next charge, and it
// moves no other value. Repeated marks and renewed leases therefore never bring the first value back.
// A new writer of lease_until must keep that: once lease_until is not occurred_at + 30 seconds, it
// must never be that value again.
func (j *Journal) MarkStatusAttempt(ctx context.Context, org uuid.UUID, key string) (bool, error) {
	res, err := j.db.ExecContext(ctx, `UPDATE payment_operations SET lease_until=CASE WHEN lease_until=occurred_at+interval '30 seconds' THEN lease_until-interval '1 microsecond' ELSE lease_until END WHERE organizer_id=$1 AND idempotency_key=$2 AND status IS NULL`, org, key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ErrOperationNotCompleted reports a charge completion that wrote no row and could not be
// explained as a benign duplicate — the operation is missing, still unresolved, or was
// resolved under a different fact (TKT-298). The charge handler answers 500 on it, which is
// correct: a retry is better than a 200 claiming a durability that does not exist.
var ErrOperationNotCompleted = errors.New("payments: operation completion wrote no row")

// RecordProviderState persists provider evidence learned by a Status resolution WITHOUT
// touching the operation's terminal status/fact — those belong to the charge and recovery
// flows. A proven capture goes to CompleteCapture, and comes here only when the operation has no
// settlement plan (ErrNoSettlementPlan). This is what turns a retrieved/replayed provider answer into the durable evidence
// the void/refund state checks read (TKT-114/S2; the S3 recovery slice consumes it).
// Provider-state writes are MONOTONIC: a status answer that raced a completion must not
// regress durable evidence (ai-review B4 — a delayed "authorized" observation overwriting
// "captured" would let a void through on captured money). NULL and "authorized" may
// progress to anything; every other recorded state accepts only an idempotent re-write of
// itself.
// The boolean reports whether the write LANDED: false means the guard blocked a stale
// observation, and the caller must answer from the stored evidence instead of the
// provider result it failed to record (second-pass P2-2).
func (j *Journal) RecordProviderState(ctx context.Context, org uuid.UUID, key string, prov ProviderResult) (bool, error) {
	res, err := j.db.ExecContext(ctx, `UPDATE payment_operations SET provider_payment_ref=COALESCE(NULLIF($3,''),provider_payment_ref),provider_charge_ref=COALESCE(NULLIF($4,''),provider_charge_ref),provider_state=NULLIF($5,''),authorized_amount=$6,captured_amount=$7,confirmed_captured_amount=COALESCE($8,confirmed_captured_amount),confirmed_currency=COALESCE(NULLIF($9,''),confirmed_currency),provider_state_at=now() WHERE organizer_id=$1 AND idempotency_key=$2 AND (provider_state IS NULL OR provider_state='authorized' OR provider_state=$5)`, org, key, prov.PaymentRef, prov.ChargeRef, prov.State, prov.AuthorizedAmount, prov.CapturedAmount, prov.confirmedAmountArg(), prov.ConfirmedCurrency)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// ChargeKey derives the provider idempotency key of a new payment operation from its database identity
// (ADR-032, TKT-702). All organizers share one Stripe account, so the key names the organizer. It is
// used once, when BindOperation inserts the row: later requests send the stored value, so a change of
// this form cannot change the key of an operation that Stripe may already know.
func ChargeKey(org uuid.UUID, key string) string {
	sum := sha256.Sum256([]byte(org.String() + "\x00" + key))
	return "psp-charge-v1:" + hex.EncodeToString(sum[:])
}

// sentProviderKey selects the key that the provider gets for each create of an operation. NULL means that
// the operation was bound before migration 0008, or by an older build, so the provider may already have
// a create under the raw key. Never replace that value: another key could take the money twice.
const sentProviderKey = "COALESCE(provider_idempotency_key,idempotency_key)"

// CompensationKey derives the bounded, versioned provider idempotency key for a
// compensation from its database identity (ADR-032 §Refund; plan-final). Deterministic by
// construction: a crashed compensation that re-binds re-derives the SAME key, so its
// provider call lands on the provider's idempotency layer instead of issuing a second
// void/refund. NUL separators prevent concatenation collisions.
func CompensationKey(org uuid.UUID, sourceKey, kind string) string {
	sum := sha256.Sum256([]byte(org.String() + "\x00" + sourceKey + "\x00" + kind))
	return "psp-comp-v1:" + hex.EncodeToString(sum[:])
}

// Compensation is one durable void/refund attempt against a source operation.
type Compensation struct {
	Kind        string
	ProviderKey string // deterministic provider idempotency key (CompensationKey)
	Status      string // "" until completed; then "voided"/"refunded"
	ProviderRef string // provider compensation reference (re_… for refunds)
	FactID      uuid.UUID
	Amount      int64
	Currency    string
	Completed   bool
	// ConfirmedAmount/ConfirmedCurrency are what the PROVIDER reported returning, as opposed
	// to Amount, which is the basis derived from the operation's durable evidence before the
	// call (TKT-257). nil for a still-bound compensation, for a void (nothing moved on the
	// ledger), and for any compensation completed before migration 0006.
	ConfirmedAmount   *int64
	ConfirmedCurrency string
	// BoundAt is the row's stable creation time. The compensating fact's OccurredAt MUST
	// come from here, not the clock: the fact ID is deterministic and the journal's replay
	// dedupe compares the full canonical fact, so a retry across the append/complete crash
	// boundary must reconstruct byte-identical content (ai-review B1).
	BoundAt time.Time
}

// BindCompensation inserts-or-loads the one compensation row for (org, sourceKey, kind),
// recording the amount/currency evidence the compensation was decided on. The PK makes a
// concurrent duplicate converge on the same row — and therefore the same deterministic
// provider key — so two racing refund calls cannot issue two provider refunds.
// It runs inside a transaction that first takes `SELECT … FOR UPDATE` on the SAME
// payment_operations row BindRefundLeg locks, and that is what makes the whole-vs-partial
// exclusion real rather than a check (TKT-156 ai-review, critical). Two autocommit
// statements — "no legs exist" then "insert the compensation" — leave a window in which a
// partial leg binds between them; both rows then exist, both derive distinct provider
// keys, and the partial amount plus the entire captured amount are both refunded. The
// shared row lock is the only thing that serializes two paths writing different tables.
func (j *Journal) BindCompensation(ctx context.Context, org uuid.UUID, sourceKey, kind string, amount int64, currency string) (Compensation, error) {
	tx, err := j.db.BeginTx(ctx, nil)
	if err != nil {
		return Compensation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM payment_operations WHERE organizer_id=$1 AND idempotency_key=$2 FOR UPDATE`, org, sourceKey).Scan(&exists); err != nil {
		return Compensation{}, err
	}
	// A compensation that already exists RESUMES: the exclusion below must not judge it,
	// because a leg bound afterwards cannot un-make a whole refund already in progress.
	if c, found, err := lookupCompensationTx(ctx, tx, org, sourceKey, kind); err != nil {
		return Compensation{}, err
	} else if found {
		return c, tx.Commit()
	}
	if kind == "refund" {
		var legs int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM payment_refund_legs WHERE organizer_id=$1 AND source_idempotency_key=$2`, org, sourceKey).Scan(&legs); err != nil {
			return Compensation{}, err
		}
		if legs > 0 {
			return Compensation{}, ErrRefundLegsBound
		}
	}
	providerKey := CompensationKey(org, sourceKey, kind)
	if _, err := tx.ExecContext(ctx, `INSERT INTO payment_compensations(organizer_id,source_idempotency_key,kind,provider_idempotency_key,amount,currency) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, org, sourceKey, kind, providerKey, amount, currency); err != nil {
		return Compensation{}, err
	}
	c, found, err := lookupCompensationTx(ctx, tx, org, sourceKey, kind)
	if err != nil {
		return Compensation{}, err
	}
	if !found {
		return Compensation{}, errors.New("compensation row missing after bind")
	}
	return c, tx.Commit()
}

// LookupCompensation reads a compensation row without binding one — the read-only replay
// check (ai-review B5): a completed compensation must answer as a replay BEFORE any
// eligibility re-derivation, whose evidence may legitimately have moved on since.
func (j *Journal) LookupCompensation(ctx context.Context, org uuid.UUID, sourceKey, kind string) (Compensation, bool, error) {
	return lookupCompensationTx(ctx, j.db, org, sourceKey, kind)
}

func lookupCompensationTx(ctx context.Context, q rowQuerier, org uuid.UUID, sourceKey, kind string) (Compensation, bool, error) {
	var c Compensation
	var status, providerRef sql.NullString
	var factID uuid.NullUUID
	var amt, confAmt sql.NullInt64
	var cur, confCur sql.NullString
	var boundAt time.Time
	err := q.QueryRowContext(ctx, `SELECT kind,provider_idempotency_key,status,provider_ref,fact_id,amount,currency,bound_at,confirmed_amount,confirmed_currency FROM payment_compensations WHERE organizer_id=$1 AND source_idempotency_key=$2 AND kind=$3`, org, sourceKey, kind).
		Scan(&c.Kind, &c.ProviderKey, &status, &providerRef, &factID, &amt, &cur, &boundAt, &confAmt, &confCur)
	if errors.Is(err, sql.ErrNoRows) {
		return Compensation{}, false, nil
	}
	if err != nil {
		return Compensation{}, false, err
	}
	c.Status, c.ProviderRef, c.FactID = status.String, providerRef.String, factID.UUID
	c.Amount, c.Currency = amt.Int64, cur.String
	// NULL stays nil — never zero standing in for "no provider confirmation".
	if confAmt.Valid {
		v := confAmt.Int64
		c.ConfirmedAmount = &v
	}
	c.ConfirmedCurrency = confCur.String
	c.Completed = status.Valid
	c.BoundAt = boundAt.UTC().Truncate(time.Microsecond)
	return c, true, nil
}

// RecordCompensationProviderRef persists the provider's compensation reference on a
// still-bound row (a pending refund's re_ — ai-review B3): the next attempt resolves that
// reference instead of re-submitting the refund.
func (j *Journal) RecordCompensationProviderRef(ctx context.Context, org uuid.UUID, sourceKey, kind, providerRef string) error {
	_, err := j.db.ExecContext(ctx, `UPDATE payment_compensations SET provider_ref=$4 WHERE organizer_id=$1 AND source_idempotency_key=$2 AND kind=$3 AND status IS NULL`, org, sourceKey, kind, providerRef)
	return err
}

// CompleteCompensation records the durable provider result and the journalled fact for a
// bound compensation. Only the first completion writes (status IS NULL guard) — a replay
// keeps the original result.
// confirmed carries the provider's own figure (TKT-257). A REFUND must supply it; a VOID
// must not, because nothing moved on the ledger for a provider to confirm.
//
// The invariant lives HERE, not only in the handler that calls this. This method is exported
// and is the persistence boundary for the rule, so a direct caller, a future recovery path,
// or a refactor that reorders the handler could otherwise mark a compensation `refunded`
// with no provider evidence at all — which is precisely the state this ticket exists to make
// unreachable. A guard that only one caller happens to satisfy is a convention, not an
// invariant (ai-review, second pass).
//
// A partial or negative confirmation is REJECTED rather than quietly stored as NULL: an
// amount with no currency is not a money value, and silently discarding it would complete
// the row while dropping the evidence the caller believed it was recording.
func (j *Journal) CompleteCompensation(ctx context.Context, org uuid.UUID, sourceKey, kind, status, providerRef string, factID uuid.UUID, confirmed ConfirmedRefund) error {
	var amount, currency any
	switch kind {
	case "refund":
		if confirmed.Amount <= 0 || !isISOCurrency(confirmed.Currency) {
			return fmt.Errorf("%w: completing a refund requires the provider-confirmed money it returned, got %+v", ErrCompensationNotCompleted, confirmed)
		}
		amount, currency = confirmed.Amount, confirmed.Currency
	case "void":
		if confirmed != (ConfirmedRefund{}) {
			return fmt.Errorf("%w: a void moves no money and must carry no provider confirmation, got %+v", ErrCompensationNotCompleted, confirmed)
		}
	default:
		return fmt.Errorf("%w: unknown compensation kind %q", ErrCompensationNotCompleted, kind)
	}
	res, err := j.db.ExecContext(ctx, `UPDATE payment_compensations SET status=$4,provider_ref=NULLIF($5,''),fact_id=$6,completed_at=now(),confirmed_amount=$7,confirmed_currency=$8 WHERE organizer_id=$1 AND source_idempotency_key=$2 AND kind=$3 AND status IS NULL`, org, sourceKey, kind, status, providerRef, factID, amount, currency)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// Zero rows has TWO causes and they need opposite answers, which is why this re-reads
		// rather than failing outright (ai-review, third pass).
		//
		// The benign one is a CONCURRENT duplicate. The handler short-circuits a completed
		// compensation before calling this, but two requests can both pass that check, both
		// append the deterministic fact (the journal dedupes them), and both arrive here. One
		// UPDATE wins on `status IS NULL`. The loser's work is DONE — same deterministic fact
		// id, same provider operation — so answering "not completed" would turn a successful
		// duplicate into a 500 and a pointless recovery retry.
		//
		// The dangerous one is a row that is missing, or still bound: there the caller has
		// appended a compensating fact to an append-only journal and believes money came back
		// while nothing durable records it. That must stay an error.
		existing, found, lookupErr := lookupCompensationTx(ctx, j.db, org, sourceKey, kind)
		if lookupErr != nil {
			return lookupErr
		}
		if !found || !existing.Completed {
			return ErrCompensationNotCompleted
		}
		// Completed, but by a DIFFERENT completion. Converging on a fact id we did not write
		// would report someone else's result as this call's, so it stays an error.
		if existing.FactID != factID {
			return fmt.Errorf("%w: already completed under fact %s", ErrCompensationNotCompleted, existing.FactID)
		}
		return nil
	}
	return nil
}

// ErrCompensationNotCompleted reports a compensation completion that wrote no row — either
// refused for missing/contradictory provider evidence, or matched nothing.
var ErrCompensationNotCompleted = errors.New("payments: compensation completion wrote no row")

// isISOCurrency matches the shape the schema enforces (`^[A-Z]{3}$`), so a currency the
// database would reject is rejected before the UPDATE rather than by it.
func isISOCurrency(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

func Hex(b []byte) string { return hex.EncodeToString(b) }
