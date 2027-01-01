package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	apispec "ticketing/services/inventory/api"
	"ticketing/services/inventory/internal/availability"
	"ticketing/services/inventory/internal/consumer"
	"ticketing/services/inventory/internal/seatoccupancy"
	"ticketing/services/inventory/internal/store"
	"ticketing/shared/cachetier"
	"ticketing/shared/contract"
	"ticketing/shared/httpx"
)

// SeatPinner pins/unpins a seat-hold's seats against catalog (TKT-80). It is the
// inventory→catalog boundary; *consumer.CatalogResolver satisfies it. The store never
// calls it (ADR-010: inventory never touches the catalog DB) — the handler does, after
// the hold commits (hold-then-pin).
type SeatPinner interface {
	PinSeats(ctx context.Context, org, seatMapID uuid.UUID, seats []string, pinnedBy string) error
	UnpinSeats(ctx context.Context, org, seatMapID uuid.UUID, seats []string, pinnedBy string) error
}

// CacheControlPublicAvailability is ADR-004 rule 1's seconds tier, carried by the
// public availability read — the tier where staleness is most load-bearing during
// an on-sale. TKT-110 declared it in the OpenAPI document, so it is now a
// contract value enforced at runtime on both sides (the '200' response declares
// it required, with this string as its only allowed value): changing it here
// without changing the spec fails the contract, and vice versa.
// Derived from the tier registry rather than written out (TKT-204), so the
// lifetime a future in-memory availability cache honours (TKT-205) and the
// lifetime this header advertises are one number. A var rather than a const only
// because Go cannot make a function-derived string constant.
var CacheControlPublicAvailability = cachetier.Seconds.CacheControl()

// CacheControlPublicSeatOccupancy is the same ADR-004 seconds tier for the seat
// occupancy read (TKT-172). Same value, separate constant and separate header
// declaration (SeatOccupancyCacheControl): ADR-028 fails closed per declaration,
// so sharing one would let a handler that stopped emitting the tier on one
// operation hide behind the other still emitting it.
var CacheControlPublicSeatOccupancy = cachetier.Seconds.CacheControl()

// availabilityReader is the public display read, served from memory (TKT-205).
//
// Deliberately narrow, and deliberately NOT the way Server reaches the store for
// anything else: `st` stays the concrete *store.Postgres for every write, every
// claim and the staff read. Two paths to truth, and which is which is visible at
// the call site — the claim path cannot reach a cached number even by accident,
// which is ADR-002's rule that correctness lives at claim time.
type availabilityReader interface {
	Read(ctx context.Context, org, slot uuid.UUID, channel string) (availability.Read, error)
	// SetEnabled and Status are the operator kill-switch (TKT-210). They are on
	// THIS interface, not a separate controller, so the switch cannot address a
	// different object than the read path consults.
	SetEnabled(bool)
	Status() availability.Status
}

// seatOccupancyReader is the public seat-occupancy display read, served from memory (TKT-177).
type seatOccupancyReader interface {
	Read(ctx context.Context, org, slot uuid.UUID) (seatoccupancy.Read, error)
	SetEnabled(bool)
	Status() seatoccupancy.Status
}

type Server struct {
	st         *store.Postgres
	credential string
	// staffWriteToken is the back office's own inventory credential (TKT-244,
	// ADR-057). Empty means unconfigured, which fails closed — see staffOrInternal.
	staffWriteToken string
	pinner          SeatPinner
	// cacheSwitchMu makes the kill switch move both display caches as one step.
	// The caches have independent locks of their own; this one orders the
	// HANDLER's pair of writes, which nothing else does.
	cacheSwitchMu sync.Mutex
	avail         availabilityReader
	occupancy     seatOccupancyReader
}

func New(st *store.Postgres, credential string, pinner SeatPinner) *Server {
	return &Server{
		st:         st,
		credential: credential,
		pinner:     pinner,
		avail:      availability.New(st),
		occupancy:  seatoccupancy.New(st),
	}
}

// NewWithAvailability injects the display-read collaborator. Tests use it to
// count loads and to prove the claim path never touches it.
func NewWithAvailability(st *store.Postgres, credential string, pinner SeatPinner, avail availabilityReader) *Server {
	return NewWithReaders(st, credential, pinner, avail, seatoccupancy.New(st))
}

// NewWithReaders injects both display-read collaborators for tests.
func NewWithReaders(st *store.Postgres, credential string, pinner SeatPinner, avail availabilityReader, occ seatOccupancyReader) *Server {
	return &Server{st: st, credential: credential, pinner: pinner, avail: avail, occupancy: occ}
}

func (s *Server) Router(log *slog.Logger, validateResponses bool) http.Handler {
	r := chi.NewRouter()
	s.registerRoutes(r)
	validated, err := contract.RequestValidator(apispec.Spec, r, log, validateResponses)
	if err != nil {
		panic(err)
	}
	return validated
}

// registerRoutes mounts every route on a bare chi router.
//
// Separate from Router so a test can WALK the real registrations (TKT-244):
// Router returns the validator-wrapped handler, which is not a chi.Routes, so the
// credential enumeration would have nothing to walk. A hand-maintained list of
// internal routes cannot detect the drift it exists to catch.
func (s *Server) registerRoutes(r chi.Router) {
	r.Get("/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Cache-Control", "public, max-age=300, s-maxage=300")
		_, _ = w.Write(apispec.Spec)
	})
	r.Post("/holds", publicHold(s.create))
	// The hold that names a reseller or uses the key of an exchange target, behind /internal/ so the edge refuses it
	// (TKT-246, TKT-699).
	r.Post("/internal/holds", s.internalOnly(s.createInternalHold))
	r.Post("/holds/seats", publicHold(s.createSeatHold))
	r.Post("/holds/seats/best-available", publicHold(s.createBestAvailableSeatHold))
	r.Get("/slots/{id}/availability", s.availability)
	r.Get("/slots/{id}/seat-occupancy", s.seatOccupancy)
	r.Post("/internal/holds/{id}/confirm", s.internalOnly(s.transition("confirmed")))
	r.Post("/internal/holds/{id}/finalize", s.internalOnly(s.transition("finalizing")))
	r.Post("/internal/holds/{id}/release", s.internalOnly(s.transition("released")))
	r.Post("/internal/holds/{id}/refund-capacity", s.internalOnly(s.refundCapacity))
	r.Get("/internal/holds/{id}/seating", s.internalOnly(s.holdSeating))
	r.Post("/internal/operational-holds", s.internalOnly(s.opPlace))
	r.Post("/internal/operational-holds/{id}/release", s.internalOnly(s.opRelease))
	r.Post("/internal/operational-holds/{id}/convert", s.internalOnly(s.opConvert))
	r.Get("/internal/operational-holds/{id}/history", s.internalOnly(s.opHistory))
	r.Post("/internal/group-reservations", s.internalOnly(s.grpPlace))
	r.Post("/internal/group-reservations/{id}/draw-down", s.internalOnly(s.grpDrawDown))
	r.Get("/internal/group-reservations/{id}/history", s.internalOnly(s.opHistory))
	// The channel-allocation editor's two operations, and ONLY these two, also accept
	// the back office's own inventory credential (TKT-244, ADR-057). The read is here
	// because showing CURRENT CONSUMPTION is a condition of success and only this
	// staff read reports it — the editor cannot function with the write alone.
	// Everything else on this surface stays internalOnly; staff_credential_test.go
	// walks the router and proves it.
	r.Get("/internal/slots/{id}/availability", s.staffOrInternal(s.staffAvailability))
	r.Post("/internal/slots/{id}/capacity-adjustments", s.internalOnly(s.adjustCapacity))
	r.Get("/internal/slots/{id}/capacity-adjustments", s.internalOnly(s.capacityHistory))
	r.Put("/internal/slots/{id}/channel-allocations", s.staffOrInternal(s.replaceAllocations))
	r.Get("/internal/cache-control", s.internalOnly(s.cacheControlStatus))
	r.Put("/internal/cache-control", s.internalOnly(s.cacheControlSet))
}

var write = httpx.WriteJSONDefaultNoStore

// belowConsumption extracts the cap-below-consumption refusal, or nil.
//
// Matched by BEHAVIOUR (it carries a channel) rather than by concrete type, so the store
// keeps the freedom to wrap it — errors.As walks the chain, which a type assertion on the
// top-level error would not.
func belowConsumption(err error) interface{ Channel() string } {
	var e interface{ Channel() string }
	if errors.As(err, &e) {
		return e
	}
	return nil
}

func problem(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, store.ErrNotFound):
		code = 404
	// A dead slot is not a full slot: clients need to tell "sold out, retry later /
	// join waitlist" from "stop offering this slot" (TKT-75 AC2), so these two carry
	// a machine-readable code alongside the message.
	case errors.Is(err, store.ErrSlotArchived):
		write(w, 409, map[string]string{"error": err.Error(), "code": "slot_archived"})
		return
	case errors.Is(err, store.ErrSlotClosed):
		write(w, 409, map[string]string{"error": err.Error(), "code": "slot_closed"})
		return
	// A closed sales window is not a sold-out channel and not a dead slot: the
	// caller should wait for the window, not join a waitlist (TKT-238). It carries
	// a code for the same reason the two above do, and `slot_closed` deliberately
	// is not reused — that mirrors catalog's offering closure on the whole SLOT,
	// while this is one allocation row being temporally shut.
	case errors.Is(err, store.ErrChannelWindowClosed):
		write(w, 409, map[string]string{"error": err.Error(), "code": "channel_window_closed"})
		return
	// A missing or unusable presale code (TKT-239 / ADR-064). Coded, so a client
	// can prompt for a code instead of reporting a sellout — and UNIFORM, so the
	// body cannot tell an attacker which of the five causes applied. The store
	// already collapsed them into one sentinel with one message; this must not
	// re-expand them.
	case errors.Is(err, store.ErrPresaleCodeInvalid):
		write(w, 409, map[string]string{"error": err.Error(), "code": "presale_code_invalid"})
		return
	// Operator-facing 400 (ADR-064), distinct from the buyer 409 above. The sentinel is
	// a bare errors.New with no Channel method, so belowConsumption cannot claim it.
	// This case must stay above that structural match.
	case errors.Is(err, store.ErrPresaleCodeInvalidInput):
		code = 400
	// A sellout: an unchannelled GA hold found zero public headroom at the locked
	// decision (TKT-341, ADR-082). Point-in-time and retryable, not permanent.
	//
	// It WRAPS ErrUnavailable, so it MUST stay above the generic branch below, which
	// would otherwise claim it and answer the code-less 409. It has no Channel()
	// method, so belowConsumption cannot claim it, but it stays above that structural
	// match as well (TKT-307): a later wrapper that names a channel must not turn a
	// sellout into `allocation_cap_below_consumption`.
	case errors.Is(err, store.ErrSoldOut):
		write(w, 409, map[string]string{"error": err.Error(), "code": "sold_out"})
		return
	// The two allocation-editor refusals (TKT-244). Both WRAP the sentinels handled
	// below, so they MUST be matched first — the generic case would otherwise swallow
	// them and answer the code-less 409 this ticket exists to replace.
	//
	// They are coded so the back office can put each message beside the field the
	// operator has to fix, which a bare 409 cannot support: the two are
	// indistinguishable by status, and the second never said which channel.
	case errors.Is(err, store.ErrAllocationCapsExceedCapacity):
		// Names no channel: the sum is a property of the whole set.
		write(w, 409, map[string]string{"error": err.Error(), "code": "allocation_caps_exceed_capacity"})
		return
	// BEFORE belowConsumption, and the ordering is load-bearing rather than tidy
	// (TKT-307, ai-review [high]). belowConsumption matches on the STRUCTURAL
	// interface{ Channel() string }, so it claims ANY refusal that names its channel —
	// and every per-row allocation refusal must name one, or the editor cannot put the
	// message beside the field. Placed after it, this case is unreachable and a reversed
	// window answers 409 `allocation_cap_below_consumption`: the operator is sent to fix
	// a cap that is fine while the backwards window stays. Any future per-row refusal
	// needs the same placement.
	//
	// 400 rather than 409 because the two mean different things to the editor: a 409 says
	// the pool cannot accept a well-formed set, a 400 says the set itself is malformed.
	// The remedy differs — change a number versus fix a field.
	case errors.Is(err, store.ErrAllocationWindowReversed):
		body := map[string]string{"error": err.Error(), "code": "allocation_window_reversed"}
		// The channel is looked up defensively rather than assumed. Today every
		// construction goes through store.AllocationWindowReversed, which always carries
		// one — but store.ErrAllocationWindowReversed is an EXPORTED bare sentinel, and
		// anything returning it directly would match this case while carrying no channel.
		// `e.Channel()` on a nil interface panics, and a panic inside the function whose
		// whole job is to turn store errors into honest statuses is the worst possible
		// place for one. Omitting the field is the contract's own answer: `channel` is
		// optional on Error, exactly as it is for the two refusals that name no row.
		if e := belowConsumption(err); e != nil {
			body["channel"] = e.Channel()
		}
		write(w, http.StatusBadRequest, body)
		return
	case belowConsumption(err) != nil:
		e := belowConsumption(err)
		write(w, 409, map[string]string{
			"error":   err.Error(),
			"code":    "allocation_cap_below_consumption",
			"channel": e.Channel(),
		})
		return
	// A stale allocation-set revision (TKT-250). Wraps ErrConflict, so it lands here
	// for the same reason the two above do: matched BEFORE the generic branch, which
	// would otherwise answer the code-less 409 and leave the editor unable to tell
	// "your view is stale, reload" from "that cap is impossible".
	//
	// Names no channel — staleness is a property of the whole set, not of a row.
	case errors.Is(err, store.ErrAllocationRevisionMismatch):
		write(w, 409, map[string]string{"error": err.Error(), "code": "allocation_revision_mismatch"})
		return
	case errors.Is(err, store.ErrUnavailable), errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrIdempotency), errors.Is(err, store.ErrPoolKindMismatch):
		// ErrPoolKindMismatch: a quantity claim hit a seated pool (or a seat claim a GA
		// pool) — a 409 conflict, not a 500.
		code = 409
	case errors.Is(err, store.ErrSeatSetInvalid):
		// Empty/oversized/whitespace seat set that slipped past the shape checks — a 400.
		code = 400
	}
	// Only a MAPPED error may speak. Everything reaching the default is an
	// unrecognized error on a public, credential-free route (/holds is reachable
	// through the gateway by anyone), and in this store that is a wrapped pgx
	// error — table, column and constraint names handed to the caller. The
	// sentinels above are hand-written text and stay verbatim; the rest gets
	// catalog's answer (writeStoreError): a static body, the real error logged.
	if code == http.StatusInternalServerError {
		slog.Error("inventory store error", "error", err)
		write(w, code, map[string]string{"error": "internal error"})
		return
	}
	write(w, code, map[string]string{"error": err.Error()})
}
func parseUUID(v string) (uuid.UUID, error) { return uuid.Parse(strings.TrimSpace(v)) }

// create is the PUBLIC hold. It cannot name a reseller (TKT-246, ai-review pass 3).
//
// `POST /holds` is NOT under /internal/, so the gateway proxies it and any caller on
// the internet reaches it. A reseller identity accepted here would be an authorization
// input taken from an unauthenticated request body — which is precisely the defect
// TKT-240 was reverted for, one service further down. The field does not exist on this
// route: not ignored, not validated, absent, so there is nothing to forget to check.
func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	s.createHold(w, r, uuid.Nil)
}

// createInternalHold is the same hold, for a caller the edge has already refused
// (TKT-246). It is the ONLY route that may name a reseller.
//
// Two independent guards, and both are load-bearing: the gateway 404s every
// /api/<svc>/internal/ path (gateway route table, ADR-002), and internalOnly requires
// the shared service credential. Neither alone is trusted — the route table is one edit
// from exposing a prefix, and a token is one leak from being presented.
//
// Inventory still does not AUTHENTICATE the reseller: it authenticates the CALLER, and
// trusts that caller to have done so. Commerce takes the value from the partner
// credential (ADR-056) and never from a request body. Per ADR-021 that makes this
// honest-writer authorization, not tamper-evidence — what changed in pass 3 is that the
// set of honest writers no longer includes the entire internet.
func (s *Server) createInternalHold(w http.ResponseWriter, r *http.Request) {
	var scope struct {
		ResellerID uuid.UUID `json:"reseller_id"`
	}
	// Peek at the reseller without consuming the body: createHold decodes the whole
	// request itself, and a second full decode here would be a second definition of
	// what the request means.
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid hold request"})
		return
	}
	_ = json.Unmarshal(body, &scope)
	r.Body = io.NopCloser(bytes.NewReader(body))
	s.createHold(w, r, scope.ResellerID)
}

// createHold is the one implementation. `reseller` comes from the ROUTE, never from the
// body of a request the route did not authenticate.
func (s *Server) createHold(w http.ResponseWriter, r *http.Request, reseller uuid.UUID) {
	var in struct {
		OrganizerID  uuid.UUID `json:"organizer_id"`
		SlotID       uuid.UUID `json:"slot_id"`
		Quantity     int32     `json:"quantity"`
		TicketTypeID uuid.UUID `json:"ticket_type_id"`
		UnitAmount   int64     `json:"unit_amount"`
		Currency     string    `json:"currency"`
		Channel      string    `json:"channel"`
		// Decoded as-is: no TrimSpace, no case folding. A presale code is an exact
		// opaque string (ADR-024/ADR-064), and normalizing here would disagree with
		// the exact-match lookup in the store — a code issuable but never
		// redeemable.
		PresaleCode string `json:"presale_code"`
		// Present on the struct so the strict decoder ACCEPTS the field on the
		// internal route, which sends it. Its value is deliberately ignored here and
		// the parameter is used instead: on the public route it is uuid.Nil whatever
		// the body said, and that must not depend on remembering to zero it.
		ResellerID uuid.UUID `json:"reseller_id"`
	}
	err := httpx.DecodeJSON(w, r, &in, 1<<20)
	legacy := in.TicketTypeID == uuid.Nil && in.Currency == ""
	if err != nil || in.OrganizerID == uuid.Nil || in.SlotID == uuid.Nil || in.Quantity < 1 || in.Quantity > 50 || in.UnitAmount < 0 || len(in.Channel) > 100 || len(in.PresaleCode) > 100 || (!legacy && (in.TicketTypeID == uuid.Nil || in.Currency != "EUR")) {
		write(w, 400, map[string]string{"error": "invalid hold request"})
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return
	}
	c, replay, err := s.st.CreateHold(r.Context(), in.OrganizerID, in.SlotID, in.TicketTypeID, in.Quantity, in.UnitAmount, in.Currency, in.Channel, key, store.WithPresaleCode(in.PresaleCode), store.WithReseller(reseller))
	if err != nil {
		problem(w, err)
		return
	}
	code := 201
	if replay {
		code = 200
	}
	write(w, code, c)
}

// seatHoldResponse is a buyer hold plus the seats it holds.
type seatHoldResponse struct {
	store.Claim
	Seats []string `json:"seats"`
}

// createSeatHold holds a specific seat set on a seated slot (TKT-80). It commits the
// inventory hold first, then pins the seats in catalog (hold-then-pin): a success
// response is returned ONLY after the pins exist, and an idempotent replay re-asserts
// them — so commerce can never hold a claim whose seats were not pinned (AC3). A
// deterministic pin rejection releases the hold; a transient one leaves the hold for a
// same-key retry to re-pin (the hold self-expires via TTL if abandoned).
func (s *Server) createSeatHold(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OrganizerID    uuid.UUID `json:"organizer_id"`
		SlotID         uuid.UUID `json:"slot_id"`
		SeatIdentities []string  `json:"seat_identities"`
		TicketTypeID   uuid.UUID `json:"ticket_type_id"`
		UnitAmount     int64     `json:"unit_amount"`
		Currency       string    `json:"currency"`
	}
	err := httpx.DecodeJSON(w, r, &in, 1<<20)
	if err != nil || in.OrganizerID == uuid.Nil || in.SlotID == uuid.Nil || len(in.SeatIdentities) == 0 ||
		len(in.SeatIdentities) > store.MaxSeatsPerHold || in.UnitAmount < 0 ||
		in.TicketTypeID == uuid.Nil || in.Currency != "EUR" {
		write(w, 400, map[string]string{"error": "invalid seat hold request"})
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return
	}
	ctx := r.Context()
	sh, err := s.st.CreateSeatHold(ctx, in.OrganizerID, in.SlotID, in.TicketTypeID, in.SeatIdentities, in.UnitAmount, in.Currency, key)
	s.finishSeatHold(w, r, in.OrganizerID, sh, err)
}

// createBestAvailableSeatHold selects a contiguous run of seat_count seats and holds it
// (TKT-81). Everything after the store call is the named-seat path's, verbatim via
// finishSeatHold: the same hold-then-pin obligation, the same compensation on a
// deterministic pin rejection, the same 503-keep-the-hold on a transient one. That sharing
// is deliberate — the pin rules are ADR-031's, not this endpoint's, and a second copy is
// how the two would drift apart the first time one of them was fixed.
func (s *Server) createBestAvailableSeatHold(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OrganizerID  uuid.UUID `json:"organizer_id"`
		SlotID       uuid.UUID `json:"slot_id"`
		SeatCount    int32     `json:"seat_count"`
		TicketTypeID uuid.UUID `json:"ticket_type_id"`
		UnitAmount   int64     `json:"unit_amount"`
		Currency     string    `json:"currency"`
	}
	err := httpx.DecodeJSON(w, r, &in, 1<<20)
	if err != nil || in.OrganizerID == uuid.Nil || in.SlotID == uuid.Nil ||
		in.SeatCount < 1 || in.SeatCount > store.MaxSeatsPerHold || in.UnitAmount < 0 ||
		in.TicketTypeID == uuid.Nil || in.Currency != "EUR" {
		write(w, 400, map[string]string{"error": "invalid best-available seat hold request"})
		return
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return
	}
	ctx := r.Context()
	sh, err := s.st.CreateBestAvailableSeatHold(ctx, in.OrganizerID, in.SlotID, in.TicketTypeID, in.SeatCount, in.UnitAmount, in.Currency, key)
	s.finishSeatHold(w, r, in.OrganizerID, sh, err)
}

// finishSeatHold maps a seated-hold outcome to a response and discharges the post-commit
// pin obligation (ADR-031). Shared by both seated entry points.
func (s *Server) finishSeatHold(w http.ResponseWriter, r *http.Request, org uuid.UUID, sh store.SeatHold, err error) {
	ctx := r.Context()
	if err != nil {
		// A contended seat set names the seats that actually lost (TKT-173). The
		// caller is a buyer's reservation, and re-rendering a picker needs the
		// identities, not the fact — see SeatTakenError. The typed error still
		// unwraps to ErrSeatTaken, so this branch is checked first.
		// A stranded seat is FREE and was never requested — the opposite relationship to
		// the request from seat_taken, which is why it needs its own code (ADR-041).
		var orphaned *store.SeatOrphanedError
		if errors.As(err, &orphaned) {
			write(w, 409, map[string]any{
				"error": err.Error(), "code": "orphaned_seats", "seat_identities": orphaned.Seats,
			})
			return
		}
		var taken *store.SeatTakenError
		if errors.As(err, &taken) {
			write(w, 409, map[string]any{
				"error": err.Error(), "code": "seat_taken", "seat_identities": taken.Seats,
			})
			return
		}
		if errors.Is(err, store.ErrSeatTaken) {
			write(w, 409, map[string]string{"error": err.Error(), "code": "seat_taken"})
			return
		}
		// The two best-available refusals stay distinct all the way to the wire (TKT-81).
		// Neither carries seat_identities: nothing was chosen, so there is nothing to name,
		// and inventing a list here would be a third meaning for a field that already
		// carries two opposite ones (requested-and-lost vs free-and-unrequested).
		//
		// Unsupported is checked first only for readability; the two are disjoint by
		// construction, since an unsupported pool refuses before selection runs.
		if errors.Is(err, store.ErrBestAvailableUnsupported) {
			write(w, 409, map[string]string{"error": err.Error(), "code": "best_available_unsupported"})
			return
		}
		if errors.Is(err, store.ErrBestAvailableUnavailable) {
			write(w, 409, map[string]string{"error": err.Error(), "code": "best_available_unavailable"})
			return
		}
		// A seated replay of an elapsed, released, or already-expired claim (TKT-654).
		// The key can never succeed again, so the caller can retire it. The code is
		// added here and not in problem(): it means "this seated hold key is spent",
		// and problem() also answers GA and transition routes, which keep the
		// code-less 409. A transient pin failure is not spent: it stays 503
		// pin_unavailable below, and the hold stays live for a same-key retry.
		if errors.Is(err, store.ErrSeatClaimSpent) {
			write(w, 409, map[string]string{"error": err.Error(), "code": "hold_spent"})
			return
		}
		problem(w, err)
		return
	}
	// Clean up pins left by holds this transaction swept-expired (best-effort — a leaked
	// pin fails safe, blocking a now-safe edit, never orphaning; ADR-031).
	for _, ref := range sh.ExpiredPins {
		_ = s.pinner.UnpinSeats(ctx, org, ref.SeatMapID, ref.Seats, ref.PinnedBy)
	}
	// Hold-then-pin (+ replay-re-pin): always pin before returning success, replay too.
	if err := s.pinner.PinSeats(ctx, org, sh.SeatMapID, sh.Seats, sh.PinnedBy); err != nil {
		if errors.Is(err, consumer.ErrSeatPinRejected) {
			// Deterministic: a named seat is not in the current published map. Retrying
			// cannot help, and the batch pin is all-or-nothing so nothing landed — release
			// the invalid hold and report conflict.
			_, _ = s.st.Transition(ctx, org, sh.Claim.ID, "released")
			write(w, 409, map[string]string{"error": "one or more seats are not available in the current seat map", "code": "seat_unavailable"})
			return
		}
		// Transient: do NOT release — the hold stays held (unpinned), a same-key retry
		// re-pins it, and the TTL reclaims it if the client abandons. Releasing here would
		// both break the replay-re-pin retry and, under a concurrent same-key retry that
		// pinned successfully, free seats out from under a request that returned success.
		write(w, 503, map[string]string{"error": "seat pin temporarily unavailable, retry", "code": "pin_unavailable"})
		return
	}
	code := 201
	if sh.Replay {
		code = 200
	}
	write(w, code, seatHoldResponse{Claim: sh.Claim, Seats: sh.Seats})
}

// transition is mounted behind internalOnly (TKT-124) — it does not re-check the
// credential itself. Mount it anywhere else and it is unguarded.
func (s *Server) transition(target string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := parseUUID(chi.URLParam(r, "id"))
		if err != nil {
			write(w, 400, map[string]string{"error": "invalid hold id"})
			return
		}
		org, err := parseUUID(r.URL.Query().Get("organizer_id"))
		if err != nil {
			write(w, 400, map[string]string{"error": "organizer_id required"})
			return
		}
		c, err := s.st.Transition(r.Context(), org, id, target)
		if err != nil {
			problem(w, err)
			return
		}
		// A released seated hold frees its seats in-txn; clear their catalog pins too
		// (best-effort — a leaked pin fails safe, ADR-031). Confirm/finalize keep the
		// pins (the seat is still sold/held). No-op for a GA claim.
		if target == "released" {
			ref, ok, refErr := s.st.SeatPinRef(r.Context(), org, id)
			if refErr != nil {
				slog.ErrorContext(r.Context(), "read the seat pins of a released hold; run reconcile-pins", "hold_id", id, "err", refErr)
			}
			if refErr == nil && ok {
				_ = s.pinner.UnpinSeats(r.Context(), org, ref.SeatMapID, ref.Seats, ref.PinnedBy)
			}
		}
		write(w, 200, c)
	}
}
func (s *Server) availability(w http.ResponseWriter, r *http.Request) {
	slot, e1 := parseUUID(chi.URLParam(r, "id"))
	org, e2 := parseUUID(r.URL.Query().Get("organizer_id"))
	if e1 != nil || e2 != nil {
		write(w, 400, map[string]string{"error": "valid slot and organizer required"})
		return
	}
	read, err := s.avail.Read(r.Context(), org, slot, r.URL.Query().Get("channel"))
	if errors.Is(err, availability.ErrLoadBudgetExceeded) {
		// The source query outran the cache's budget: a slow dependency, so 503 and a
		// retry, not a 500 that says this service is broken (TKT-211, ADR-044). Mapped
		// here and not in problem(), which serves every route. The body is fixed text.
		write(w, 503, map[string]string{"error": "availability temporarily unavailable, retry", "code": "availability_unavailable"})
		return
	}
	if err != nil {
		problem(w, err)
		return
	}
	w.Header().Set("Cache-Control", CacheControlPublicAvailability)
	// Age is what stops the two staleness budgets stacking. The tier declares this
	// response publicly cacheable for five seconds; without Age, an entry already
	// four seconds old inside this process would hand a conformant client another
	// full five, doubling what a buyer can observe and breaking the tier the epic
	// promises. Rounded UP, so the number is never optimistic.
	//
	// Varying Cache-Control by remaining freshness — what the storefront
	// middleware does for pages — is not available here: ADR-028 makes this header
	// a required single-valued enum on this operation, so a third value is a 500.
	w.Header().Set("Age", strconv.Itoa(int(math.Ceil(read.Age.Seconds()))))
	write(w, 200, read.Value)
}

// seatOccupancy answers which seats a seated slot cannot sell right now (TKT-172).
// The two refusals stay distinguishable through the already-shipped problem()
// branches: an unknown or wrong-organizer slot is ErrNotFound → 404, a GA slot is
// ErrPoolKindMismatch → 409. Collapsing them would leave a caller unable to tell
// "no such slot" from "this slot has no seats".
func (s *Server) seatOccupancy(w http.ResponseWriter, r *http.Request) {
	slot, e1 := parseUUID(chi.URLParam(r, "id"))
	org, e2 := parseUUID(r.URL.Query().Get("organizer_id"))
	if e1 != nil || e2 != nil {
		write(w, 400, map[string]string{"error": "valid slot and organizer required"})
		return
	}
	read, err := s.occupancy.Read(r.Context(), org, slot)
	if errors.Is(err, seatoccupancy.ErrLoadBudgetExceeded) {
		// Same rule as the availability read beside it (TKT-211).
		write(w, 503, map[string]string{"error": "seat occupancy temporarily unavailable, retry", "code": "seat_occupancy_unavailable"})
		return
	}
	if err != nil {
		problem(w, err)
		return
	}
	w.Header().Set("Cache-Control", CacheControlPublicSeatOccupancy)
	w.Header().Set("Age", strconv.Itoa(int(math.Ceil(read.Age.Seconds()))))
	write(w, 200, read.Value)
}
