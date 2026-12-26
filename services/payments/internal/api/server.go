package api

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	apispec "ticketing/services/payments/api"
	"ticketing/services/payments/internal/psp"
	"ticketing/services/payments/internal/splits"
	"ticketing/services/payments/internal/store"
	"ticketing/shared/contract"
	"ticketing/shared/httpx"
)

type Server struct {
	journal    *store.Journal
	credential string
	psp        psp.PSP
	// statusReplayRetention bounds each repeated create of an unresolved operation: a status
	// replay without a provider reference (TKT-115), and a charge (TKT-703). It is shorter than
	// the time that the provider keeps an idempotency key (Stripe 24h). 0 means unbounded, for
	// the fake, which keeps keys forever. See statusReplayDeadline and chargeExpired (psp.go)
	// and ADR-032 §Status/replay amendment.
	statusReplayRetention time.Duration
}

// ServerConfig contains every dependency and setting fixed for a server's lifetime.
type ServerConfig struct {
	Journal               *store.Journal
	Credential            string
	Provider              psp.PSP
	StatusReplayRetention time.Duration
}

func New(config ServerConfig) *Server {
	return &Server{
		journal:               config.Journal,
		credential:            config.Credential,
		psp:                   config.Provider,
		statusReplayRetention: config.StatusReplayRetention,
	}
}
func (s *Server) Router(log *slog.Logger, validateResponses bool) http.Handler {
	r := chi.NewRouter()
	r.Get("/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Cache-Control", "public, max-age=300, s-maxage=300")
		_, _ = w.Write(apispec.Spec)
	})
	r.Post("/internal/facts", s.fact)
	r.Post("/internal/charges", s.charge)
	r.Get("/internal/orders/{orderId}/settlement", s.getOrderSettlement)
	r.Get("/internal/operations", s.operation)
	r.Get("/internal/refund-legs", s.refundLeg)
	r.Get("/internal/psp/status", s.pspStatus)
	r.Post("/internal/psp/void", s.pspVoid)
	r.Post("/internal/psp/refund", s.pspRefund)
	r.Post("/internal/psp/partial-refund", s.pspPartialRefund)
	r.Get("/internal/psp/partial-refund/failure-proof", s.pspPartialRefundFailureProof)
	r.Post("/internal/psp/partial-refund/abandon", s.pspPartialRefundAbandon)
	validated, err := contract.RequestValidator(apispec.Spec, r, log, validateResponses)
	if err != nil {
		panic(err)
	}
	return validated
}

var write = httpx.WriteJSONNoStore

func (s *Server) authorized(r *http.Request) bool {
	return httpx.HeaderCredentialMatches(r, httpx.InternalToken, s.credential)
}

// refused answers a rejection whose cause the caller is entitled to read, and
// otherwise a 500 with a static body.
//
// The arms that call it used to echo err.Error() unconditionally. Down each of
// those paths the store returns BOTH hand-written refusals and, from any failing
// statement, a wrapped pgx error naming tables and constraints — so the classifier
// has to live here rather than in a comment claiming only sentinels arrive
// (ai-review S10). store.IsRefusal is the mark; everything else is ours to log.
func refused(w http.ResponseWriter, code int, err error) {
	if store.IsRefusal(err) {
		write(w, code, map[string]string{"error": err.Error()})
		return
	}
	slog.Error("payments store error", "error", err)
	write(w, http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if httpx.DecodeJSON(w, r, v, 1<<20) != nil {
		write(w, 400, map[string]string{"error": "invalid body"})
		return false
	}
	return true
}

// operation reports an already-bound payment operation's recorded outcome. Read-only:
// it never binds, so a recovery pass cannot fabricate an operation for an order that
// never charged. 404 means no operation exists — evidence the charge was never
// submitted, which is what lets commerce release the claim rather than guess.
func (s *Server) operation(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		write(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	org, err := uuid.Parse(r.URL.Query().Get("organizer_id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "valid organizer_id required"})
		return
	}
	key := strings.TrimSpace(r.URL.Query().Get("idempotency_key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "idempotency_key required"})
		return
	}
	op, found, err := s.journal.LookupOperation(r.Context(), org, key)
	if err != nil {
		write(w, 500, map[string]string{"error": "lookup operation"})
		return
	}
	if !found {
		write(w, 404, map[string]string{"error": "operation not found"})
		return
	}
	// occurred_at is returned for EVERY found operation (TKT-115): it is the durable
	// bind time commerce derives the status-replay deadline from — an unresolved
	// operation is exactly the caller that needs it.
	// An explicit map, never the store row: store.Operation carries the provider payment
	// and charge references and the payment-method reference, and marshalling it would put
	// all three on the wire. The response is assembled field by field so that adding one is
	// a deliberate act (ADR-032 §Provider-neutral evidence reads).
	out := map[string]any{"resolved": op.Resolved, "occurred_at": op.OccurredAt}
	// The owner, only on request: an older Commerce reader refuses an unknown member. A row from
	// before migration 0002 has no owner, and a nil UUID must not stand for one (TKT-586).
	if r.URL.Query().Get("include_order_id") == "true" && op.OrderID != uuid.Nil {
		out["order_id"] = op.OrderID
	}
	if op.Resolved {
		out["status"] = op.Status
		out["fact_id"] = op.FactID
	}
	// Amount evidence for a captured operation only (TKT-168). The condition is on the
	// provider state rather than on Resolved: a resolved-but-declined operation moved no
	// money, and answering 0 for it would be indistinguishable from a genuine zero capture.
	//
	// CapturedAmount, never RequestAmount: they are distinct columns and reading the wrong
	// one is a real defect.
	if op.ProviderState == "captured" {
		out["captured_amount"] = op.CapturedAmount
		out["currency"] = op.RequestCurrency
	}
	// The PROVIDER's own figure, published separately and omitted when there is none
	// (TKT-257). The distinction the two fields draw is the point:
	//
	//   captured_amount            — what payments durably recorded for this operation.
	//   confirmed_captured_amount  — what the provider said it moved, checked against the
	//                                request before it was recorded.
	//
	// A row written before migration 0006 has no confirmation and never can, so it is
	// OMITTED rather than answered from captured_amount. Promoting the requested figure to
	// confirmed evidence for those rows would erase the very distinction being added, and
	// would do it silently and permanently. Omission is also why a caller can tell the two
	// classes apart at all — an absent key means "never confirmed", not "confirmed zero".
	if op.ConfirmedCapturedAmount != nil {
		out["confirmed_captured_amount"] = *op.ConfirmedCapturedAmount
		out["confirmed_currency"] = op.ConfirmedCurrency
	}
	if deadline, bounded := statusReplayDeadline(op, s.statusReplayRetention); bounded {
		out["status_replay_deadline_at"] = deadline
	}
	write(w, 200, out)
}

func (s *Server) fact(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		write(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	var f store.Fact
	if !decode(w, r, &f) {
		return
	}
	e, replay, err := s.journal.Append(r.Context(), f)
	if err != nil {
		refused(w, 400, err)
		return
	}
	write(w, 200, map[string]any{"sequence": e.Sequence, "hash": store.Hex(e.EntryHash), "replay": replay})
}

type chargeRequest struct {
	OrderID      uuid.UUID `json:"order_id"`
	OrganizerID  uuid.UUID `json:"organizer_id"`
	BuyerID      uuid.UUID `json:"buyer_id"`
	Amount       int64     `json:"amount"`
	Currency     string    `json:"currency"`
	PaymentToken string    `json:"payment_token"`
	// Settlement is how this capture is attributed (TKT-217). Derived by
	// commerce from the fee snapshot it persisted at reserve time.
	Settlement *settlementPlanRequest `json:"settlement,omitempty"`
}

type settlementPlanRequest struct {
	FaceValue   int64  `json:"face_value"`
	PassedOn    int64  `json:"passed_on"`
	Absorbed    int64  `json:"absorbed"`
	TotalAmount int64  `json:"total_amount"`
	Currency    string `json:"currency"`
	Fees        []struct {
		FeeCode   string `json:"fee_code"`
		Incidence string `json:"incidence"`
		Amount    int64  `json:"amount"`
		Currency  string `json:"currency"`
		Parts     []struct {
			PayeeID           uuid.UUID `json:"payee_id"`
			Kind              string    `json:"kind"`
			DisplayName       string    `json:"display_name"`
			ExternalReference *string   `json:"external_reference,omitempty"`
			ShareBps          int32     `json:"share_bps"`
		} `json:"parts"`
	} `json:"fees"`
}

// toStorePlan maps the wire shape onto the store's plan. The mapping is here
// rather than in the store so the store's types stay free of JSON concerns —
// and so an added wire field cannot silently change settlement semantics.
func (p *settlementPlanRequest) toStorePlan() store.SettlementPlan {
	out := store.SettlementPlan{
		FaceValue: p.FaceValue, PassedOn: p.PassedOn, Absorbed: p.Absorbed,
		TotalAmount: p.TotalAmount, Currency: p.Currency,
	}
	for _, f := range p.Fees {
		line := store.FeeLine{FeeCode: f.FeeCode, Incidence: f.Incidence, Amount: f.Amount,
			Currency: f.Currency, Payees: map[uuid.UUID]store.PayeeRef{}}
		for _, part := range f.Parts {
			line.Shares = append(line.Shares, splits.Share{PayeeID: part.PayeeID, ShareBps: part.ShareBps})
			line.Payees[part.PayeeID] = store.PayeeRef{ID: part.PayeeID, Kind: part.Kind,
				DisplayName: part.DisplayName, ExternalReference: part.ExternalReference}
		}
		out.Fees = append(out.Fees, line)
	}
	return out
}

// writeInvalidPaymentToken answers a token refusal that Payments recorded as the result of the
// operation. Commerce compares both texts exactly (peerevidence.IsChargeRefusal), and the
// ChargeRefusal schema fixes them. A refusal that is not recorded is a 500 (ADR-069).
func writeInvalidPaymentToken(w http.ResponseWriter) {
	write(w, 400, map[string]string{"error": "invalid payment token", "code": "invalid_payment_token"})
}

// writeChargeWindowExpired answers a charge that can no longer go to the provider, because the provider can
// have forgotten its key: the create could then take the money twice (ADR-032, TKT-703). Commerce compares
// both texts exactly (peerevidence.IsChargeWindowExpired), and the ChargeWindowExpired schema fixes them. It
// is not a payment result, so nothing records it: an earlier attempt can have moved money.
func writeChargeWindowExpired(w http.ResponseWriter) {
	write(w, 409, map[string]string{"error": "charge window expired; manual reconciliation required", "code": "charge_window_expired"})
}

// writeResolvedCharge answers a charge from its recorded outcome (TKT-618). Both replay
// points use it: the lookup before plan validation, and the bind after it. A refused token
// replays the coded 400 of its first answer. For every other outcome the body is the stored
// status and fact id with `replay: true` and no `sequence`, and the status code is 402 for a
// decline, 408 for a timeout and 200 for the rest.
func writeResolvedCharge(w http.ResponseWriter, status string, paymentID uuid.UUID) {
	if status == "invalid_instrument" {
		writeInvalidPaymentToken(w)
		return
	}
	code := 200
	if status == "declined" {
		code = 402
	}
	if status == "timeout" {
		code = 408
	}
	write(w, code, map[string]any{"status": status, "payment_id": paymentID, "replay": true})
}

func (s *Server) charge(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		write(w, 401, map[string]string{"error": "unauthorized"})
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return
	}
	var in chargeRequest
	if !decode(w, r, &in) {
		return
	}
	// `Amount <= 0`, not `< 0` (TKT-285). A zero charge used to pass here, bind an operation, reach
	// the provider, and only then be refused by validateConfirmed — leaving a bound operation that
	// could never resolve. Commerce skips the provider for a zero total, so a zero arriving here is
	// a caller defect and is refused before the lookup, the bind and the provider. The contract
	// declares the same bound (`Charge.amount` minimum 1); the validator answers first on the
	// routed endpoint, and this is the guard for a caller that reaches the handler without it.
	// One idea of which currencies exist, shared with the journal
	// (store.SupportedCurrencies). It was a hard-coded "EUR" here against a
	// three-letter check in the journal, so the boundary and the durable record
	// disagreed about the assumption they both rest on (ai-review S13).
	if in.OrderID == uuid.Nil || in.OrganizerID == uuid.Nil || in.BuyerID == uuid.Nil || in.Amount <= 0 || !store.SupportedCurrencies[in.Currency] {
		write(w, 400, map[string]string{"error": "invalid charge"})
		return
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%d\n%s\n%s", in.OrderID, in.BuyerID, in.Amount, in.Currency, in.PaymentToken))))
	// An ALREADY-DECIDED operation is answered from the record, before the plan is
	// looked at. Validating first would make idempotency depend on the settlement
	// plan travelling with every retry, when the plan is not part of the request
	// fingerprint and the stored result is the whole point: a replay of a captured
	// charge must return that capture, not a plan error. The reused-key 409 is
	// checked here too, for the same reason — a different request under the same
	// key is a 409 whatever its plan looks like.
	if prior, found, err := s.journal.LookupOperation(r.Context(), in.OrganizerID, key); err == nil && found {
		if prior.RequestFingerprint != fingerprint {
			write(w, 409, map[string]string{"error": "idempotency key reused with different request"})
			return
		}
		if prior.Resolved {
			writeResolvedCharge(w, prior.Status, prior.FactID)
			return
		}
		// Before the plan and the bind, so an operation that is too old keeps its lease and its settlement
		// digest, and an unusable plan does not hide a stop that is permanent (TKT-703).
		if s.chargeExpired(prior.OccurredAt) {
			writeChargeWindowExpired(w)
			return
		}
	}
	// Build the ledger BEFORE anything durable happens — before the provider is
	// called AND before the operation is bound.
	//
	// Before the provider, because validating afterwards means a charge with an
	// unusable plan gets an error back while the PSP has already taken the money,
	// with no payment.captured fact and no settlement to account for it. The
	// deferred triggers cannot repair that: they govern journal commits, not the
	// outside world.
	//
	// Before BindOperation, because a bound operation is NOT inert. It carries no
	// terminal status, which is the payment_unknown case: commerce's recovery path
	// resolves such an operation against the provider and can complete the order
	// from it. An operation whose plan was rejected is then a capture waiting to
	// happen with no ledger able to record it. The first fix for this finding
	// moved validation ahead of the provider only, and left exactly that hole —
	// two correct-looking orderings, one still wrong.
	//
	// The plan is required unconditionally, before the outcome is known. This
	// costs nothing: the charge path's only success outcome is a capture, so a
	// charge with no usable plan could never have succeeded.
	if in.Settlement == nil {
		write(w, 400, map[string]string{"error": "a charge must carry a settlement plan"})
		return
	}
	plan, err := store.BuildSettlementEntries(in.Settlement.toStorePlan(), in.Amount)
	if err != nil {
		// The plan is our own data being wrong, not the caller's request shape —
		// the same disposition catalog gives a misconfigured rule. The reason is
		// deliberately not returned: it names fee codes and payees, and this
		// response reaches commerce, not an operator.
		write(w, 500, map[string]string{"error": "settlement plan unusable"})
		return
	}
	boundStatus, boundID, occurredAt, providerKey, replay, err := s.journal.BindOperation(r.Context(), in.OrganizerID, key, fingerprint, store.OperationRequest{
		OrderID: in.OrderID, BuyerID: in.BuyerID, Amount: in.Amount, Currency: in.Currency, PaymentMethodRef: in.PaymentToken,
		SettlementDigest: store.PlanDigest(plan),
	})
	if err != nil {
		// Another attempt has the lease. "In progress" advises a repeat, which cannot help an operation that
		// is too old. The first lookup did not stop it: it failed, or the window ended after it.
		var busy store.OperationInProgressError
		if errors.As(err, &busy) && s.chargeExpired(busy.OccurredAt) {
			writeChargeWindowExpired(w)
			return
		}
		refused(w, 409, err)
		return
	}
	if replay {
		writeResolvedCharge(w, boundStatus, boundID)
		return
	}
	// The check that protects the money. It comes after the bind, which can wait for a row lock, and nothing
	// may wait between it and the provider call. The bind already committed, so its new lease, and a
	// settlement digest that it adopted, stay (ADR-032).
	if s.chargeExpired(occurredAt) {
		writeChargeWindowExpired(w)
		return
	}
	result, err := s.psp.Authorize(r.Context(), psp.AuthorizeRequest{
		OrganizerID:    in.OrganizerID.String(),
		OrderID:        in.OrderID.String(),
		BuyerID:        in.BuyerID.String(),
		Amount:         in.Amount,
		Currency:       in.Currency,
		PaymentToken:   in.PaymentToken,
		IdempotencyKey: providerKey,
	})
	if errors.Is(err, psp.ErrInvalidToken) {
		// Only a refusal that is the recorded result of the operation is a 400 (ADR-069). The
		// caller releases the hold on each 400, so none may go out while another request can have
		// moved money, or when the record was not written. A 500 keeps the hold.
		factID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+in.OrganizerID.String()+":"+key+":payment.invalid_instrument"))
		recorded, err := s.journal.RefuseOperation(r.Context(), in.OrganizerID, key, store.Fact{ID: factID, OrganizerID: in.OrganizerID, Type: "payment.invalid_instrument", OccurredAt: occurredAt, BuyerID: in.BuyerID, Amount: in.Amount, Currency: in.Currency, Payload: map[string]string{"order_id": in.OrderID.String()}})
		if err != nil {
			slog.WarnContext(r.Context(), "payments: refusal not stored, or its result is not known",
				"organizer_id", in.OrganizerID, "order_id", in.OrderID)
			write(w, 500, map[string]string{"error": "persist payment result"})
			return
		}
		if !recorded {
			slog.WarnContext(r.Context(), "payments: refused token not recorded: the operation has a result, provider evidence or another attempt",
				"organizer_id", in.OrganizerID, "order_id", in.OrderID)
			write(w, 500, map[string]string{"error": "payment provider error"})
			return
		}
		writeInvalidPaymentToken(w)
		return
	}
	if err != nil {
		// The charge contract declares no gateway-error status (200/400/401/402/408/409/
		// 500); a provider/transport failure is an internal failure to complete, so it maps
		// to 500 like the journal-append failures below. The Stripe slice, which actually
		// calls out to a provider, introduces explicit upstream-failure statuses in the spec.
		write(w, 500, map[string]string{"error": "payment provider error"})
		return
	}
	// Fail closed on a self-contradictory provider result before writing anything to the
	// money journal (e.g. a captured outcome that did not capture). The fake always produces
	// consistent results; a future adapter might not, and the journal must not record an
	// impossible payment.
	if err := result.Validate(); err != nil {
		write(w, 500, map[string]string{"error": "invalid payment outcome"})
		return
	}
	// Fail closed when the provider says it moved something other than what we asked for
	// (TKT-257). BEFORE the outcome switch, not inside its Captured case: that case appends
	// payment.authorized as its first statement, and the journal's trigger forbids UPDATE
	// and DELETE — one premature append is unrecoverable. Placing the refusal here also
	// means no settlement is written, because settlement rides the captured fact's
	// transaction further down (ADR-048).
	//
	// The operation stays BOUND and unresolved, which is exactly the payment_unknown shape:
	// recoverable via /internal/psp/status, never terminal (ADR-016 §Dec3). A provider that
	// captured the wrong amount did move money, so claiming no side effect would be a lie.
	if result.Outcome == psp.Captured && !result.Confirmed.Agrees(in.Amount, in.Currency) {
		write(w, 502, map[string]string{"error": "provider confirmed a different amount than requested"})
		return
	}
	// Derive the journalled fact type, the operation status string and the HTTP code from
	// the normalized PSP outcome ALONE — a single dispatch point, so the authorize append
	// and the terminal fact can never be decided from divergent fields. This preserves the
	// pre-refactor mapping exactly: a captured success appends payment.authorized first,
	// decline/timeout append a single terminal fact, HTTP codes unchanged (200/402/408).
	var status, factType string
	var code int
	// Provider evidence persisted with the completion: references and the amounts the
	// normalized outcome proves. This is the durable basis the compensation endpoints'
	// state checks read (void needs authorized-uncaptured, refund needs captured money).
	prov := store.ProviderResult{PaymentRef: result.ProviderRef, ChargeRef: result.ProviderChargeRef}
	switch result.Outcome {
	case psp.Captured:
		// Captured is authorize-then-capture: append payment.authorized first, from this
		// case, not a separate boolean guard (Validate has proven Authorized && Captured).
		authorizedID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+in.OrganizerID.String()+":"+key+":payment.authorized"))
		if _, _, err := s.journal.Append(r.Context(), store.Fact{ID: authorizedID, OrganizerID: in.OrganizerID, Type: "payment.authorized", OccurredAt: occurredAt, BuyerID: in.BuyerID, Amount: in.Amount, Currency: in.Currency, Payload: map[string]string{"order_id": in.OrderID.String()}}); err != nil {
			write(w, 500, map[string]string{"error": "journal append failed"})
			return
		}
		status, factType, code = "captured", "payment.captured", 200
		prov.State, prov.AuthorizedAmount, prov.CapturedAmount = "captured", in.Amount, in.Amount
		// The provider's OWN figure, recorded beside the request-derived columns rather
		// than replacing them (TKT-257). The guard above has already proven the two agree,
		// so this is not a second source of truth — it is the evidence that the agreement
		// was checked at all, and it is what lets a read say "the provider confirmed this"
		// instead of "we asked for this". A pre-migration row has no such evidence and
		// answers absent, permanently.
		prov.ConfirmedCapturedAmount = &result.Confirmed.Amount
		prov.ConfirmedCurrency = result.Confirmed.Currency
	case psp.Declined:
		status, factType, code = "declined", "payment.declined", 402
		prov.State = "declined"
	case psp.Timeout:
		status, factType, code = "timeout", "payment.timeout", 408
		prov.State = "timeout"
	default:
		// Authorized-only and Unknown are structurally valid (Validate accepts them) but the
		// charge path only produces captured/declined/timeout, so they fail closed here.
		// The S2 Stripe adapter satisfies this by CAPTURING INTERNALLY on the charge path
		// (Authorize returns Captured, never Authorized — plan-final F2), and a transport
		// failure surfaces as err != nil above, so this default stays unreachable on the
		// happy path. The bound-but-incomplete operation a 500 leaves behind is exactly the
		// payment_unknown case, now resolvable via GET /internal/psp/status (replay-safe).
		write(w, 500, map[string]string{"error": "unsupported payment outcome"})
		return
	}
	factID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("payment:"+in.OrganizerID.String()+":"+key+":"+factType))
	// Settlement rides the captured fact's transaction (ADR-048). Only a capture
	// settles, and `settlement` is nil for every other outcome: a decline or a
	// timeout moved no money, so there is nothing to attribute.
	var settlement []store.SettlementEntry
	if factType == "payment.captured" {
		settlement = plan
	}
	e, replay, err := s.journal.AppendWithSettlement(r.Context(), store.Fact{ID: factID, OrganizerID: in.OrganizerID, Type: factType, OccurredAt: occurredAt, BuyerID: in.BuyerID, Amount: in.Amount, Currency: in.Currency, Payload: map[string]string{"order_id": in.OrderID.String()}}, settlement)
	if err != nil {
		write(w, 500, map[string]string{"error": "journal append failed"})
		return
	}
	if err := s.journal.CompleteOperation(r.Context(), in.OrganizerID, key, status, factID, prov); err != nil {
		write(w, 500, map[string]string{"error": "persist payment result"})
		return
	}
	write(w, code, map[string]any{"status": status, "payment_id": factID, "sequence": e.Sequence, "replay": replay})
}
