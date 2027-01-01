package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"ticketing/services/inventory/internal/store"
	"ticketing/shared/httpx"
)

// Staff/internal surface for operational holds (TKT-77 / ADR-023). Reachable only
// service-to-service: the gateway 404s /internal/, and every handler requires the
// internal credential. Request shapes are enforced by the OpenAPI validator; handlers
// re-check only what the spec cannot express.

func (s *Server) internalOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !httpx.HeaderCredentialMatches(r, httpx.InternalToken, s.credential) {
			write(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		h(w, r)
	}
}

// exchangeTargetKeyPrefix starts the key of the claim that Commerce holds for an exchange (ADR-024 §Decision 10). Anybody
// can compute such a key, so only a caller with the service credential may use it.
const exchangeTargetKeyPrefix = "exchange-target:"

// publicHold refuses the reserved prefix on a hold route that needs no credential. It looks at the trimmed key, which is
// the one that reaches the store. The answer is static, and it comes before every read, so it says nothing about a claim.
// Each public route that takes a hold must be registered through it (TestEveryPublicHoldRouteIsWrapped).
func publicHold(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(strings.TrimSpace(r.Header.Get("Idempotency-Key")), exchangeTargetKeyPrefix) {
			write(w, http.StatusBadRequest, map[string]string{
				"error": "Idempotency-Key uses a reserved prefix", "code": "reserved_idempotency_key"})
			return
		}
		h(w, r)
	}
}

func idempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" || len(key) > 200 {
		write(w, 400, map[string]string{"error": "Idempotency-Key required"})
		return "", false
	}
	return key, true
}

func (s *Server) opPlace(w http.ResponseWriter, r *http.Request) {
	var in struct {
		OrganizerID uuid.UUID `json:"organizer_id"`
		SlotID      uuid.UUID `json:"slot_id"`
		Quantity    int32     `json:"quantity"`
		Purpose     string    `json:"purpose"`
		Label       string    `json:"label"`
		Actor       string    `json:"actor"`
		Reason      string    `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in, 1<<20); err != nil || in.OrganizerID == uuid.Nil || in.SlotID == uuid.Nil {
		write(w, 400, map[string]string{"error": "invalid operational hold request"})
		return
	}
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	h, replay, err := s.st.PlaceOperationalHold(r.Context(), in.OrganizerID, in.SlotID, in.Quantity, in.Purpose, in.Label, in.Actor, in.Reason, key)
	if err != nil {
		problem(w, err)
		return
	}
	code := 201
	if replay {
		code = 200
	}
	write(w, code, h)
}

func (s *Server) opRelease(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid hold id"})
		return
	}
	var in struct {
		OrganizerID uuid.UUID `json:"organizer_id"`
		Quantity    int32     `json:"quantity"`
		Actor       string    `json:"actor"`
		Reason      string    `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in, 1<<20); err != nil || in.OrganizerID == uuid.Nil {
		write(w, 400, map[string]string{"error": "invalid release request"})
		return
	}
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	h, _, err := s.st.ReleaseOperational(r.Context(), in.OrganizerID, id, in.Quantity, in.Actor, in.Reason, key)
	if err != nil {
		problem(w, err)
		return
	}
	write(w, 200, h)
}

func (s *Server) opConvert(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid hold id"})
		return
	}
	var in struct {
		OrganizerID  uuid.UUID `json:"organizer_id"`
		SlotID       uuid.UUID `json:"slot_id"`
		Quantity     int32     `json:"quantity"`
		TicketTypeID uuid.UUID `json:"ticket_type_id"`
		UnitAmount   int64     `json:"unit_amount"`
		Currency     string    `json:"currency"`
		Actor        string    `json:"actor"`
		Reason       string    `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in, 1<<20); err != nil || in.OrganizerID == uuid.Nil || in.SlotID == uuid.Nil || in.TicketTypeID == uuid.Nil || in.UnitAmount < 0 || in.Currency != "EUR" {
		write(w, 400, map[string]string{"error": "invalid convert request"})
		return
	}
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	res, replay, err := s.st.ConvertOperational(r.Context(), in.OrganizerID, id, in.TicketTypeID, in.SlotID, in.Quantity, in.UnitAmount, in.Currency, in.Actor, in.Reason, key)
	if err != nil {
		problem(w, err)
		return
	}
	code := 201
	if replay {
		code = 200
	}
	write(w, code, res)
}

func (s *Server) opHistory(w http.ResponseWriter, r *http.Request) {
	id, e1 := parseUUID(chi.URLParam(r, "id"))
	org, e2 := parseUUID(r.URL.Query().Get("organizer_id"))
	if e1 != nil || e2 != nil {
		write(w, 400, map[string]string{"error": "valid hold and organizer required"})
		return
	}
	entries, err := s.st.History(r.Context(), org, id)
	if err != nil {
		problem(w, err)
		return
	}
	write(w, 200, entries)
}

// replaceAllocations atomically replaces the pool's channel allocation set (TKT-78 /
// ADR-024). PUT of the complete desired state — repeating the request is a no-op, so no
// idempotency key is needed.
func (s *Server) replaceAllocations(w http.ResponseWriter, r *http.Request) {
	slot, err := parseUUID(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid slot id"})
		return
	}
	var in struct {
		OrganizerID uuid.UUID                 `json:"organizer_id"`
		Allocations []store.ChannelAllocation `json:"allocations"`
		// AllocationRevision is the set revision the caller believes it is replacing
		// (TKT-250). A POINTER because absent and zero are different answers: zero is
		// the revision of a pool nobody has edited yet, and a non-pointer would read
		// an omitted field as that legitimate value and admit a stale save.
		AllocationRevision *int64 `json:"allocation_revision"`
	}
	if err := httpx.DecodeJSON(w, r, &in, 1<<20); err != nil || in.OrganizerID == uuid.Nil || in.Allocations == nil {
		write(w, 400, map[string]string{"error": "invalid allocation request"})
		return
	}
	// The revision is REQUIRED of the back office and optional for the shared internal
	// token (TKT-250). The split is possible because ADR-057 gave inventory its own
	// staff credential, so the guard can tell the two apart; the contract cannot
	// express "required for one credential class", so the schema keeps it optional and
	// the decision lives here.
	//
	// WHY THE SPLIT rather than requiring it of everyone: the back office is where two
	// humans race, and it is the only caller that renders a form from a read. The
	// service-to-service path is machine-driven and re-derives its whole set per call,
	// so a precondition would buy it nothing and break eight smoke call sites.
	//
	// DECIDED BEFORE THE STORE CALL, and that is load-bearing rather than stylistic:
	// staff_credential_test.go drives this handler with a nil store, so a check placed
	// after the store call would panic instead of answering 400.
	if callerCredential(r) == credentialStaff && in.AllocationRevision == nil {
		write(w, 400, map[string]string{"error": "allocation_revision is required"})
		return
	}
	seen := map[string]bool{}
	for _, a := range in.Allocations {
		if seen[a.Channel] {
			write(w, 400, map[string]string{"error": "duplicate channel " + a.Channel})
			return
		}
		seen[a.Channel] = true
	}
	out, err := s.st.ReplaceChannelAllocations(r.Context(), in.OrganizerID, slot, in.Allocations, in.AllocationRevision)
	if err != nil {
		problem(w, err)
		return
	}
	write(w, 200, map[string]any{"slot_id": slot, "allocations": out})
}

// adjustCapacity is the staff capacity-adjustment operation (TKT-76 / ADR-026): raises
// apply freely; a cut below demand clamps to the invariant floor and blocks new claims
// until demand drains to the target — forward-only, never releasing anything.
func (s *Server) adjustCapacity(w http.ResponseWriter, r *http.Request) {
	slot, err := parseUUID(chi.URLParam(r, "id"))
	if err != nil {
		write(w, 400, map[string]string{"error": "invalid slot id"})
		return
	}
	var in struct {
		OrganizerID uuid.UUID `json:"organizer_id"`
		Capacity    int32     `json:"capacity"`
		Actor       string    `json:"actor"`
		Reason      string    `json:"reason"`
	}
	if err := httpx.DecodeJSON(w, r, &in, 1<<20); err != nil || in.OrganizerID == uuid.Nil {
		write(w, 400, map[string]string{"error": "invalid capacity adjustment request"})
		return
	}
	key, ok := idempotencyKey(w, r)
	if !ok {
		return
	}
	adj, replay, err := s.st.AdjustCapacity(r.Context(), in.OrganizerID, slot, in.Capacity, in.Actor, in.Reason, key)
	if err != nil {
		problem(w, err)
		return
	}
	code := 201
	if replay {
		code = 200
	}
	write(w, code, adj)
}

func (s *Server) capacityHistory(w http.ResponseWriter, r *http.Request) {
	slot, e1 := parseUUID(chi.URLParam(r, "id"))
	org, e2 := parseUUID(r.URL.Query().Get("organizer_id"))
	if e1 != nil || e2 != nil {
		write(w, 400, map[string]string{"error": "valid slot and organizer required"})
		return
	}
	entries, err := s.st.CapacityHistory(r.Context(), org, slot)
	if err != nil {
		problem(w, err)
		return
	}
	write(w, 200, entries)
}

func (s *Server) staffAvailability(w http.ResponseWriter, r *http.Request) {
	slot, e1 := parseUUID(chi.URLParam(r, "id"))
	org, e2 := parseUUID(r.URL.Query().Get("organizer_id"))
	if e1 != nil || e2 != nil {
		write(w, 400, map[string]string{"error": "valid slot and organizer required"})
		return
	}
	a, err := s.st.StaffAvailability(r.Context(), org, slot)
	if err != nil {
		problem(w, err)
		return
	}
	write(w, 200, a)
}
