package api

// The reservation: decode, replay, quote, hold and record. Checkout is in server.go.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/peercred"
	commercestore "ticketing/services/commerce/internal/store"
)

type reserveRequest struct {
	OrganizerID  uuid.UUID `json:"organizer_id"`
	TicketTypeID uuid.UUID `json:"ticket_type_id"`
	Quantity     int32     `json:"quantity"`
	// SeatIdentities makes this a SEATED reservation (TKT-173) and is mutually
	// exclusive with Quantity. Forwarded to inventory verbatim: canonicalisation
	// (sort + de-duplicate) is inventory's, because its idempotency fingerprint is
	// computed over the canonical form and a second canonicaliser here would be a
	// second definition of "the same request".
	SeatIdentities []string `json:"seat_identities,omitempty"`
	// ChannelCode selects which fee rules (TKT-215 / ADR-046 §4) and, since
	// TKT-237, which PRICE rules apply. A POINTER, not a string: nil is the
	// default/public context in which only channel-agnostic rules are eligible, and
	// that is NOT the same as a caller sending an empty channel. Omitting it is not
	// a wildcard.
	//
	// IT CANNOT BE SET BY A PUBLIC CALLER (TKT-248, ADR-060). `channel_code` is gone
	// from ReservationCreate, so a public body naming one is refused by the contract
	// and again by reserveWithScope below. The field survives on this struct because
	// the PARTNER path fills it -- from the credential, never from a body -- and both
	// paths share one reserve implementation.
	//
	// The history, because the shape of the fix matters more than the fix:
	//
	// TKT-240 tried to close the commerce->inventory seam by forwarding the channel
	// here, and the closure was REVERTED after its own adversarial review. Forwarding
	// is necessary but not sufficient while the route is UNAUTHENTICATED and takes
	// the channel from the body: it lets any caller name a reseller's channel and
	// consume its allocation with no credential -- executed and confirmed, not
	// theorised. TKT-246 then closed the inventory half by making the allocation say
	// who may sell it, judged under the pool row lock (ADR-064's requires_code
	// shape), and left the PRICING half open because forwarding a body-supplied
	// channel was still the same bypass.
	//
	// TKT-248 closed that half by removing the capability rather than checking it:
	// with no field, there is no body-supplied channel to price on. A channelled sale
	// now exists only behind a credential.
	//
	// Do not re-add this field to the public contract -- see channel_seam_test.go,
	// which pins the route as channel-free, and ADR-060.
	ChannelCode *string `json:"channel_code,omitempty"`
}

// seated reports whether this request is for named seats. The XOR itself is checked
// separately — this only answers which branch a valid request took.
func (in reserveRequest) seated() bool { return len(in.SeatIdentities) > 0 }

// canonicalSeatSet mirrors inventory's canonicalSeats — trim, de-duplicate, sort —
// for two local purposes, neither of which is rewriting the request. Commerce
// forwards the caller's array verbatim; inventory owns canonicalisation because its
// idempotency fingerprint is computed over its own canonical form, and a second
// authority for "the same request" is how two services quietly disagree.
//
// The two purposes:
//
//   - PRICING. Rules can be quantity-tiered (ADR-036), so resolving "3 seats" for a
//     request of [A,A,B] would quote a tier the buyer never reaches.
//   - IDEMPOTENT TERMS. Same key, different seats must be refused, and comparing
//     counts alone does not do it: [1,2] and [2,3] are both two seats, and the replay
//     would answer with the ORIGINAL claim's seats while the caller asked for
//     different ones. Caught end to end by TestSeatedReservationAndCheckout.
//
// Because this mirrors rather than delegates, the claimed set is verified against it
// after the call — so the two canonicalisations agreeing is an assertion, not an
// assumption.
func (in reserveRequest) canonicalSeatSet() []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in.SeatIdentities))
	for _, seat := range in.SeatIdentities {
		seat = strings.TrimSpace(seat)
		if _, dup := seen[seat]; dup {
			continue
		}
		seen[seat] = struct{}{}
		out = append(out, seat)
	}
	sort.Strings(out)
	return out
}

// units is how many tickets this request is FOR — the number priced against.
func (in reserveRequest) units() int32 {
	if !in.seated() {
		return in.Quantity
	}
	return int32(len(in.canonicalSeatSet()))
}

// uniqueSeats reports whether a forwarded identity list has no repeats. Weaker than
// subsetOf on purpose: an orphaned-seat list is NOT drawn from the request.
func uniqueSeats(seats []string) bool {
	seen := make(map[string]struct{}, len(seats))
	for _, s := range seats {
		if strings.TrimSpace(s) == "" || len(s) > 200 {
			return false
		}
		if _, dup := seen[s]; dup {
			return false
		}
		seen[s] = struct{}{}
	}
	return true
}

// disjointFrom reports that none of got appears in want. An orphaned seat is by
// definition one the buyer did NOT request.
func disjointFrom(got, want []string) bool {
	asked := make(map[string]struct{}, len(want))
	for _, s := range want {
		asked[s] = struct{}{}
	}
	for _, s := range got {
		if _, ok := asked[s]; ok {
			return false
		}
	}
	return true
}

// subsetOf reports whether every identity in got appears in want, with no duplicates.
// want is canonical (sorted, de-duplicated); got is whatever the far service sent.
func subsetOf(got, want []string) bool {
	allowed := make(map[string]struct{}, len(want))
	for _, seat := range want {
		allowed[seat] = struct{}{}
	}
	for _, seat := range got {
		if _, ok := allowed[seat]; !ok {
			return false
		}
		delete(allowed, seat) // a repeat is not a subset either
	}
	return true
}

// sameSeats reports whether a persisted (already canonical) set is the set this
// request names.
func sameSeats(persisted, requested []string) bool {
	if len(persisted) != len(requested) {
		return false
	}
	for i := range persisted {
		if persisted[i] != requested[i] {
			return false
		}
	}
	return true
}

// validReservationShape enforces the exactly-one-of rule in Go, independently of the
// contract's minProperties/maxProperties expression of it. Two enforcers on purpose:
// the schema is what a client reads, and this is what protects a handler invoked
// directly (every commerce handler test does exactly that). "Both" is the dangerous
// input — a handler that silently preferred one would charge for a quantity while
// claiming seats, or the reverse.
func validReservationShape(in reserveRequest) bool {
	if in.OrganizerID == uuid.Nil || in.TicketTypeID == uuid.Nil {
		return false
	}
	hasQty, hasSeats := in.Quantity != 0, len(in.SeatIdentities) > 0
	if hasQty == hasSeats {
		return false // both, or neither
	}
	if hasSeats {
		if len(in.SeatIdentities) > 50 {
			return false
		}
		for _, seat := range in.SeatIdentities {
			if strings.TrimSpace(seat) == "" || len(seat) > 200 {
				return false
			}
		}
		return true
	}
	return in.Quantity >= 1 && in.Quantity <= 50
}

// addSellerScope puts the AUTHENTICATED channel and reseller on an inventory hold
// body, and is the single place a channel may reach inventory (TKT-246).
//
// It takes a *partnerScope, not a channel string, and that signature is the guard.
// The channel inventory acts on can only come from a credential, because that is the
// only thing this function accepts -- there is no argument to pass a body field in.
//
// WHY THE PUBLIC ROUTE FORWARDS NOTHING. `POST /reservations` is unauthenticated and
// takes channel_code from the request body. TKT-240 forwarded that value and was
// reverted: any caller could then name a reseller's channel and consume its
// allocation with no credential (executed, not argued). Binding allocations to a
// seller does not rescue the public forward either, because every allocation that
// exists today is UNBOUND and an unbound allocation admits anyone -- so on the day
// this ships the bypass would be live for exactly the allocations it is meant to
// protect. The public route is therefore kept unable to reach the decision at all.
//
// The residual was: a public sale naming a reseller channel still PRICES under that
// channel's fee rules while consuming public stock -- a fee-attribution defect, not
// an inventory-theft one, since moving inventory already required a credential.
// (This comment said "TKT-247's", which was wrong: TKT-247 is a scanner-device
// flake. It was TKT-248's.)
//
// CLOSED by TKT-248 / ADR-060, and closed by removing the capability rather than
// checking it: `channel_code` no longer exists on ReservationCreate, so a public
// caller cannot name a channel at all. A channel now reaches pricing only from an
// authenticated partner credential -- which is also why this function's nil-scope
// early return is the whole public story.
func addSellerScope(body map[string]any, scope *partnerScope) {
	if scope == nil {
		return
	}
	body["channel"] = scope.ChannelCode
	body["reseller_id"] = scope.ResellerID
}

// holdEndpoint picks WHICH inventory hold route a request goes to, and returns the credential
// kind of that route (TKT-246, ai-review pass 3).
//
// A hold naming a reseller goes to `/internal/holds`, with the service credential. The
// public `POST /holds` does not accept `reseller_id` at all — its contract refuses the
// field and its handler passes uuid.Nil regardless — because that route is proxied to
// the edge, and an authorization input taken from an unauthenticated body is the exact
// defect TKT-240 was reverted for.
//
// Returned as a pair rather than set at each call site: there are two GA hold paths
// (first attempt, persisted replay), and the previous two rounds of this ticket were both
// defects of one path being updated and the others not. An exchange target does not come
// here: it always uses the internal route (TKT-699).
func holdEndpoint(base string, body map[string]any) (string, peercred.Kind) {
	if _, named := body["reseller_id"]; named {
		return base + "/internal/holds", peercred.Internal
	}
	return base + "/holds", peercred.None
}

// publicGASoldOut reports whether inventory refused a PUBLIC GA hold as a sellout
// (TKT-341, ADR-082). Every predicate must hold, and each one has its own test:
//
//   - scope == nil: a partner reserve keeps the uniform 409 its contract promises
//     (/partners/reservations). Inventory never sends `sold_out` for a channelled
//     hold, so this is commerce's own guard, not a duplicate of inventory's.
//   - err == nil: redundant today, and kept as a defence. call() returns a nil body
//     with any error (httpx.ReadResponseBody) and status 0 on a transport error, so
//     the two predicates below already refuse every errored call.
//   - status 409: the code counts only on inventory's capacity refusal.
//   - the whole body decodes, `error` is a string and `code` is exactly "sold_out".
//     A malformed body, or a body of another shape, is not evidence of a sellout.
//
// The caller calls this only on the GA path; a seated refusal keeps its own mapping.
func publicGASoldOut(scope *partnerScope, err error, status int, body []byte) bool {
	if scope != nil || err != nil || status != http.StatusConflict {
		return false
	}
	var refusal struct {
		Error *string `json:"error"`
		Code  *string `json:"code"`
	}
	if json.Unmarshal(body, &refusal) != nil || refusal.Error == nil || refusal.Code == nil {
		return false
	}
	return *refusal.Code == "sold_out"
}

// writeSoldOut answers a public GA sellout. The body is static: inventory's message
// and any extra field never reach a public caller.
func writeSoldOut(w http.ResponseWriter) {
	write(w, http.StatusConflict, map[string]string{"error": "sold out", "code": "sold_out"})
}

// seatedHoldSpent reports whether inventory refused a SEATED hold because the claim
// under this key is spent: elapsed, released or already expired (TKT-654). Every
// predicate must hold:
//
//   - err == nil: a defence. call() returns a nil body with any error
//     (httpx.ReadResponseBody) and status 0 on a transport error, so the two
//     predicates below already refuse every errored call. Only the direct helper
//     subtest proves this predicate. Passing err at the two call sites is wiring that
//     no HTTP-tier test can tell apart today, for the reason publicGASoldOut gives.
//   - status 409: the code counts only on inventory's conflict refusal. A 503
//     pin_unavailable keeps the hold live and is not spent.
//   - the whole body decodes, `error` is a string and `code` is a string.
//     A malformed body, or a body of another shape, is not evidence of a spent key.
//     The Code nil check is nil safety for the comparison below.
//   - the code is exactly "hold_spent": no case folding and no trimming.
//
// Only seatedInventoryRefusal calls it. The GA and partner paths never forward the code.
func seatedHoldSpent(err error, status int, body []byte) bool {
	if err != nil || status != http.StatusConflict {
		return false
	}
	var refusal struct {
		Error *string `json:"error"`
		Code  *string `json:"code"`
	}
	if json.Unmarshal(body, &refusal) != nil || refusal.Error == nil || refusal.Code == nil {
		return false
	}
	return *refusal.Code == "hold_spent"
}

// reservationID derives the reservation a given idempotency key names.
//
// organizer + key for a public sale, and organizer + RESELLER + key for a partner one
// (TKT-246). Without the reseller segment, two partners of the same organizer that
// happened to choose the same key derived the SAME id, and the second received the
// first's reservation -- another reseller's buyer, seats and money, attributed to
// them. Keys are caller-chosen and frequently sequential ("1", "order-1"), so that is
// a collision waiting rather than an attack.
//
// The public basis is unchanged BYTE FOR BYTE, and must stay so: every reservation
// that exists was written under it, so a caller mid-retry would otherwise derive a new
// id, miss its persisted row and place a SECOND hold. The reseller segment is only
// ever added for a scope that did not exist before this ticket, so no existing row
// changes identity.
//
// A function rather than an expression at the call site so the test asserts THIS
// derivation instead of re-implementing it — a test that recomputes the rule it is
// checking passes whatever the code does (AGENTS.md).
func reservationID(org uuid.UUID, key string, scope *partnerScope) uuid.UUID {
	basis := "reservation:" + org.String() + ":" + key
	if scope != nil {
		basis = "reservation:" + org.String() + ":" + scope.ResellerID.String() + ":" + key
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(basis))
}

// reserve is the PUBLIC, unauthenticated reserve. It carries no seller identity,
// and therefore forwards no channel to inventory -- see reserveWithScope.
func (s *Server) reserve(w http.ResponseWriter, r *http.Request) {
	s.reserveWithScope(w, r, nil)
}

// reserveWithScope is the one reserve implementation. `scope` is nil for the public
// route and the authenticated reseller for the partner route (TKT-246).
//
// ONE implementation, deliberately. The alternative -- a second partner-shaped
// reserve beside this one -- is how the replay path and the exchange target came to
// omit the channel in the first place: TKT-240's post-mortem named "every layer
// reasoned about the path being changed" as the root cause. A fork here would mean
// every future fix to pricing, fees, idempotency or seat handling has two homes and
// one of them will be missed.
//
// The scope is the ONLY source of channel and reseller for a partner sale. Nothing
// downstream reads in.ChannelCode for the inventory hold; see addSellerScope.
//
// The order of the steps is the design. The stored row comes before any price: a replay
// answers from what was persisted and never calls catalog, which is what makes "the price you
// were quoted is the price you are charged" true across a retry. The price and the fees come
// before the hold, so that a refusal there leaves no hold behind. Each step that returns false
// has already answered.
func (s *Server) reserveWithScope(w http.ResponseWriter, r *http.Request, scope *partnerScope) {
	key, in, ok := decodeReservation(w, r, scope)
	if !ok {
		return
	}
	id := reservationID(in.OrganizerID, key, scope)
	if s.db != nil {
		stored, err := s.storedReservation(r.Context(), id, in.OrganizerID)
		if err == nil {
			s.replayReservation(w, r, key, in, scope, stored)
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			// 500, not 503: createReservation does not declare 503, and an
			// undeclared status is an outage under the response validator.
			write(w, 500, map[string]string{"error": "persist reservation"})
			return
		}
	}
	quote, ok := s.quoteReservation(w, r, in)
	if !ok {
		return
	}
	hold, ok := s.holdReservation(w, r, key, in, scope, quote)
	if !ok {
		return
	}
	s.recordReservation(w, r, id, in, quote, hold)
}

// decodeReservation reads the request and decides who sells. On false it has answered.
func decodeReservation(w http.ResponseWriter, r *http.Request, scope *partnerScope) (string, reserveRequest, bool) {
	var in reserveRequest
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	// The key goes to Inventory without a change, and the partner route reaches the internal hold there. So this is the
	// only place that can refuse the key of an exchange target for a partner (TKT-699, ADR-024 §Decision 10). The answer
	// is static and comes before every read. It also comes before the length check: the contract counts
	// characters and len counts bytes, so a long key with the prefix can pass the contract.
	if commercestore.ReservedReservationKey(key) {
		write(w, 400, map[string]string{"error": "Idempotency-Key uses a reserved prefix", "code": "reserved_idempotency_key"})
		return "", in, false
	}
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return "", in, false
	}
	if !decode(w, r, &in) {
		return "", in, false
	}
	if scope != nil {
		// The credential is scoped to ONE organizer (ADR-056). organizer_id stays in
		// the body because the shared path needs it, so it is COMPARED here rather
		// than trusted -- the same reasoning as the channel, one tenant up. Refusing
		// rather than overwriting: silently rewriting the caller's organizer would
		// answer a question they did not ask.
		if in.OrganizerID != scope.OrganizerID {
			write(w, 403, map[string]string{"error": "credential is not scoped to this organizer"})
			return "", in, false
		}
		// A partner's channel comes from its credential and NOTHING else. Overwriting
		// rather than rejecting a body value because the contract already refuses the
		// field (additionalProperties: false) -- this is the second line of defence
		// for the day that contract is edited, and it must not depend on the first.
		channel := scope.ChannelCode
		in.ChannelCode = &channel
	} else if in.ChannelCode != nil {
		// A PUBLIC caller may not name a channel at all (TKT-248, ADR-060).
		//
		// The real guard is that the field no longer exists on ReservationCreate,
		// so with `additionalProperties: false` the contract refuses it at the edge
		// and it is UNSUBMITTABLE rather than validated. This is the second line of
		// defence, for the day that contract is edited -- the same reasoning as the
		// partner overwrite above, and it must not depend on the first.
		//
		// Why it is refused rather than silently cleared: this route is
		// unauthenticated, and catalog resolves BOTH fee rules (ADR-046 §4) and,
		// since TKT-237, PRICE rules on the channel. So a body-supplied channel is a
		// caller choosing their own price basis, and an `absorbed` fee rule makes
		// that a smaller charge with the organizer eating the difference -- a
		// revenue leak, not a reporting artifact. Clearing it silently would price
		// them correctly while telling them nothing; a partner integrator who lost
		// their credential would then be quietly under-billed instead of told.
		write(w, 400, map[string]string{"error": "channel_code is not accepted on a public reservation"})
		return "", in, false
	}
	if !validReservationShape(in) {
		write(w, 400, map[string]string{"error": "invalid reservation"})
		return "", in, false
	}
	return key, in, true
}

// storedReservation is one reservation row, as the replay and the lost insert read it.
type storedReservation struct {
	ID, Hold, Buyer, Slot, TicketType uuid.UUID
	Quantity                          int32
	Unit, Total, Face                 int64
	Currency                          string
	Channel                           *string
	Seats                             []string // nil for a GA reservation
	FeeSnapshot                       []byte   // nil for a fee-free reservation
}

// storedReservation gives sql.ErrNoRows when the organizer has no such reservation.
func (s *Server) storedReservation(ctx context.Context, id, organizer uuid.UUID) (storedReservation, error) {
	row := storedReservation{ID: id}
	var seats []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT hold_id,buyer_id,slot_id,ticket_type_id,quantity,unit_amount,total_amount,face_value_amount,currency,seat_identities,fee_resolution_snapshot,channel_code
		 FROM reservations WHERE id=$1 AND organizer_id=$2`, id, organizer).
		Scan(&row.Hold, &row.Buyer, &row.Slot, &row.TicketType, &row.Quantity, &row.Unit, &row.Total, &row.Face, &row.Currency, &seats, &row.FeeSnapshot, &row.Channel)
	if err == nil && seats != nil {
		err = json.Unmarshal(seats, &row.Seats)
	}
	return row, err
}

// sameTerms refuses a key that was reused for something else. The channel and the SET of seats
// are terms too, not only the count: see the comparison in catalog_fees.go.
func (row storedReservation) sameTerms(in reserveRequest) bool {
	return sameTerms(in, row.Quantity, row.TicketType, row.Channel, row.Seats)
}

// replayReservation answers a request whose key already has a reservation.
//
// Inventory fingerprints its idempotency over the request. So the replay sends the PERSISTED
// amount and the PERSISTED seats, which are the canonical set: today's price after a rule
// change, or the seats as typed, would be refused as a conflicting request. The answer gives
// the same hold, and its expiry is what the caller needs on a retry.
//
// The replay also carries the seller scope of the first attempt (TKT-246). It comes from the
// SCOPE and not from the row. The two agree by construction: the id derivation includes the
// reseller, so a scope that found this row is the scope that wrote it.
func (s *Server) replayReservation(w http.ResponseWriter, r *http.Request, key string, in reserveRequest, scope *partnerScope, stored storedReservation) {
	if !stored.sameTerms(in) {
		write(w, 409, map[string]string{"error": "idempotency key reused with different terms"})
		return
	}
	code, body, err := s.requestHold(r.Context(), key, scope, holdTerms{Organizer: in.OrganizerID, Slot: stored.Slot,
		TicketType: stored.TicketType, Quantity: stored.Quantity, Seats: stored.Seats, Unit: stored.Unit, Currency: stored.Currency})
	if err != nil || (code != 200 && code != 201) {
		// Inventory replays an existing claim before any capacity arithmetic and never deletes a
		// claim, so real inventory cannot answer `sold_out` here today. That depends on there
		// being no claim purge, so the case stays.
		refuseHold(w, scope, stored.Seats, err, code, body)
		return
	}
	var hold inventoryHold
	if json.Unmarshal(body, &hold) != nil {
		write(w, 502, map[string]string{"error": "invalid inventory response"})
		return
	}
	// A different hold under the same key means the two sides disagree
	// about what this reservation is. Fail rather than answer.
	if hold.ID != stored.Hold {
		write(w, 409, map[string]string{"error": "hold no longer matches the reservation"})
		return
	}
	// Every field from the stored row, except the expiry and server time,
	// which come from the Inventory replay.
	writeStoredReservation(w, storedReservationReply{
		ReservationID: stored.ID, HoldID: stored.Hold, BuyerID: stored.Buyer,
		Amount: stored.Total, FaceValue: stored.Face, Currency: stored.Currency,
		ExpiresAt: hold.ExpiresAt, ServerTime: hold.ServerTime,
		Seats: stored.Seats, FeeSnapshot: stored.FeeSnapshot,
	})
}

// reservationQuote is what catalog resolved for one request, before any hold.
type reservationQuote struct {
	price priceResolution
	fees  feeResolution
}

// quoteReservation resolves the price and the fees. On false it has answered.
//
// The price comes from catalog's RULE RESOLUTION, not from the ticket type's
// raw column (TKT-153 / ADR-036 §6). One read: it carries the organizer, the
// slot, the money and the provenance together.
//
// Every failure here aborts BEFORE inventory. "No rule matched" is not a
// failure — it is a successful resolution answering with the base price, and
// that distinction is the whole point of the fail-closed rule (ADR-028): a
// silent fall back to the base price would sell at the wrong price and look
// like nothing happened.
func (s *Server) quoteReservation(w http.ResponseWriter, r *http.Request, in reserveRequest) (reservationQuote, bool) {
	var quote reservationQuote
	resolution, err := s.resolveTicketTypePrice(r.Context(), in.TicketTypeID, in.OrganizerID, in.units(), in.ChannelCode)
	if err != nil {
		if errors.Is(err, errResolveUnavailable) {
			write(w, 502, map[string]string{"error": "catalog unavailable"})
			return quote, false
		}
		write(w, 500, map[string]string{"error": "price resolution unusable"})
		return quote, false
	}
	// Fees, on the same terms and for the same reasons (TKT-215 / ADR-046). This
	// read happens BEFORE the hold so that a document we cannot store or trust
	// aborts while there is nothing to orphan -- the lesson TKT-153 encoded for
	// the price snapshot. "No rule matched" is a successful resolution with an
	// empty fee set; it is not a failure and must never be conflated with one.
	fees, err := s.resolveTicketTypeFees(r.Context(), in.TicketTypeID, in.OrganizerID,
		resolution.PerformanceID, in.ChannelCode)
	if err != nil {
		if errors.Is(err, errResolveUnavailable) {
			write(w, 502, map[string]string{"error": "catalog unavailable"})
			return quote, false
		}
		write(w, 500, map[string]string{"error": "fee resolution unusable"})
		return quote, false
	}
	if fees.Currency != resolution.ResolvedPrice.Currency {
		// A fee in a different currency from the thing it is a fee on cannot be
		// added to it. Catalog validates this against the ticket type; commerce
		// checks it against the price it is actually charging.
		write(w, 500, map[string]string{"error": "fee resolution unusable"})
		return quote, false
	}
	// Prove the ARITHMETIC fits before the hold, not just the document
	// (TKT-215 ai-review, [high]). A perfectly valid rule — catalog bounds a fee
	// amount at the same Money cap a price uses — can still overflow when
	// multiplied by quantity, and doing that check after the hold answered 400
	// with a hold left behind: an orphan, and a buyer told their order was
	// malformed by their own request.
	//
	// The REQUESTED quantity is the right basis to check, and that is not an
	// approximation: every fee basis is non-decreasing in quantity, and inventory
	// can only ever REDUCE the count (seated canonicalisation de-duplicates, it
	// never invents a seat). So a composition that fits at the requested quantity
	// fits at the canonical one, and this check is a sound upper bound rather
	// than a guess.
	if err := checkCompositionFits(fees.Fees, price(resolution.ResolvedPrice), resolution.total(in.units()), in.units()); err != nil {
		write(w, 400, map[string]string{"error": "order total out of range"})
		return quote, false
	}
	return reservationQuote{price: resolution, fees: fees}, true
}

// holdTerms is what Commerce asks Inventory to hold: named seats, or a quantity when Seats is empty.
type holdTerms struct {
	Organizer, Slot, TicketType uuid.UUID
	Quantity                    int32
	Seats                       []string
	Unit                        int64
	Currency                    string
}

// inventoryHold is Inventory's answer to a hold. Seats and Quantity describe a seated claim.
type inventoryHold struct {
	ID         uuid.UUID `json:"hold_id"`
	ExpiresAt  time.Time `json:"expires_at"`
	ServerTime time.Time `json:"server_time"`
	Seats      []string  `json:"seats"`
	Quantity   int32     `json:"quantity"`
}

// requestHold is the one hold request, for a new reservation and for a replay. A seated hold
// carries no seller scope and goes to the public seated route. A quantity hold carries the
// scope, and a reseller-bearing one goes to the INTERNAL route with the service credential.
func (s *Server) requestHold(ctx context.Context, key string, scope *partnerScope, t holdTerms) (int, []byte, error) {
	body := map[string]any{"organizer_id": t.Organizer, "slot_id": t.Slot, "ticket_type_id": t.TicketType,
		"unit_amount": t.Unit, "currency": t.Currency}
	if len(t.Seats) > 0 {
		body["seat_identities"] = t.Seats
		return s.call(ctx, http.MethodPost, s.inventoryURL+"/holds/seats", key, body, peercred.None)
	}
	body["quantity"] = t.Quantity
	addSellerScope(body, scope)
	url, kind := holdEndpoint(s.inventoryURL, body)
	return s.call(ctx, http.MethodPost, url, key, body, kind)
}

// refuseHold answers a refused hold. A public GA sellout keeps its code (TKT-341, ADR-082).
func refuseHold(w http.ResponseWriter, scope *partnerScope, seats []string, err error, code int, body []byte) {
	if len(seats) > 0 {
		seatedInventoryRefusal(w, err, code, body, seats)
		return
	}
	if publicGASoldOut(scope, err, code, body) {
		writeSoldOut(w)
		return
	}
	write(w, 409, map[string]string{"error": "inventory unavailable"})
}

// holdReservation takes a new hold at the quoted price. On false it has answered.
//
// The CLAIM is authoritative for what was reserved, not the request. Inventory
// canonicalises (sorts, de-duplicates), so a request naming the same seat twice
// claims one seat — and the money must follow the claim or the buyer is charged
// for a seat nobody holds. The hold that this returns always has the claimed quantity.
func (s *Server) holdReservation(w http.ResponseWriter, r *http.Request, key string, in reserveRequest, scope *partnerScope, quote reservationQuote) (inventoryHold, bool) {
	var hold inventoryHold
	code, body, err := s.requestHold(r.Context(), key, scope, holdTerms{Organizer: in.OrganizerID, Slot: quote.price.PerformanceID,
		TicketType: in.TicketTypeID, Quantity: in.Quantity, Seats: in.SeatIdentities,
		Unit: quote.price.ResolvedPrice.Amount, Currency: quote.price.ResolvedPrice.Currency})
	if err != nil || (code != 200 && code != 201) {
		// A GA quantity claim against a SEATED pool is refused by inventory under
		// the pool row lock (store.go: kind == "seated" -> ErrPoolKindMismatch),
		// and that refusal is worth keeping distinguishable here (TKT-240).
		// Flattening it into "inventory unavailable" tells a caller to retry, and
		// this is the one 409 that will never succeed however long they wait: the
		// pool sells seat by seat and a quantity claim can never fit it.
		//
		// It matters most on the partner surface, where the caller is a machine
		// with a retry loop, and where the honest answer also has to say that a
		// seated claim carries no channel at all -- so this refusal cites TKT-176
		// rather than implying the partner could hold seats some other way.
		if !in.seated() && bytes.Contains(body, []byte("claim kind does not match pool kind")) {
			write(w, 409, map[string]string{
				"error": "this slot is seated and cannot be sold by quantity. A seated claim carries " +
					"no channel and does not consume a channel allocation -- TKT-176 owns that seam.",
				"code": "seated_pool_unsupported",
			})
			return hold, false
		}
		refuseHold(w, scope, in.canonicalSeatSet(), err, code, body)
		return hold, false
	}
	if json.Unmarshal(body, &hold) != nil {
		write(w, 502, map[string]string{"error": "invalid inventory response"})
		return hold, false
	}
	if !in.seated() {
		hold.Seats, hold.Quantity = nil, in.Quantity
		return hold, true
	}
	// Fail closed on the whole invariant, not just the count (ai-review). A
	// response that is schema-valid but inconsistent — different seats of the same
	// count, or a quantity that disagrees with its own seat list — would otherwise
	// be persisted, billed from, and later refunded against. That needs an
	// inventory defect or version skew to happen, which is precisely when a
	// cross-service check earns its keep: the failure mode is a wrong-seat sale.
	//
	// The set must be EQUAL, not merely the same size, and it is compared against
	// the locally canonicalised request — the same function the idempotent-terms
	// check uses, so "what we asked for" has one definition here.
	if len(hold.Seats) == 0 ||
		hold.Quantity != int32(len(hold.Seats)) ||
		!sameSeats(hold.Seats, in.canonicalSeatSet()) {
		write(w, 502, map[string]string{"error": "invalid inventory response"})
		return hold, false
	}
	return hold, true
}

// recordReservation composes the total on the claimed quantity, stores the reservation and answers.
func (s *Server) recordReservation(w http.ResponseWriter, r *http.Request, id uuid.UUID, in reserveRequest, quote reservationQuote, hold inventoryHold) {
	unit := quote.price.ResolvedPrice
	// The face value is the rule-resolved price times the CLAIMED quantity, and
	// the fees are composed on that same canonical number -- inventory
	// canonicalises a seated claim, so a request naming one seat twice claims one
	// seat and must be charged one fee.
	faceValue := quote.price.total(hold.Quantity)
	composition, err := computeFeeBreakdown(quote.fees.Fees, unit.Amount, hold.Quantity, unit.Currency)
	if err != nil {
		// Unreachable by the monotonicity argument above: this same computation
		// already succeeded at a quantity >= this one, before the hold. Kept
		// because "unreachable" is a claim about today's bases, and a future
		// basis that is not monotonic in quantity would make it false — at which
		// point failing here beats charging a wrong total.
		write(w, 500, map[string]string{"error": "fee composition failed after the hold"})
		return
	}
	total, err := composedTotal(faceValue, composition.PassedOnTotal)
	if err != nil {
		write(w, 500, map[string]string{"error": "fee composition failed after the hold"})
		return
	}
	feeSnapshot, err := feeSnapshotEnvelope(quote.fees, composition, faceValue, total)
	if err != nil {
		write(w, 500, map[string]string{"error": "persist reservation"})
		return
	}
	buyer := uuid.NewSHA1(uuid.NameSpaceOID, []byte("buyer:"+id.String()))
	// The provenance snapshot is stored as a document, not as a rule reference: a
	// rule can later be closed or superseded, and a foreign key would let that
	// rewrite what a buyer was charged. Copying the document keeps the record
	// true. Honest-writer consistency, not tamper-evidence (ADR-021) — anyone
	// with commerce DB access can still replace it.
	// jsonb, not text[]: the pgx/v5 stdlib driver behind database/sql writes a text[]
	// and cannot scan one back, and the only reader is the replay path — so the
	// failure would surface exactly where it hurts. NULL for a GA reservation.
	var seatsColumn any
	if in.seated() {
		encoded, marshalErr := json.Marshal(hold.Seats)
		if marshalErr != nil {
			write(w, 500, map[string]string{"error": "persist reservation"})
			return
		}
		seatsColumn = encoded
	}
	// Per-reseller attribution (TKT-240). NULL for every non-partner sale, which is
	// what a customer sale is. It comes from the authenticated credential in the
	// request context -- never from the body -- so a customer cannot claim to be a
	// reseller by sending a field.
	var resellerColumn any
	if scope, ok := partnerScopeFrom(r.Context()); ok {
		resellerColumn = scope.ResellerID
	}
	res, err := s.db.ExecContext(r.Context(), `INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,unit_amount,total_amount,face_value_amount,currency,status,price_resolution_snapshot,seat_identities,fee_resolution_snapshot,channel_code,reseller_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'held',$12,$13,$14,$15,$16) ON CONFLICT(id) DO NOTHING`,
		id, in.OrganizerID, hold.ID, quote.price.PerformanceID, in.TicketTypeID, buyer, hold.Quantity, unit.Amount, total, faceValue, unit.Currency, []byte(quote.price.raw), seatsColumn, feeSnapshot, in.ChannelCode, resellerColumn)
	if err != nil {
		write(w, 500, map[string]string{"error": "persist reservation"})
		return
	}
	// ON CONFLICT DO NOTHING can LOSE, and the loser must not answer with the
	// total it computed locally (ai-review, [high]). Two concurrent reserves
	// under one key both miss the lookup above; if catalog's fees changed between
	// their resolutions they compute different totals, inventory returns the same
	// hold to both, and one INSERT wins. The loser would otherwise quote a total
	// the database does not hold — and checkout charges what the database holds.
	//
	// Re-read rather than fail: the winner's row IS the answer, and a retry-shaped
	// error for a reservation that exists would be worse than telling the caller
	// what they actually bought.
	if affected, affErr := res.RowsAffected(); affErr == nil && affected == 0 {
		// The INSERT lost a race. Answer from what is PERSISTED — but only after
		// checking the winner's request was the SAME request (ai-review pass 2).
		//
		// The first version of this branch re-read the totals and returned 201
		// unconditionally, which is worse than the bug it fixed: two concurrent
		// requests under one key with DIFFERENT channels both miss the lookup
		// above (the channel never reaches inventory, so both get the same hold),
		// and the loser was handed the winner's reservation as if its own terms
		// had been accepted. A later retry of that same request then reaches the
		// replay path, compares the channel, and answers 409 — so one request
		// succeeded once and conflicted afterwards.
		stored, err := s.storedReservation(r.Context(), id, in.OrganizerID)
		if err != nil {
			write(w, 500, map[string]string{"error": "persist reservation"})
			return
		}
		if !stored.sameTerms(in) {
			write(w, 409, map[string]string{"error": "idempotency key reused with different terms"})
			return
		}
		// The money, the fee fields and the seats from the winner's row. The hold,
		// buyer, currency and times are this request's own: after the winner's terms
		// match, the response uses the hold that Inventory returned to THIS request.
		// Nothing here compares it with the hold of the winner's row. The hold-mismatch
		// guard exists only on the initial replay.
		writeStoredReservation(w, storedReservationReply{
			ReservationID: id, HoldID: hold.ID, BuyerID: buyer,
			Amount: stored.Total, FaceValue: stored.Face, Currency: unit.Currency,
			ExpiresAt: hold.ExpiresAt, ServerTime: hold.ServerTime,
			Seats: stored.Seats, FeeSnapshot: stored.FeeSnapshot,
		})
		return
	}
	out := map[string]any{"reservation_id": id, "hold_id": hold.ID, "buyer_id": buyer, "amount": total, "currency": unit.Currency, "expires_at": hold.ExpiresAt, "server_time": hold.ServerTime}
	if in.seated() {
		out["seats"] = hold.Seats
	}
	addFeeFields(out, faceValue, composition.Items, composition.PassedOnTotal)
	write(w, 201, out)
}

// storedReservationReply is a reservation answered from a stored row (TKT-618). The two
// callers, the initial lookup and the insert loser, take some fields from different
// sources, so each one names every field at its call site.
type storedReservationReply struct {
	ReservationID, HoldID, BuyerID uuid.UUID
	Amount, FaceValue              int64
	Currency                       string
	ExpiresAt, ServerTime          time.Time
	Seats                          []string
	FeeSnapshot                    []byte
}

// writeStoredReservation writes a reservation answered from a stored row.
//
// 201, not 200: createReservation declares exactly one success status, and a replay was
// already indistinguishable from a first call (ON CONFLICT DO NOTHING then returned 201
// too). Answering 200 would be an undeclared response, which the fail-closed validator
// turns into a 500 (ADR-028) — widening the contract to legalise it would be changing an
// API to fit an implementation detail.
//
// `seats` is present only for a nonempty stored seat list: absence is the GA signal.
//
// The breakdown comes from the PERSISTED snapshot, never from a re-resolution. Same
// reasoning as the amount itself: a rule change between the original reserve and the
// retry must not alter what the caller is told they are buying. A reservation written
// before TKT-215 has no snapshot, and then the fee fields are simply absent — which is
// why they are optional in the contract. A snapshot that does not decode is a 500.
func writeStoredReservation(w http.ResponseWriter, reply storedReservationReply) {
	out := map[string]any{"reservation_id": reply.ReservationID, "hold_id": reply.HoldID,
		"buyer_id": reply.BuyerID, "amount": reply.Amount, "currency": reply.Currency,
		"expires_at": reply.ExpiresAt, "server_time": reply.ServerTime}
	if len(reply.Seats) > 0 {
		out["seats"] = reply.Seats
	}
	if err := addStoredFeeFields(out, reply.FaceValue, reply.FeeSnapshot); err != nil {
		write(w, 500, map[string]string{"error": "persist reservation"})
		return
	}
	write(w, 201, out)
}

// seatedInventoryRefusal translates a refused seat claim. A bare 409 tells a picker
// that something went wrong and not which seats to re-render, so a `seat_taken`
// carrying identities is forwarded with them intact.
//
// It never SYNTHESISES identities. Echoing the request would name seats that were
// never contended — plausible-looking and false, and precisely the lie AC4 exists to
// prevent. An inventory `seat_taken` with no usable list is a broken upstream: 502.
func seatedInventoryRefusal(w http.ResponseWriter, err error, code int, body []byte, requested []string) {
	var refusal struct {
		Error string   `json:"error"`
		Code  string   `json:"code"`
		Seats []string `json:"seat_identities"`
	}
	if code == 409 && json.Unmarshal(body, &refusal) == nil && refusal.Code == "orphaned_seats" {
		// The identities here are seats the buyer did NOT ask for — the ones the
		// selection would strand. The subset rule below is therefore exactly wrong for
		// them: applying it would turn every valid orphan refusal into a 502 (ADR-041).
		// They still must be non-empty and unique; commerce never invents identities.
		// Non-empty, unique, contract-shaped, bounded, and DISJOINT from the request.
		// The last one is the real check: a requested seat cannot be a free unrequested
		// orphan, so accepting one would have the picker propose an impossible repair —
		// "add the seat you already asked for" (ai-review). The subset rule that guards
		// seat_taken is exactly inverted here, which is why both exist.
		if len(refusal.Seats) == 0 || len(refusal.Seats) > 200 || !uniqueSeats(refusal.Seats) ||
			!disjointFrom(refusal.Seats, requested) {
			write(w, 502, map[string]string{"error": "invalid inventory response"})
			return
		}
		write(w, 409, map[string]any{
			"error": "the selection would leave a seat with no neighbour",
			"code":  "orphaned_seats", "seat_identities": refusal.Seats,
		})
		return
	}
	if code == 409 && json.Unmarshal(body, &refusal) == nil && refusal.Code == "seat_taken" {
		// Non-empty, and a SUBSET of what this buyer asked for. Forwarding verbatim
		// would let an inventory defect or a version skew name seats this request
		// never mentioned, which the response schema cannot catch — it is a semantic
		// mismatch, not a shape one — and a picker would then grey out somebody
		// else's seats. Commerce's contract promises only requested, actually
		// contended identities; this is what makes that true rather than hopeful.
		if len(refusal.Seats) == 0 || !subsetOf(refusal.Seats, requested) {
			write(w, 502, map[string]string{"error": "invalid inventory response"})
			return
		}
		write(w, 409, map[string]any{
			"error": "one or more of the requested seats are no longer available",
			"code":  "seat_taken", "seat_identities": refusal.Seats,
		})
		return
	}
	// A spent seated key (TKT-654): the claim elapsed, was released or was already
	// expired, so a replay of this key can never succeed. The storefront retires the
	// key on this code only. Every predicate is in seatedHoldSpent. The body is static:
	// inventory's message and any extra field never reach a public caller.
	if seatedHoldSpent(err, code, body) {
		write(w, http.StatusConflict, map[string]string{
			"error": "the hold for this reservation has ended",
			"code":  "hold_spent",
		})
		return
	}
	// Everything else keeps the GA path's existing collapsed shape: capacity refusals,
	// idempotency and pool-kind mismatches, transport failures, a deterministic
	// seat_unavailable and a transient pin_unavailable (the hold stays live, ADR-031).
	write(w, 409, map[string]string{"error": "inventory unavailable"})
}
