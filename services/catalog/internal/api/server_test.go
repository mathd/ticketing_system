package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	apispec "ticketing/services/catalog/api"
	"ticketing/services/catalog/internal/store"
)

// fakeStore is the API's in-memory persistence fake. It mirrors the referential/tenancy checks
// the SQL enforces; the real queries are exercised by the smoke suite.
// The fake never writes through a transaction, so it announces no cache
// invalidations. The cache's own tests drive invalidation directly.
func (f *fakeStore) RegisterPublicReadInvalidator(func(store.PublicReadScope)) {}

type fakeStore struct {
	displayNamesErr error
	// unknownOrganizer makes the three creating methods that map an unknown
	// organizer FK to ErrNotFound in the real store — CreateVenue, CreateEvent,
	// CreateChannel (postgres.go:70, postgres.go:121, channels_postgres.go:61) —
	// reproduce that at this tier (TKT-178). The fake otherwise inserts
	// unconditionally, so there was no way to drive the handler's 404 branch and
	// therefore no way to observe ADR-028 laundering it into a 500.
	//
	// It is uuid.Nil when unset, and the handler can never be reached with
	// uuid.Nil: the organizer comes from a verified assertion (ADR-058), never
	// from the body. So an unset seam changes nothing for every other test.
	unknownOrganizer uuid.UUID
	// organizerSeen records the organizer each transition method was called with
	// (TKT-251). It exists ONLY so the wiring test can assert the handler passed
	// the VERIFIED organizer rather than uuid.Nil or a request-derived value; it
	// is deliberately not used for scoping. Scoping asserted here would prove the
	// fake and the handler agree and nothing about the SQL — the predicate is
	// proven in internal/store/organizer_predicate_smoke_test.go, at the tier the
	// mechanism lives.
	organizerSeen  map[string]uuid.UUID
	venues         map[uuid.UUID]store.Venue
	events         map[uuid.UUID]store.Event
	performances   map[uuid.UUID]store.Performance
	ticketTypes    map[uuid.UUID]store.TicketType
	series         map[uuid.UUID]store.Series
	seasons        map[uuid.UUID]store.Season
	festivals      map[uuid.UUID]store.Festival
	emitted        map[uuid.UUID]bool // performance id -> event_emitted_at set
	archiveEmitted map[uuid.UUID]bool
	closureEmitted map[uuid.UUID]int32 // performance id -> closure_emitted_version
	seatMaps       map[uuid.UUID]store.SeatMap
	seatMapEmitted map[uuid.UUID]bool            // seat map id -> seat_map.published event_emitted_at set
	families       map[uuid.UUID]uuid.UUID       // seat map id -> its map_family_id (TKT-105)
	pins           map[uuid.UUID]map[string]bool // map_family_id -> pinned seat identities (TKT-104/105)
	seatSections   map[uuid.UUID]fakeSection
	seatRows       map[uuid.UUID]fakeRow
	seatSeats      map[uuid.UUID]fakeSeat
	pinPage        []store.SeatMapPin // what ListSeatMapPins hands back (TKT-112)
	pinLimits      []int              // the limits it was asked for
	pinCalls       []store.BatchPinInput
	pinErr         error
	unpinCalls     []store.BatchPinInput
	unpinErr       error
	// TKT-151 pricing. The fake holds rules keyed by the ticket type they were
	// seeded against, and runs the REAL pure comparator over them — the point of
	// the API tests is the handler and the contract mapping, not a second
	// re-implementation of ADR-036 §4 that could agree with a wrong resolver.
	priceRules     map[uuid.UUID][]store.PriceRule
	priceScope     map[uuid.UUID]store.PricingScopes
	feeRules       map[uuid.UUID][]store.FeeRule
	splitSchedules map[uuid.UUID][]store.SplitSchedule
	// TKT-190 staff sign-in, keyed by normalized identifier.
	staffAccounts  map[string]staffAuthResult
	staffAuthErr   error
	staffAuthCalls int
	// TKT-235 the sales-channel registry, keyed by channel id.
	channels map[uuid.UUID]store.Channel
}

// fakeSection/fakeRow/fakeSeat carry the parent linkage the SQL enforces via
// FKs, so the in-memory store can mirror the same referential/uniqueness checks.
type fakeSection struct {
	store.SeatMapSection
	seatMapID uuid.UUID
}
type fakeRow struct {
	store.SeatMapRow
	seatMapID   uuid.UUID
	sectionID   uuid.UUID
	sectionName string
}
type fakeSeat struct {
	store.SeatMapSeat
	seatMapID uuid.UUID
	rowID     uuid.UUID
}

// staffAuthResult is one seeded staff credential for the handler tests: the
// principal to hand back, and the single password that resolves to it.
type staffAuthResult struct {
	account  store.StaffAccount
	password string
}

// errStaffStoreBroken stands for "the lookup itself failed" — a dead database,
// not a bad password. The handler must never report it as a credential verdict.
var errStaffStoreBroken = errors.New("staff store unreachable")

// AuthenticateStaff mirrors the real store's contract: one error value for every
// credential failure, whatever the cause. The KDF-timing property it rests on is
// proven in the store package (staff_test.go counts comparisons); here the point
// is only the handler's mapping onto declared responses.
func (f *fakeStore) AuthenticateStaff(_ context.Context, identifier, password string) (store.StaffAccount, error) {
	f.staffAuthCalls++
	if f.staffAuthErr != nil {
		return store.StaffAccount{}, f.staffAuthErr
	}
	got, ok := f.staffAccounts[strings.ToLower(strings.TrimSpace(identifier))]
	if !ok || got.password != password {
		return store.StaffAccount{}, store.ErrStaffCredentialsInvalid
	}
	return got.account, nil
}

func newFakeStore() *fakeStore {
	return &fakeStore{
		staffAccounts:  map[string]staffAuthResult{},
		venues:         map[uuid.UUID]store.Venue{},
		events:         map[uuid.UUID]store.Event{},
		performances:   map[uuid.UUID]store.Performance{},
		ticketTypes:    map[uuid.UUID]store.TicketType{},
		series:         map[uuid.UUID]store.Series{},
		seasons:        map[uuid.UUID]store.Season{},
		festivals:      map[uuid.UUID]store.Festival{},
		emitted:        map[uuid.UUID]bool{},
		archiveEmitted: map[uuid.UUID]bool{},
		closureEmitted: map[uuid.UUID]int32{},
		seatMaps:       map[uuid.UUID]store.SeatMap{},
		families:       map[uuid.UUID]uuid.UUID{},
		pins:           map[uuid.UUID]map[string]bool{},
		seatSections:   map[uuid.UUID]fakeSection{},
		seatRows:       map[uuid.UUID]fakeRow{},
		seatSeats:      map[uuid.UUID]fakeSeat{},
	}
}

// --- Seat-map authoring (US-019). Mirrors the SQL parent-scoping + draft
// requirement + UNIQUE constraints so the handler tests exercise the same
// referential surface the smoke suite proves against real Postgres. ---

func (f *fakeStore) CreateSeatMap(_ context.Context, in store.SeatMapInput) (store.SeatMap, error) {
	v, ok := f.venues[in.VenueID]
	if !ok || v.OrganizerID != in.OrganizerID {
		return store.SeatMap{}, fmt.Errorf("venue: %w", store.ErrNotFound)
	}
	m := store.SeatMap{ID: uuid.New(), OrganizerID: in.OrganizerID, VenueID: in.VenueID,
		Name: in.Name, Version: 1, Status: "draft", CreatedAt: time.Now().UTC()}
	f.seatMaps[m.ID] = m
	f.families[m.ID] = m.ID // a new draft map starts its own family (id == family key)
	return m, nil
}

// seatMapHasSeats reports whether any seat belongs to this version (TKT-318). It is the
// fake's counterpart to the store's seat existence check, and it is per version id.
func (f *fakeStore) seatMapHasSeats(id uuid.UUID) bool {
	for _, s := range f.seatSeats {
		if s.seatMapID == id {
			return true
		}
	}
	return false
}

func (f *fakeStore) draftMap(id, org uuid.UUID) (store.SeatMap, bool) {
	m, ok := f.seatMaps[id]
	return m, ok && m.OrganizerID == org && m.Status == "draft"
}

func (f *fakeStore) recordOrganizer(method string, organizerID uuid.UUID) {
	if f.organizerSeen == nil {
		f.organizerSeen = map[string]uuid.UUID{}
	}
	f.organizerSeen[method] = organizerID
}

func (f *fakeStore) PublishSeatMap(_ context.Context, organizerID, id uuid.UUID) (store.SeatMap, bool, error) {
	f.recordOrganizer("PublishSeatMap", organizerID)
	// TKT-251: the fake refuses a row the caller does not own, exactly as the
	// SQL predicate does — otherwise the API tier proves the handler and the
	// fake agree and nothing about the boundary.
	if row, ok := f.seatMaps[id]; ok && row.OrganizerID != organizerID {
		return store.SeatMap{}, false, store.ErrNotFound
	}
	m, ok := f.seatMaps[id]
	if !ok {
		return store.SeatMap{}, false, fmt.Errorf("seat map: %w", store.ErrNotFound)
	}
	if m.Status == "archived" {
		return store.SeatMap{}, false, store.ErrIllegalTransition
	}
	if m.Status != "published" {
		// TKT-318: the store flips a draft only when it has seats.
		if !f.seatMapHasSeats(id) {
			return store.SeatMap{}, false, store.ErrSeatMapSeatless
		}
		now := time.Now().UTC()
		m.Status = "published"
		m.PublishedAt = &now
		f.seatMaps[id] = m
	}
	if f.seatMapEmitted == nil {
		f.seatMapEmitted = map[uuid.UUID]bool{}
	}
	return m, !f.seatMapEmitted[id], nil
}

func (f *fakeStore) MarkSeatMapEventEmitted(_ context.Context, id uuid.UUID) error {
	if f.seatMapEmitted == nil {
		f.seatMapEmitted = map[uuid.UUID]bool{}
	}
	f.seatMapEmitted[id] = true
	return nil
}

// currentPublishedInFamily returns the highest published version of the family
// that mapID belongs to (mirrors lockCurrentPublishedVersion). ok is false when
// mapID is unknown or the family has no published version.
func (f *fakeStore) currentPublishedInFamily(mapID, org uuid.UUID) (store.SeatMap, bool) {
	seed, ok := f.seatMaps[mapID]
	if !ok || seed.OrganizerID != org {
		return store.SeatMap{}, false
	}
	fam := f.families[mapID] // family key; seeded on create, inherited on edit
	var best store.SeatMap
	found := false
	for id, m := range f.seatMaps {
		if f.families[id] == fam && m.Status == "published" && (!found || m.Version > best.Version) {
			best, found = m, true
		}
	}
	return best, found
}

// pinSeat seeds a pin on a family (test helper; TKT-80 does this in prod). The
// pin is family-scoped and version-independent, keyed by the seat identity.
func (f *fakeStore) pinSeat(anyVersionID uuid.UUID, identity string) {
	if f.pins == nil {
		f.pins = map[uuid.UUID]map[string]bool{}
	}
	fam := f.families[anyVersionID]
	if f.pins[fam] == nil {
		f.pins[fam] = map[string]bool{}
	}
	f.pins[fam][identity] = true
}

// EditSeatMap mirrors the store contract (TKT-104/ADR-029) in memory: resolve
// the family's current published version, reject if the submitted geometry drops
// any pinned identity, else create a new published version (version+1) with the
// new geometry. The authoritative behaviour is proven by the store smoke tests;
// this fake exists so the HTTP handler can be tested without Postgres.
func (f *fakeStore) EditSeatMap(_ context.Context, in store.EditSeatMapInput) (store.SeatMap, bool, error) {
	// TKT-318: an edit with no seats is refused before the family is resolved, as in the store.
	seats := 0
	for _, sec := range in.Sections {
		for _, row := range sec.Rows {
			seats += len(row.Seats)
		}
	}
	if seats == 0 {
		return store.SeatMap{}, false, store.ErrSeatMapSeatless
	}
	cur, ok := f.currentPublishedInFamily(in.SeatMapID, in.OrganizerID)
	if !ok {
		return store.SeatMap{}, false, fmt.Errorf("seat map: %w", store.ErrNotFound)
	}
	// Compose the submitted geometry's identities; a duplicate is a conflict.
	newIdentities := map[string]bool{}
	for _, sec := range in.Sections {
		for _, row := range sec.Rows {
			for _, seat := range row.Seats {
				id, err := store.ComposeSeatIdentity(sec.Name, row.Label, seat.Label)
				if err != nil {
					return store.SeatMap{}, false, err
				}
				if newIdentities[id] {
					return store.SeatMap{}, false, fmt.Errorf("seat identity: %w", store.ErrSeatMapConflict)
				}
				newIdentities[id] = true
			}
		}
	}
	// Every currently-pinned identity must survive.
	fam := f.families[in.SeatMapID]
	for identity := range f.pins[fam] {
		if !newIdentities[identity] {
			return store.SeatMap{}, false, store.ErrSeatMapEditOrphansPinned
		}
	}
	// Create the new published version.
	now := time.Now().UTC()
	nv := store.SeatMap{
		ID: uuid.New(), OrganizerID: cur.OrganizerID, VenueID: cur.VenueID, Name: cur.Name,
		Version: cur.Version + 1, Status: "published", PublishedAt: &now, CreatedAt: now,
	}
	f.seatMaps[nv.ID] = nv
	f.families[nv.ID] = fam
	// Materialize the new version's seats (so a subsequent edit/pin sees them).
	for _, sec := range in.Sections {
		for _, row := range sec.Rows {
			for _, seat := range row.Seats {
				sid := sec.Name + "/" + row.Label + "/" + seat.Label
				f.seatSeats[uuid.New()] = fakeSeat{
					SeatMapSeat: store.SeatMapSeat{ID: uuid.New(), SeatIdentity: sid, Label: seat.Label, Position: seat.Position},
					seatMapID:   nv.ID,
				}
			}
		}
	}
	if f.seatMapEmitted == nil {
		f.seatMapEmitted = map[uuid.UUID]bool{}
	}
	return nv, !f.seatMapEmitted[nv.ID], nil
}

func (f *fakeStore) ListSeatMapVersions(_ context.Context, seatMapID uuid.UUID) ([]store.SeatMap, error) {
	fam, ok := f.families[seatMapID]
	if !ok {
		return nil, fmt.Errorf("seat map: %w", store.ErrNotFound)
	}
	var out []store.SeatMap
	for id, m := range f.seatMaps {
		if f.families[id] == fam {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version > out[j].Version }) // newest first
	if len(out) == 0 {
		return nil, fmt.Errorf("seat map: %w", store.ErrNotFound)
	}
	return out, nil
}

func (f *fakeStore) UpdateVenueGACapacity(_ context.Context, in store.VenueGACapacityInput) (store.Venue, error) {
	v, ok := f.venues[in.VenueID]
	if !ok || v.OrganizerID != in.OrganizerID {
		return store.Venue{}, fmt.Errorf("venue: %w", store.ErrNotFound)
	}
	v.GACapacity = in.GACapacity
	f.venues[in.VenueID] = v
	return v, nil
}

func (f *fakeStore) PinSeats(_ context.Context, in store.BatchPinInput) error {
	f.pinCalls = append(f.pinCalls, in)
	return f.pinErr
}

func (f *fakeStore) UnpinSeats(_ context.Context, in store.BatchPinInput) error {
	f.unpinCalls = append(f.unpinCalls, in)
	return f.unpinErr
}

func (f *fakeStore) ListSeatMapPins(_ context.Context, _ uuid.UUID, limit int) ([]store.SeatMapPin, error) {
	f.pinLimits = append(f.pinLimits, limit)
	return f.pinPage, nil
}

func (f *fakeStore) AddSeatMapSection(_ context.Context, in store.SeatMapSectionInput) (store.SeatMapSection, error) {
	if _, ok := f.draftMap(in.SeatMapID, in.OrganizerID); !ok {
		return store.SeatMapSection{}, fmt.Errorf("seat map: %w", store.ErrNotFound)
	}
	for _, s := range f.seatSections {
		if s.seatMapID == in.SeatMapID && (s.Name == in.Name || s.Position == in.Position) {
			return store.SeatMapSection{}, fmt.Errorf("section: %w", store.ErrSeatMapConflict)
		}
	}
	sec := store.SeatMapSection{ID: uuid.New(), Name: in.Name, Position: in.Position}
	f.seatSections[sec.ID] = fakeSection{SeatMapSection: sec, seatMapID: in.SeatMapID}
	return sec, nil
}

func (f *fakeStore) AddSeatMapRow(_ context.Context, in store.SeatMapRowInput) (store.SeatMapRow, error) {
	sec, ok := f.seatSections[in.SectionID]
	if !ok || sec.seatMapID != in.SeatMapID {
		return store.SeatMapRow{}, fmt.Errorf("section: %w", store.ErrNotFound)
	}
	if _, ok := f.draftMap(in.SeatMapID, in.OrganizerID); !ok {
		return store.SeatMapRow{}, fmt.Errorf("section: %w", store.ErrNotFound)
	}
	for _, r := range f.seatRows {
		if r.sectionID == in.SectionID && (r.Label == in.Label || r.Position == in.Position) {
			return store.SeatMapRow{}, fmt.Errorf("row: %w", store.ErrSeatMapConflict)
		}
	}
	row := store.SeatMapRow{ID: uuid.New(), Label: in.Label, Position: in.Position}
	f.seatRows[row.ID] = fakeRow{SeatMapRow: row, seatMapID: in.SeatMapID, sectionID: in.SectionID, sectionName: sec.Name}
	return row, nil
}

func (f *fakeStore) AddSeatMapSeat(_ context.Context, in store.SeatMapSeatInput) (store.SeatMapSeat, error) {
	row, ok := f.seatRows[in.RowID]
	if !ok || row.seatMapID != in.SeatMapID {
		return store.SeatMapSeat{}, fmt.Errorf("row: %w", store.ErrNotFound)
	}
	if _, ok := f.draftMap(in.SeatMapID, in.OrganizerID); !ok {
		return store.SeatMapSeat{}, fmt.Errorf("row: %w", store.ErrNotFound)
	}
	identity, err := store.ComposeSeatIdentity(row.sectionName, row.Label, in.Label)
	if err != nil {
		return store.SeatMapSeat{}, err
	}
	for _, s := range f.seatSeats {
		if s.seatMapID == in.SeatMapID && s.SeatIdentity == identity {
			return store.SeatMapSeat{}, fmt.Errorf("seat identity: %w", store.ErrSeatMapConflict)
		}
		if s.rowID == in.RowID && s.Position == in.Position {
			return store.SeatMapSeat{}, fmt.Errorf("seat position: %w", store.ErrSeatMapConflict)
		}
	}
	seat := store.SeatMapSeat{ID: uuid.New(), SeatIdentity: identity, Label: in.Label, Position: in.Position}
	f.seatSeats[seat.ID] = fakeSeat{SeatMapSeat: seat, seatMapID: in.SeatMapID, rowID: in.RowID}
	return seat, nil
}

func (f *fakeStore) GetSeatMapGeometry(_ context.Context, seatMapID uuid.UUID) (store.SeatMapGeometry, error) {
	m, ok := f.seatMaps[seatMapID]
	if !ok {
		return store.SeatMapGeometry{}, store.ErrNotFound
	}
	g := store.SeatMapGeometry{Map: m, Sections: []store.SeatMapSection{}}
	var secs []fakeSection
	for _, s := range f.seatSections {
		if s.seatMapID == seatMapID {
			secs = append(secs, s)
		}
	}
	sort.Slice(secs, func(i, j int) bool { return secs[i].Position < secs[j].Position })
	for _, fs := range secs {
		sec := fs.SeatMapSection
		sec.Rows = []store.SeatMapRow{}
		var rws []fakeRow
		for _, r := range f.seatRows {
			if r.sectionID == fs.ID {
				rws = append(rws, r)
			}
		}
		sort.Slice(rws, func(i, j int) bool { return rws[i].Position < rws[j].Position })
		for _, fr := range rws {
			row := fr.SeatMapRow
			row.Seats = []store.SeatMapSeat{}
			var sts []fakeSeat
			for _, st := range f.seatSeats {
				if st.rowID == fr.ID {
					sts = append(sts, st)
				}
			}
			sort.Slice(sts, func(i, j int) bool { return sts[i].Position < sts[j].Position })
			for _, fst := range sts {
				row.Seats = append(row.Seats, fst.SeatMapSeat)
			}
			sec.Rows = append(sec.Rows, row)
		}
		g.Sections = append(g.Sections, sec)
	}
	return g, nil
}

func (f *fakeStore) ListVenueSeatMaps(_ context.Context, venueID uuid.UUID) ([]store.SeatMap, error) {
	out := make([]store.SeatMap, 0)
	for _, m := range f.seatMaps {
		if m.VenueID == venueID {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Version != out[j].Version {
			return out[i].Version < out[j].Version
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	return out, nil
}

func (f *fakeStore) CreateFestival(_ context.Context, in store.FestivalInput) (store.Festival, error) {
	festival := store.Festival{
		ID: uuid.New(), OrganizerID: in.OrganizerID, Name: in.Name,
		SharedCapacity: in.SharedCapacity, Status: "draft", MemberIDs: []uuid.UUID{}, CreatedAt: time.Now().UTC(),
	}
	f.festivals[festival.ID] = festival
	return festival, nil
}

func (f *fakeStore) AttachDayToFestival(_ context.Context, organizerID, festivalID, performanceID uuid.UUID) (store.Festival, error) {
	f.recordOrganizer("AttachDayToFestival", organizerID)
	// TKT-251: both lookups organizer-scoped, mirroring the SQL.
	festival, ok := f.festivals[festivalID]
	if !ok || festival.OrganizerID != organizerID {
		return store.Festival{}, store.ErrNotFound
	}
	performance, ok := f.performances[performanceID]
	if !ok || performance.OrganizerID != organizerID {
		return store.Festival{}, store.ErrNotFound
	}
	if performance.Kind != store.KindFestivalDay {
		return store.Festival{}, store.ErrSlotKindMismatch
	}
	if festival.Status != "draft" {
		return store.Festival{}, store.ErrFestivalNotDraft
	}
	if performance.Status != "draft" {
		return store.Festival{}, store.ErrMembershipFrozen
	}
	if performance.CapacityGroupID != nil {
		return store.Festival{}, store.ErrAlreadyGrouped
	}
	performance.CapacityGroupID = &festivalID
	f.performances[performanceID] = performance
	festival.MemberIDs = append(festival.MemberIDs, performanceID)
	sort.Slice(festival.MemberIDs, func(i, j int) bool { return festival.MemberIDs[i].String() < festival.MemberIDs[j].String() })
	f.festivals[festivalID] = festival
	return festival, nil
}

func (f *fakeStore) CreateSeries(_ context.Context, in store.SeriesInput) (store.Series, error) {
	ev, ok := f.events[in.EventID]
	if !ok {
		return store.Series{}, store.ErrNotFound
	}
	if ev.OrganizerID != in.OrganizerID {
		return store.Series{}, store.ErrOrganizerMismatch
	}
	s := store.Series{ID: uuid.New(), OrganizerID: in.OrganizerID, EventID: in.EventID, Name: in.Name, Members: []store.SeriesMember{}, CreatedAt: time.Now().UTC()}
	f.series[s.ID] = s
	return s, nil
}
func (f *fakeStore) AttachPerformanceToSeries(_ context.Context, organizerID, seriesID, performanceID uuid.UUID, position int32) (store.Series, error) {
	f.recordOrganizer("AttachPerformanceToSeries", organizerID)
	// TKT-251: both lookups are organizer-scoped in the SQL, so the fake scopes
	// both too. A fake that kept the old two-row comparison would answer 400
	// where production answers 404, and the API-tier contract tests would pin the
	// distinguishable behaviour this ticket removes (ai-review [high]).
	s, ok := f.series[seriesID]
	if !ok || s.OrganizerID != organizerID {
		return store.Series{}, store.ErrNotFound
	}
	p, ok := f.performances[performanceID]
	if !ok || p.OrganizerID != organizerID {
		return store.Series{}, store.ErrNotFound
	}
	// Same-tenant, different event: the caller owns both rows, so this stays a
	// mismatch rather than collapsing into not-found.
	if p.EventID != s.EventID {
		return store.Series{}, store.ErrOrganizerMismatch
	}
	if p.Status != "draft" {
		return store.Series{}, store.ErrMembershipFrozen
	}
	for _, member := range s.Members {
		if f.performances[member.PerformanceID].Status != "draft" {
			return store.Series{}, store.ErrMembershipFrozen
		}
	}
	for _, other := range f.series {
		for _, m := range other.Members {
			if m.PerformanceID == performanceID || other.ID == seriesID && m.Position == position {
				return store.Series{}, store.ErrMembershipConflict
			}
		}
	}
	s.Members = append(s.Members, store.SeriesMember{PerformanceID: performanceID, Position: position})
	sort.Slice(s.Members, func(i, j int) bool { return s.Members[i].Position < s.Members[j].Position })
	f.series[s.ID] = s
	return s, nil
}
func (f *fakeStore) CreateSeason(_ context.Context, in store.SeasonInput) (store.Season, error) {
	s := store.Season{ID: uuid.New(), OrganizerID: in.OrganizerID, Name: in.Name, SeriesIDs: []uuid.UUID{}, EventIDs: []uuid.UUID{}, CreatedAt: time.Now().UTC()}
	f.seasons[s.ID] = s
	return s, nil
}
func (f *fakeStore) AttachSeriesToSeason(_ context.Context, organizerID, seasonID, seriesID uuid.UUID) (store.Season, error) {
	f.recordOrganizer("AttachSeriesToSeason", organizerID)
	// TKT-251: both lookups organizer-scoped, mirroring the SQL.
	s, ok := f.seasons[seasonID]
	if !ok || s.OrganizerID != organizerID {
		return store.Season{}, store.ErrNotFound
	}
	series, ok := f.series[seriesID]
	if !ok || series.OrganizerID != organizerID {
		return store.Season{}, store.ErrNotFound
	}
	for _, id := range s.SeriesIDs {
		if id == seriesID {
			return store.Season{}, store.ErrMembershipConflict
		}
	}
	s.SeriesIDs = append(s.SeriesIDs, seriesID)
	f.seasons[s.ID] = s
	return s, nil
}
func (f *fakeStore) AttachEventToSeason(_ context.Context, organizerID, seasonID, eventID uuid.UUID) (store.Season, error) {
	f.recordOrganizer("AttachEventToSeason", organizerID)
	// TKT-251: both lookups organizer-scoped, mirroring the SQL.
	s, ok := f.seasons[seasonID]
	if !ok || s.OrganizerID != organizerID {
		return store.Season{}, store.ErrNotFound
	}
	ev, ok := f.events[eventID]
	if !ok || ev.OrganizerID != organizerID {
		return store.Season{}, store.ErrNotFound
	}
	for _, id := range s.EventIDs {
		if id == eventID {
			return store.Season{}, store.ErrMembershipConflict
		}
	}
	s.EventIDs = append(s.EventIDs, eventID)
	f.seasons[s.ID] = s
	return s, nil
}

func (f *fakeStore) CreateVenue(_ context.Context, in store.VenueInput) (store.Venue, error) {
	if err := f.rejectUnknownOrganizer(in.OrganizerID); err != nil {
		return store.Venue{}, err
	}
	v := store.Venue{ID: uuid.New(), OrganizerID: in.OrganizerID, Name: in.Name,
		GACapacity: in.GACapacity, CreatedAt: time.Now().UTC()}
	f.venues[v.ID] = v
	return v, nil
}

func (f *fakeStore) ListVenues(_ context.Context, organizerID uuid.UUID) ([]store.Venue, error) {
	out := make([]store.Venue, 0)
	for _, v := range f.venues {
		if v.OrganizerID == organizerID {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// rejectUnknownOrganizer reproduces the real store's unknown-organizer FK
// violation (TKT-178). See fakeStore.unknownOrganizer.
func (f *fakeStore) rejectUnknownOrganizer(organizerID uuid.UUID) error {
	if f.unknownOrganizer != uuid.Nil && organizerID == f.unknownOrganizer {
		return fmt.Errorf("organizer: %w", store.ErrNotFound)
	}
	return nil
}

func (f *fakeStore) CreateEvent(_ context.Context, in store.EventInput) (store.Event, error) {
	if err := f.rejectUnknownOrganizer(in.OrganizerID); err != nil {
		return store.Event{}, err
	}
	e := store.Event{ID: uuid.New(), OrganizerID: in.OrganizerID, Name: in.Name,
		Description: in.Description, CreatedAt: time.Now().UTC()}
	f.events[e.ID] = e
	return e, nil
}

func (f *fakeStore) CreatePerformance(_ context.Context, in store.PerformanceInput) (store.Performance, error) {
	ev, ok := f.events[in.EventID]
	if !ok {
		return store.Performance{}, fmt.Errorf("event: %w", store.ErrNotFound)
	}
	v, ok := f.venues[in.VenueID]
	if !ok {
		return store.Performance{}, fmt.Errorf("venue: %w", store.ErrNotFound)
	}
	if ev.OrganizerID != in.OrganizerID || v.OrganizerID != in.OrganizerID {
		return store.Performance{}, store.ErrOrganizerMismatch
	}
	kind := in.Kind
	if kind == "" {
		kind = store.KindPerformance
	}
	// Seated validation mirrors the real store (TKT-103): the map must exist,
	// be published, and share the slot's organizer AND venue; a festival day
	// cannot be seated.
	if in.SeatMapID != nil {
		if kind == store.KindFestivalDay {
			return store.Performance{}, fmt.Errorf("festival day cannot be seated: %w", store.ErrIllegalTransition)
		}
		m, ok := f.seatMaps[*in.SeatMapID]
		if !ok {
			return store.Performance{}, fmt.Errorf("seat map: %w", store.ErrNotFound)
		}
		if m.OrganizerID != in.OrganizerID || m.VenueID != in.VenueID {
			return store.Performance{}, store.ErrOrganizerMismatch
		}
		if m.Status != "published" {
			return store.Performance{}, store.ErrSeatMapNotPublished
		}
		// TKT-318: a version with no seats cannot seat a slot.
		if !f.seatMapHasSeats(*in.SeatMapID) {
			return store.Performance{}, store.ErrSeatMapSeatless
		}
	}
	re := in.ReEntry
	if re.Mode == "" {
		re.Mode = "single"
	}
	p := store.Performance{ID: uuid.New(), OrganizerID: in.OrganizerID, EventID: in.EventID,
		VenueID: in.VenueID, Kind: kind, StartsAt: in.StartsAt, OperatingDate: in.OperatingDate,
		OpensAt: in.OpensAt, ClosesAt: in.ClosesAt, Timezone: in.Timezone, ReEntry: re,
		Closure:   store.Closure{Status: "open"},
		SeatMapID: in.SeatMapID,
		Status:    "draft", Capacity: v.GACapacity, CreatedAt: time.Now().UTC()}
	f.performances[p.ID] = p
	return p, nil
}

func (f *fakeStore) CreateTicketType(_ context.Context, in store.TicketTypeInput) (store.TicketType, error) {
	p, ok := f.performances[in.PerformanceID]
	if !ok {
		return store.TicketType{}, fmt.Errorf("performance: %w", store.ErrNotFound)
	}
	if p.OrganizerID != in.OrganizerID {
		return store.TicketType{}, store.ErrOrganizerMismatch
	}
	tt := store.TicketType{ID: uuid.New(), OrganizerID: in.OrganizerID,
		PerformanceID: in.PerformanceID, Name: in.Name,
		PriceAmount: in.PriceAmount, Currency: in.Currency, CreatedAt: time.Now().UTC()}
	f.ticketTypes[tt.ID] = tt
	return tt, nil
}

func (f *fakeStore) GetTicketType(_ context.Context, id uuid.UUID) (store.TicketType, error) {
	tt, ok := f.ticketTypes[id]
	if !ok {
		return store.TicketType{}, store.ErrNotFound
	}
	return tt, nil
}

// CreatePriceRule mirrors the SQL write gate's contract: a scope_id that names
// no seeded entity of that kind is ErrNotFound and nothing is stored.
func (f *fakeStore) CreatePriceRule(_ context.Context, in store.PriceRuleInput) (store.PriceRule, error) {
	known := false
	switch in.ScopeLevel {
	case store.ScopeTicketType:
		_, known = f.ticketTypes[in.ScopeID]
	case store.ScopeSlot:
		_, known = f.performances[in.ScopeID]
	case store.ScopeSeries:
		_, known = f.series[in.ScopeID]
	case store.ScopeEvent:
		_, known = f.events[in.ScopeID]
	case store.ScopeVenue:
		_, known = f.venues[in.ScopeID]
	}
	if !known {
		return store.PriceRule{}, store.ErrNotFound
	}
	r := store.PriceRule{
		ID: uuid.New(), OrganizerID: in.OrganizerID, ScopeLevel: in.ScopeLevel,
		ScopeID: in.ScopeID, ActionKind: store.ActionAbsolute, Amount: in.Amount,
		Currency: in.Currency, Priority: in.Priority,
		ForceAncestorOverride: in.ForceAncestorOverride,
		EffectiveFrom:         in.EffectiveFrom,
		EffectiveUntil:        in.EffectiveUntil,
		CreatedAt:             time.Now().UTC(),
	}
	if f.priceRules == nil {
		f.priceRules = map[uuid.UUID][]store.PriceRule{}
	}
	f.priceRules[in.ScopeID] = append(f.priceRules[in.ScopeID], r)
	return r, nil
}

func (f *fakeStore) ResolveTicketTypePrice(_ context.Context, ticketTypeID uuid.UUID, channel *string, at time.Time) (store.RuleSelection, error) {
	tt, ok := f.ticketTypes[ticketTypeID]
	if !ok {
		return store.RuleSelection{}, store.ErrNotFound
	}
	scopes, ok := f.priceScope[ticketTypeID]
	if !ok {
		scopes = store.PricingScopes{TicketTypeID: ticketTypeID}
	}
	scopes.TicketTypeID = ticketTypeID
	var rules []store.PriceRule
	for _, id := range []uuid.UUID{scopes.TicketTypeID, scopes.SlotID, scopes.EventID, scopes.VenueID} {
		rules = append(rules, f.priceRules[id]...)
	}
	if scopes.SeriesID != nil {
		rules = append(rules, f.priceRules[*scopes.SeriesID]...)
	}
	// Runs the REAL comparator, channel and all — the point of the API tests is
	// the handler and the contract mapping, not a second re-implementation of
	// ADR-046 §4's channel semantics that could agree with a wrong resolver.
	sel, err := store.SelectPricingRule(at, store.PricingCandidates{
		BasePrice: store.Money{Amount: tt.PriceAmount, Currency: tt.Currency},
		Scopes:    scopes,
		Rules:     rules,
		Channel:   channel,
	})
	if err != nil {
		return store.RuleSelection{}, err
	}
	sel.OrganizerID = tt.OrganizerID
	return sel, nil
}

// CreateFeeRule mirrors the SQL write gate's contract, exactly as
// CreatePriceRule does: a scope_id that names no seeded entity of that kind is
// ErrNotFound and nothing is stored.
func (f *fakeStore) CreateFeeRule(_ context.Context, in store.FeeRuleInput) (store.FeeRule, error) {
	known := false
	switch in.ScopeLevel {
	case store.ScopeTicketType:
		_, known = f.ticketTypes[in.ScopeID]
	case store.ScopeSlot:
		_, known = f.performances[in.ScopeID]
	case store.ScopeSeries:
		_, known = f.series[in.ScopeID]
	case store.ScopeEvent:
		_, known = f.events[in.ScopeID]
	case store.ScopeVenue:
		_, known = f.venues[in.ScopeID]
	}
	if !known {
		return store.FeeRule{}, store.ErrNotFound
	}
	r := store.FeeRule{
		ID: uuid.New(), OrganizerID: in.OrganizerID, ScopeLevel: in.ScopeLevel,
		ScopeID: in.ScopeID, FeeCode: in.FeeCode, Basis: in.Basis, Amount: in.Amount,
		RateBps: in.RateBps, Currency: in.Currency, Incidence: in.Incidence,
		ChannelCode: in.ChannelCode, Priority: in.Priority,
		ForceAncestorOverride: in.ForceAncestorOverride,
		EffectiveFrom:         in.EffectiveFrom,
		EffectiveUntil:        in.EffectiveUntil,
		CreatedAt:             time.Now().UTC(),
	}
	if f.feeRules == nil {
		f.feeRules = map[uuid.UUID][]store.FeeRule{}
	}
	f.feeRules[in.ScopeID] = append(f.feeRules[in.ScopeID], r)
	return r, nil
}

// ResolveTicketTypeFees runs the REAL comparator over the fake's rows, so the
// handler test exercises the same selection logic production does — a fake that
// invented its own answer would let the mapping and the comparator disagree
// forever.
func (f *fakeStore) ResolveTicketTypeFees(_ context.Context, ticketTypeID uuid.UUID, channel *string, at time.Time) (store.FeeSelection, error) {
	tt, ok := f.ticketTypes[ticketTypeID]
	if !ok {
		return store.FeeSelection{}, store.ErrNotFound
	}
	scopes, ok := f.priceScope[ticketTypeID]
	if !ok {
		scopes = store.PricingScopes{TicketTypeID: ticketTypeID}
	}
	scopes.TicketTypeID = ticketTypeID
	var rules []store.FeeRule
	for _, id := range []uuid.UUID{scopes.TicketTypeID, scopes.SlotID, scopes.EventID, scopes.VenueID} {
		rules = append(rules, f.feeRules[id]...)
	}
	if scopes.SeriesID != nil {
		rules = append(rules, f.feeRules[*scopes.SeriesID]...)
	}
	sel, err := store.SelectFeeRules(at, store.FeeCandidates{
		Currency: tt.Currency, Scopes: scopes, Channel: channel, Rules: rules,
	})
	if err != nil {
		return store.FeeSelection{}, err
	}
	var schedules []store.SplitSchedule
	for _, id := range []uuid.UUID{scopes.TicketTypeID, scopes.SlotID, scopes.EventID, scopes.VenueID} {
		schedules = append(schedules, f.splitSchedules[id]...)
	}
	if scopes.SeriesID != nil {
		schedules = append(schedules, f.splitSchedules[*scopes.SeriesID]...)
	}
	// Run the REAL selector, so the handler test cannot disagree with production
	// about which schedule wins.
	for i := range sel.Fees {
		sel.Fees[i].Split = store.SelectSplitSchedule(at, sel.Fees[i].FeeCode, channel, scopes, schedules)
	}
	sel.OrganizerID = tt.OrganizerID
	return sel, nil
}

// TKT-222. Deliberately ignores publication state, matching the real
// implementation: a wallet is mostly PAST purchases, so a resolver that only sees
// on-sale performances goes blank exactly where it is needed. A fake that filtered
// would hide that.
func (f *fakeStore) PerformanceDisplayNames(_ context.Context, ids []uuid.UUID) ([]store.PerformanceDisplayName, error) {
	if f.displayNamesErr != nil {
		return nil, f.displayNamesErr
	}
	out := make([]store.PerformanceDisplayName, 0, len(ids))
	for _, id := range ids {
		p, ok := f.performances[id]
		if !ok {
			continue // an unknown id is absent, not an error
		}
		out = append(out, store.PerformanceDisplayName{
			PerformanceID: id,
			EventName:     f.events[p.EventID].Name,
			StartsAt:      p.StartsAt,
			Timezone:      p.Timezone,
		})
	}
	return out, nil
}

func (f *fakeStore) GetPublishedPerformance(_ context.Context, id uuid.UUID) (store.Performance, error) {
	p, ok := f.performances[id]
	if !ok || p.Status != "published" {
		return store.Performance{}, store.ErrNotFound
	}
	return p, nil
}

func (f *fakeStore) GetPoolOfferState(_ context.Context, id uuid.UUID) (store.PoolOfferState, error) {
	if p, ok := f.performances[id]; ok {
		return store.PoolOfferState{Kind: "performance", Lifecycle: p.Status, Closure: p.Closure}, nil
	}
	if _, ok := f.festivals[id]; ok {
		return store.PoolOfferState{Kind: "festival"}, nil
	}
	return store.PoolOfferState{}, store.ErrNotFound
}

func (f *fakeStore) PublishPerformance(_ context.Context, organizerID, id uuid.UUID) (store.Performance, bool, error) {
	f.recordOrganizer("PublishPerformance", organizerID)
	// TKT-251: the fake refuses a row the caller does not own, exactly as the
	// SQL predicate does — otherwise the API tier proves the handler and the
	// fake agree and nothing about the boundary.
	if row, ok := f.performances[id]; ok && row.OrganizerID != organizerID {
		return store.Performance{}, false, store.ErrNotFound
	}
	p, ok := f.performances[id]
	if !ok {
		return store.Performance{}, false, store.ErrNotFound
	}
	if p.CapacityGroupID != nil {
		return store.Performance{}, false, store.ErrGroupedSlotLifecycle
	}
	if p.Status == "draft" && !f.hasTicketType(id) {
		return store.Performance{}, false, store.ErrNotSellable
	}
	if p.Status == "archived" {
		return store.Performance{}, false, store.ErrIllegalTransition
	}
	if p.Status == "draft" {
		now := time.Now().UTC()
		p.Status = "published"
		p.PublishedAt = &now
		f.performances[id] = p
	}
	return p, !f.emitted[id], nil
}

func (f *fakeStore) ArchivePerformance(_ context.Context, organizerID, id uuid.UUID) (store.Performance, bool, bool, error) {
	f.recordOrganizer("ArchivePerformance", organizerID)
	// TKT-251: the fake refuses a row the caller does not own, exactly as the
	// SQL predicate does — otherwise the API tier proves the handler and the
	// fake agree and nothing about the boundary.
	if row, ok := f.performances[id]; ok && row.OrganizerID != organizerID {
		return store.Performance{}, false, false, store.ErrNotFound
	}
	p, ok := f.performances[id]
	if !ok {
		return store.Performance{}, false, false, store.ErrNotFound
	}
	if p.CapacityGroupID != nil {
		return store.Performance{}, false, false, store.ErrGroupedSlotLifecycle
	}
	if p.Status == "draft" {
		return store.Performance{}, false, false, store.ErrIllegalTransition
	}
	if p.Status == "published" {
		if f.closureEmitted[id] < p.Closure.Version {
			return store.Performance{}, false, false, store.ErrClosurePending
		}
		now := time.Now().UTC()
		p.Status = "archived"
		p.ArchivedAt = &now
		f.performances[id] = p
	}
	return p, !f.emitted[id], !f.archiveEmitted[id], nil
}

func (f *fakeStore) hasTicketType(performanceID uuid.UUID) bool {
	for _, tt := range f.ticketTypes {
		if tt.PerformanceID == performanceID {
			return true
		}
	}
	return false
}

func (f *fakeStore) MarkPerformanceEventEmitted(_ context.Context, id uuid.UUID) error {
	f.emitted[id] = true
	return nil
}

func (f *fakeStore) MarkPerformanceArchiveEmitted(_ context.Context, id uuid.UUID) error {
	f.archiveEmitted[id] = true
	return nil
}

func (f *fakeStore) CloseSlot(_ context.Context, organizerID, id uuid.UUID, reason *string) (store.Performance, bool, bool, error) {
	f.recordOrganizer("CloseSlot", organizerID)
	// TKT-251: the fake refuses a row the caller does not own, exactly as the
	// SQL predicate does — otherwise the API tier proves the handler and the
	// fake agree and nothing about the boundary.
	if row, ok := f.performances[id]; ok && row.OrganizerID != organizerID {
		return store.Performance{}, false, false, store.ErrNotFound
	}
	return f.toggleClosure(id, "closed", reason)
}

func (f *fakeStore) ReopenSlot(_ context.Context, organizerID, id uuid.UUID) (store.Performance, bool, bool, error) {
	f.recordOrganizer("ReopenSlot", organizerID)
	// TKT-251: the fake refuses a row the caller does not own, exactly as the
	// SQL predicate does — otherwise the API tier proves the handler and the
	// fake agree and nothing about the boundary.
	if row, ok := f.performances[id]; ok && row.OrganizerID != organizerID {
		return store.Performance{}, false, false, store.ErrNotFound
	}
	return f.toggleClosure(id, "open", nil)
}

func (f *fakeStore) toggleClosure(id uuid.UUID, target string, reason *string) (store.Performance, bool, bool, error) {
	p, ok := f.performances[id]
	if !ok {
		return store.Performance{}, false, false, store.ErrNotFound
	}
	if p.Status != "published" {
		return store.Performance{}, false, false, store.ErrIllegalTransition
	}
	if p.Closure.Status == target {
		return p, !f.emitted[id], f.closureEmitted[id] < p.Closure.Version, nil
	}
	if f.closureEmitted[id] < p.Closure.Version {
		return store.Performance{}, false, false, store.ErrClosurePending
	}
	now := time.Now().UTC()
	p.Closure.Version++
	p.Closure.ChangedAt = &now
	if target == "closed" {
		p.Closure.Status = "closed"
		p.Closure.ClosedAt = &now
		p.Closure.Reason = reason
	} else {
		p.Closure.Status = "open"
		p.Closure.ClosedAt = nil
		p.Closure.Reason = nil
	}
	f.performances[id] = p
	return p, !f.emitted[id], true, nil
}

func (f *fakeStore) MarkClosureEmitted(_ context.Context, id uuid.UUID, version int32) error {
	if version > f.closureEmitted[id] {
		f.closureEmitted[id] = version
	}
	return nil
}

func (f *fakeStore) PublishSeries(ctx context.Context, organizerID, id uuid.UUID) ([]store.OwedPerformance, error) {
	f.recordOrganizer("PublishSeries", organizerID)
	if row, ok := f.series[id]; ok && row.OrganizerID != organizerID {
		return nil, store.ErrNotFound
	}
	return f.transitionSeries(ctx, id, "published")
}
func (f *fakeStore) ArchiveSeries(ctx context.Context, organizerID, id uuid.UUID) ([]store.OwedPerformance, error) {
	f.recordOrganizer("ArchiveSeries", organizerID)
	if row, ok := f.series[id]; ok && row.OrganizerID != organizerID {
		return nil, store.ErrNotFound
	}
	return f.transitionSeries(ctx, id, "archived")
}
func (f *fakeStore) transitionSeries(_ context.Context, id uuid.UUID, target string) ([]store.OwedPerformance, error) {
	s, ok := f.series[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	if len(s.Members) == 0 {
		return nil, store.ErrEmptySeries
	}
	for _, m := range s.Members {
		p := f.performances[m.PerformanceID]
		if target == "published" && p.Status == "archived" {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "archived member cannot be published", Cause: store.ErrIllegalTransition}
		}
		if target == "published" && !f.hasTicketType(p.ID) {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "member has no ticket type", Cause: store.ErrNotSellable}
		}
		if target == "archived" && p.Status == "draft" {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "draft member cannot be archived", Cause: store.ErrIllegalTransition}
		}
		if target == "archived" && f.closureEmitted[p.ID] < p.Closure.Version {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "member has an owed closure event", Cause: store.ErrClosurePending}
		}
	}
	out := []store.OwedPerformance{}
	for _, m := range s.Members {
		p := f.performances[m.PerformanceID]
		if target == "published" && p.Status == "draft" {
			now := time.Now().UTC()
			p.Status = "published"
			p.PublishedAt = &now
		}
		if target == "archived" && p.Status == "published" {
			now := time.Now().UTC()
			p.Status = "archived"
			p.ArchivedAt = &now
		}
		f.performances[p.ID] = p
		out = append(out, store.OwedPerformance{Performance: p, Owed: store.OwedEvents{Publication: !f.emitted[p.ID], Archive: target == "archived" && !f.archiveEmitted[p.ID]}})
	}
	return out, nil
}

func (f *fakeStore) PublishFestival(ctx context.Context, organizerID, id uuid.UUID) ([]store.OwedPerformance, error) {
	f.recordOrganizer("PublishFestival", organizerID)
	if row, ok := f.festivals[id]; ok && row.OrganizerID != organizerID {
		return nil, store.ErrNotFound
	}
	return f.transitionFestival(ctx, id, "published")
}

func (f *fakeStore) ArchiveFestival(ctx context.Context, organizerID, id uuid.UUID) ([]store.OwedPerformance, error) {
	f.recordOrganizer("ArchiveFestival", organizerID)
	if row, ok := f.festivals[id]; ok && row.OrganizerID != organizerID {
		return nil, store.ErrNotFound
	}
	return f.transitionFestival(ctx, id, "archived")
}

func (f *fakeStore) transitionFestival(_ context.Context, id uuid.UUID, target string) ([]store.OwedPerformance, error) {
	festival, ok := f.festivals[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	if len(festival.MemberIDs) == 0 {
		return nil, store.ErrEmptyFestival
	}
	for _, memberID := range festival.MemberIDs {
		p := f.performances[memberID]
		if target == "published" && p.Status == "archived" {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "archived member cannot be published", Cause: store.ErrIllegalTransition}
		}
		if target == "published" && p.Status == "draft" && !f.hasTicketType(p.ID) {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "member has no ticket type", Cause: store.ErrNotSellable}
		}
		if target == "archived" && p.Status == "draft" {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "draft member cannot be archived", Cause: store.ErrIllegalTransition}
		}
		if target == "archived" && p.Status == "published" && f.closureEmitted[p.ID] < p.Closure.Version {
			return nil, &store.GroupTransitionConflict{PerformanceID: p.ID, Reason: "member has an owed closure event", Cause: store.ErrClosurePending}
		}
	}
	out := make([]store.OwedPerformance, 0, len(festival.MemberIDs))
	for _, memberID := range festival.MemberIDs {
		p := f.performances[memberID]
		if target == "published" && p.Status == "draft" {
			now := time.Now().UTC()
			p.Status, p.PublishedAt = "published", &now
		}
		if target == "archived" && p.Status == "published" {
			now := time.Now().UTC()
			p.Status, p.ArchivedAt = "archived", &now
		}
		capacity := festival.SharedCapacity
		p.SharedCapacity = &capacity
		f.performances[p.ID] = p
		out = append(out, store.OwedPerformance{
			Performance: p, Owed: store.OwedEvents{Publication: !f.emitted[p.ID],
				Archive: target == "archived" && !f.archiveEmitted[p.ID]},
		})
	}
	festival.Status = target
	f.festivals[id] = festival
	return out, nil
}

func (f *fakeStore) aggregates() []store.EventAggregate {
	var aggs []store.EventAggregate
	for _, ev := range f.events {
		agg := store.EventAggregate{Event: ev}
		for _, p := range f.performances {
			if p.EventID != ev.ID || p.Status != "published" {
				continue
			}
			pa := store.PerformanceAggregate{Performance: p, Venue: f.venues[p.VenueID]}
			for _, tt := range f.ticketTypes {
				if tt.PerformanceID == p.ID {
					pa.TicketTypes = append(pa.TicketTypes, tt)
				}
			}
			if len(pa.TicketTypes) > 0 { // no sellable offer, no listing
				agg.Performances = append(agg.Performances, pa)
			}
		}
		if len(agg.Performances) > 0 {
			for _, s := range f.series {
				if s.EventID != ev.ID {
					continue
				}
				sa := store.SeriesAggregate{Series: s}
				for _, m := range s.Members {
					if p := f.performances[m.PerformanceID]; p.Status == "published" {
						sa.PerformanceIDs = append(sa.PerformanceIDs, m.PerformanceID)
					}
				}
				if len(sa.PerformanceIDs) > 0 {
					agg.Series = append(agg.Series, sa)
				}
			}
			aggs = append(aggs, agg)
		}
	}
	return aggs
}

func (f *fakeStore) ListPublishedEvents(_ context.Context) ([]store.EventAggregate, error) {
	return f.aggregates(), nil
}

func (f *fakeStore) GetPublishedEvent(_ context.Context, id uuid.UUID) (store.EventAggregate, error) {
	for _, agg := range f.aggregates() {
		if agg.Event.ID == id {
			return agg, nil
		}
	}
	return store.EventAggregate{}, store.ErrNotFound
}

func (f *fakeStore) GetPublishedSeason(_ context.Context, id uuid.UUID) (store.SeasonAggregate, error) {
	season, ok := f.seasons[id]
	if !ok {
		return store.SeasonAggregate{}, store.ErrNotFound
	}
	ids := map[uuid.UUID]bool{}
	for _, eventID := range season.EventIDs {
		ids[eventID] = true
	}
	for _, seriesID := range season.SeriesIDs {
		ids[f.series[seriesID].EventID] = true
	}
	out := store.SeasonAggregate{Season: season, Events: []store.EventAggregate{}}
	for _, agg := range f.aggregates() {
		if ids[agg.Event.ID] {
			out.Events = append(out.Events, agg)
		}
	}
	if len(out.Events) == 0 {
		return store.SeasonAggregate{}, store.ErrNotFound
	}
	return out, nil
}

func (f *fakeStore) GetPublishedFestival(_ context.Context, id uuid.UUID) (store.FestivalAggregate, error) {
	festival, ok := f.festivals[id]
	if !ok || festival.Status != "published" {
		return store.FestivalAggregate{}, store.ErrNotFound
	}
	out := store.FestivalAggregate{Festival: festival, Performances: []store.PerformanceAggregate{}}
	for _, memberID := range festival.MemberIDs {
		p := f.performances[memberID]
		if p.Status != "published" || p.Kind != store.KindFestivalDay {
			continue
		}
		pa := store.PerformanceAggregate{Performance: p, Venue: f.venues[p.VenueID]}
		for _, tt := range f.ticketTypes {
			if tt.PerformanceID == p.ID {
				pa.TicketTypes = append(pa.TicketTypes, tt)
			}
		}
		if len(pa.TicketTypes) > 0 {
			out.Performances = append(out.Performances, pa)
		}
	}
	if len(out.Performances) == 0 {
		return store.FestivalAggregate{}, store.ErrNotFound
	}
	return out, nil
}

type fakePublisher struct {
	published        []store.Performance
	archived         []store.Performance
	closed           []store.Performance
	reopened         []store.Performance
	seatMapsPub      []store.SeatMap
	calls            []string // ordered emission log: "published"|"archived"|"closed"|"reopened"|"seat_map_published"
	failNext         bool
	failArchiveNext  bool
	failClosureNext  bool
	failSeatMapNext  bool
}

func (f *fakePublisher) SeatMapPublished(_ context.Context, m store.SeatMap) error {
	if f.failSeatMapNext {
		f.failSeatMapNext = false
		return errors.New("nats down")
	}
	f.seatMapsPub = append(f.seatMapsPub, m)
	f.calls = append(f.calls, "seat_map_published")
	return nil
}

func (f *fakePublisher) SlotClosed(_ context.Context, p store.Performance) error {
	if f.failClosureNext {
		f.failClosureNext = false
		return errors.New("nats down")
	}
	f.closed = append(f.closed, p)
	f.calls = append(f.calls, "closed")
	return nil
}

func (f *fakePublisher) SlotReopened(_ context.Context, p store.Performance) error {
	if f.failClosureNext {
		f.failClosureNext = false
		return errors.New("nats down")
	}
	f.reopened = append(f.reopened, p)
	f.calls = append(f.calls, "reopened")
	return nil
}

func (f *fakePublisher) PerformanceArchived(_ context.Context, p store.Performance) error {
	if f.failArchiveNext {
		f.failArchiveNext = false
		return errors.New("nats down")
	}
	f.archived = append(f.archived, p)
	f.calls = append(f.calls, "archived")
	return nil
}

func (f *fakePublisher) PerformancePublished(_ context.Context, p store.Performance) error {
	if f.failNext {
		f.failNext = false
		return errors.New("nats down")
	}
	f.published = append(f.published, p)
	f.calls = append(f.calls, "published")
	return nil
}

type env struct {
	store   *fakeStore
	pub     *fakePublisher
	handler http.Handler
	router  routers.Router // spec router for response validation
	t       *testing.T
	// organizer is the tenant every write through e.do() acts for (TKT-245). It
	// used to be a value each fixture put in the request body; now it is the one
	// the assertion names, because that is the only place a handler can read it.
	organizer uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	// Keyed, so the whole env can exercise the organizer assertion (TKT-245): an
	// unkeyed server verifies nothing, which would make every assertion test in
	// this package pass for the wrong reason.
	return newEnvWithAssertionSigner(t, testOrganizerAssertionSigner(t))
}

// Only the independent response checker shares this read-only spec router.
// Every test still builds its own production handler, validators and store.
var responseSpecRouter = sync.OnceValues(func() (routers.Router, error) {
	doc, err := openapi3.NewLoader().LoadFromData(apispec.Spec)
	if err != nil {
		return nil, err
	}
	return gorillamux.NewRouter(doc)
})

// newEnvWithAssertionSigner builds the same env with a chosen assertion signer.
// Pass nil for the unkeyed server -- the construction path that forgets, which
// must mint and verify nothing rather than minting something unverifiable.
func newEnvWithAssertionSigner(t *testing.T, signer *OrganizerAssertionSigner) *env {
	t.Helper()
	st := newFakeStore()
	pub := &fakePublisher{}
	srv := NewServer(st, pub, slog.New(slog.NewTextHandler(io.Discard, nil)), "test-internal-token", testStaffWriteToken).
		WithOrganizerAssertionSigner(signer)
	h, err := NewRouter(srv, true)
	if err != nil {
		t.Fatalf("NewRouter: %v", err)
	}
	router, err := responseSpecRouter()
	if err != nil {
		t.Fatalf("spec router: %v", err)
	}
	// The env acts for the same organizer the fixtures have always used, so
	// assertions that compare a stored row against orgID keep meaning what they
	// meant (TKT-245). What changed is HOW the value reaches the handler: it used
	// to be in every request body, and is now signed into the assertion header.
	return &env{store: st, pub: pub, handler: h, router: router, t: t, organizer: orgID}
}

func TestInternalTicketTypeRequiresCredential(t *testing.T) {
	st := newFakeStore()
	pub := &fakePublisher{}
	h, err := NewRouter(NewServer(st, pub, slog.New(slog.NewTextHandler(io.Discard, nil)), "secret", testStaffWriteToken), true)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	for _, tt := range []struct {
		name, token string
		want        int
	}{
		{name: "missing", want: http.StatusUnauthorized},
		{name: "wrong", token: "wrong", want: http.StatusUnauthorized},
		{name: "valid", token: "secret", want: http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/internal/ticket-types/"+id.String(), nil)
			req.Header.Set("X-Internal-Token", tt.token)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != tt.want {
				t.Fatalf("status=%d want=%d", res.Code, tt.want)
			}
		})
	}
}

func TestInternalPublishedPerformanceLookup(t *testing.T) {
	e := newEnv(t)
	_, performanceID := e.createFixture(true)
	for _, tt := range []struct {
		name, token string
		want        int
	}{
		{name: "missing credential", want: http.StatusUnauthorized},
		{name: "valid credential", token: "test-internal-token", want: http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/internal/performances/"+performanceID.String(), nil)
			req.Header.Set("X-Internal-Token", tt.token)
			res := httptest.NewRecorder()
			e.handler.ServeHTTP(res, req)
			if res.Code != tt.want {
				t.Fatalf("status=%d want=%d", res.Code, tt.want)
			}
			if tt.want == http.StatusOK && !bytes.Contains(res.Body.Bytes(), []byte(`"capacity":500`)) {
				t.Fatalf("lookup response %s", res.Body.String())
			}
		})
	}
}

// TestInternalPoolOfferState covers the reconciliation read (TKT-90): a per-id
// answer for whatever the pool id is — a performance in ANY lifecycle (archived
// must be 200, not 404 — reconciliation acts only on positive assertions), a
// festival capacity group, or unknown.
func TestInternalPoolOfferState(t *testing.T) {
	e := newEnv(t)
	_, performanceID := e.createFixture(true)
	closed := e.store.performances[performanceID]
	closed.Closure = store.Closure{Status: "closed", Version: 2}
	e.store.performances[performanceID] = closed

	archivedID := uuid.New()
	e.store.performances[archivedID] = store.Performance{ID: archivedID, OrganizerID: orgID, Status: "archived"}

	festivalID := uuid.New()
	e.store.festivals[festivalID] = store.Festival{ID: festivalID, OrganizerID: orgID}

	for _, tt := range []struct {
		name, id, token string
		want            int
		wantBody        []string
	}{
		{name: "missing credential", id: performanceID.String(), want: http.StatusUnauthorized},
		{name: "closed performance", id: performanceID.String(), token: "test-internal-token", want: http.StatusOK,
			wantBody: []string{`"kind":"performance"`, `"lifecycle":"published"`, `"closure_status":"closed"`, `"closure_version":2`}},
		{name: "archived performance is a positive answer", id: archivedID.String(), token: "test-internal-token", want: http.StatusOK,
			wantBody: []string{`"kind":"performance"`, `"lifecycle":"archived"`}},
		{name: "festival capacity group", id: festivalID.String(), token: "test-internal-token", want: http.StatusOK,
			wantBody: []string{`"kind":"festival"`}},
		{name: "unknown id", id: uuid.New().String(), token: "test-internal-token", want: http.StatusNotFound},
		{name: "invalid id", id: "not-a-uuid", token: "test-internal-token", want: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/internal/pools/"+tt.id+"/offer-state", nil)
			req.Header.Set("X-Internal-Token", tt.token)
			res := httptest.NewRecorder()
			e.handler.ServeHTTP(res, req)
			if res.Code != tt.want {
				t.Fatalf("status=%d want=%d body=%s", res.Code, tt.want, res.Body.String())
			}
			for _, frag := range tt.wantBody {
				if !bytes.Contains(res.Body.Bytes(), []byte(frag)) {
					t.Fatalf("body %s missing %s", res.Body.String(), frag)
				}
			}
		})
	}
}

// do performs a request and validates the response against the spec
// (ADR-009 §3: conformance is tested in both directions).
// doWithHeaders is do() with explicit headers and NO automatic staff-write
// credential — the seam TKT-191's guard tests drive, since their whole subject
// is what happens when the credential is absent or wrong.
func (e *env) doWithHeaders(method, path string, body any, hdr map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	var buf io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			buf = bytes.NewReader(v)
		case string:
			buf = strings.NewReader(v)
		case io.Reader:
			buf = v
		default:
			b, err := json.Marshal(body)
			if err != nil {
				e.t.Fatalf("marshal body: %v", err)
			}
			buf = bytes.NewReader(b)
		}
	}
	req := httptest.NewRequest(method, "http://catalog.local"+path, buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	e.validateResponse(req, rec)
	return rec
}

// validEventCreate is a body that passes schema validation, so a test asserting
// on the guard is never accidentally satisfied by a 400 from the validator.
func validEventCreate() EventCreate {
	return EventCreate{
		Name: LocalizedString{"fr": "Nuit Électrique", "en": "Electric Night"},
	}
}

func (e *env) do(method, path string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	var buf io.Reader
	if body != nil {
		switch v := body.(type) {
		case []byte:
			buf = bytes.NewReader(v)
		case string:
			buf = strings.NewReader(v)
		case io.Reader:
			buf = v
		default:
			b, err := json.Marshal(body)
			if err != nil {
				e.t.Fatalf("marshal body: %v", err)
			}
			buf = bytes.NewReader(b)
		}
	}
	req := httptest.NewRequest(method, "http://catalog.local"+path, buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// TKT-191: unsafe operations require the staff-write credential. Supplied
	// here so every existing happy path (and the 2xx coverage gate) keeps
	// reaching its handler, and deliberately NOT on reads — a read that only
	// passes because a credential was attached would hide a public surface
	// silently acquiring a guard.
	if !isSafeMethod(method) {
		req.Header.Set(staffWriteHeader, testStaffWriteToken)
		// TKT-245: and the organizer assertion, which is where the organizer now
		// comes from. Attached for the same reason as the credential above — so
		// existing happy paths keep reaching their handlers — and it names
		// e.organizer, which is what fixtures must use when they need to know
		// which tenant a write landed in.
		req.Header.Set(organizerAssertionHeader, e.assertionFor(e.organizer))
		// TKT-200: the three create operations declare a required
		// Idempotency-Key, and the generated wrapper refuses a request without
		// one before the handler runs. A FRESH key per call, so a fixture that
		// creates two resources still creates two — a shared constant here would
		// silently turn every second create in a test into a replay of the first,
		// which is the opposite of what these fixtures mean.
		//
		// Set on every unsafe request, not just the three: harmless where the
		// operation does not declare it, and it means a newly declared key does
		// not break this helper again.
		req.Header.Set("Idempotency-Key", "test-"+uuid.NewString())
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	e.validateResponse(req, rec)
	return rec
}

// assertionFor mints a valid assertion naming an organizer, for tests that need
// to act as a DIFFERENT tenant than the env's default -- the cross-tenant cases.
func (e *env) assertionFor(organizerID uuid.UUID) string {
	e.t.Helper()
	return mintOrganizerAssertion(testOrganizerAssertionSigner(e.t), uuid.New(), organizerID, time.Now().Add(time.Hour))
}

// testStaffWriteToken is the credential newEnv configures; do() presents it on
// unsafe requests. Guard tests use doWithHeaders to present something else.
const testStaffWriteToken = "test-staff-write-token"

// testOrganizerAssertionSeed is a fixed Ed25519 seed (32 bytes of 0x07,
// raw-standard base64). Distinct from testStaffWriteToken on purpose (TKT-245):
// the two answer different questions, and a test suite that used one value for
// both could not tell "the credential was accepted" from "the assertion verified".
const testOrganizerAssertionSeed = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc"

const testOrganizerAssertionKID = "catalog-org/test"

// testOrganizerAssertionSigner is the signer newEnv configures.
func testOrganizerAssertionSigner(t testing.TB) *OrganizerAssertionSigner {
	t.Helper()
	signer, err := NewOrganizerAssertionSigner(testOrganizerAssertionSeed, testOrganizerAssertionKID)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func (e *env) validateResponse(req *http.Request, rec *httptest.ResponseRecorder) {
	e.t.Helper()
	if req.URL.Path == "/openapi.yaml" {
		recordCoverage("getOpenAPISpec", rec.Code)
		return // the YAML document is asserted byte-identical, not schema-validated
	}
	route, pathParams, err := e.router.FindRoute(req)
	if err != nil {
		return // route not in spec (spec middleware already rejected it)
	}
	recordCoverage(route.Operation.OperationID, rec.Code)
	// The production ResponseValidator wraps every routed handler (NewRouter),
	// so an undocumented status is laundered into a documented generic 500
	// before this helper ever sees it. Detect the mask itself: a handler
	// response rewritten by ADR-028 fail-closed is always a test failure here.
	if strings.Contains(rec.Body.String(), "response violates OpenAPI contract") {
		e.t.Fatalf("production validator masked the response for %s %s (status %d) — handler drifted from the spec", req.Method, req.URL.Path, rec.Code)
	}
	input := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{
			Request: req, PathParams: pathParams, Route: route,
		},
		Status: rec.Code,
		Header: rec.Header(),
		Body:   io.NopCloser(bytes.NewReader(rec.Body.Bytes())),
		// Mirror production (shared/contract): an undocumented status is
		// drift too — without this, tests pass on statuses production rejects.
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}
	if err := openapi3filter.ValidateResponse(context.Background(), input); err != nil {
		e.t.Fatalf("response for %s %s violates the contract: %v", req.Method, req.URL.Path, err)
	}
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %T: %v (body: %s)", out, err, rec.Body.String())
	}
	return out
}

var orgID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

func (e *env) createFixture(publish bool) (eventID, performanceID uuid.UUID) {
	e.t.Helper()
	venue := decode[Venue](e.t, e.do("POST", "/venues",
		VenueCreate{Name: "Le Zénith", GaCapacity: 500}))
	desc := LocalizedString{"fr": "Une soirée électro.", "en": "An electro night."}
	event := decode[Event](e.t, e.do("POST", "/events", EventCreate{
		Name:        LocalizedString{"fr": "Nuit Électrique", "en": "Electric Night"},
		Description: &desc,
	}))
	startsAt := time.Date(2026, 9, 18, 19, 30, 0, 0, time.UTC)
	perf := decode[Performance](e.t, e.do("POST", "/performances", PerformanceCreate{
		EventId: event.Id, VenueId: venue.Id,
		StartsAt: &startsAt, Timezone: "Europe/Paris",
	}))
	e.do("POST", "/ticket-types", TicketTypeCreate{
		PerformanceId: perf.Id,
		Name:          LocalizedString{"fr": "Admission générale", "en": "General admission"},
		Price:         Money{Amount: 4550, Currency: "EUR"},
	})
	if publish {
		rec := e.do("POST", "/performances/"+perf.Id.String()+"/publish", nil)
		if rec.Code != http.StatusOK {
			e.t.Fatalf("publish: %d %s", rec.Code, rec.Body.String())
		}
	}
	return event.Id, perf.Id
}

func TestCreateVenue(t *testing.T) {
	e := newEnv(t)
	rec := e.do("POST", "/venues", VenueCreate{Name: "Halle A", GaCapacity: 1200})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("write endpoints must be no-store, got %q", cc)
	}
}

func TestCreateVenueRejectsInvalidBody(t *testing.T) {
	e := newEnv(t)
	// ga_capacity below minimum: rejected by the spec middleware, not handler code.
	rec := e.do("POST", "/venues", VenueCreate{Name: "Halle A", GaCapacity: 0})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateEventRequiresAllSupportedLocales(t *testing.T) {
	e := newEnv(t)
	rec := e.do("POST", "/events", EventCreate{
		Name: LocalizedString{"fr": "Sans anglais"},
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if msg := decode[Error](t, rec).Error; !strings.Contains(msg, `"en"`) {
		t.Fatalf("error should name the missing locale: %q", msg)
	}
}

func TestCreatePerformanceValidations(t *testing.T) {
	e := newEnv(t)
	venue := decode[Venue](e.t, e.do("POST", "/venues",
		VenueCreate{Name: "Halle A", GaCapacity: 100}))
	event := decode[Event](e.t, e.do("POST", "/events", EventCreate{
		Name: LocalizedString{"fr": "F", "en": "E"},
	}))

	startsAt := time.Now().UTC()
	base := PerformanceCreate{EventId: event.Id, VenueId: venue.Id,
		StartsAt: &startsAt, Timezone: "Europe/Paris"}

	unknownEvent := base
	unknownEvent.EventId = uuid.New()
	if rec := e.do("POST", "/performances", unknownEvent); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown event: status %d", rec.Code)
	}

	badTZ := base
	badTZ.Timezone = "Mars/Olympus"
	if rec := e.do("POST", "/performances", badTZ); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad timezone: status %d", rec.Code)
	}

	// Cross-organizer, now expressed the only way it still can be (TKT-245): the
	// body cannot name an organizer at all, so the attempt is a caller ACTING for
	// another tenant -- a valid assertion for a different organizer -- reaching for
	// this tenant's event. Before, this test set a field; that it can no longer be
	// written that way is the ticket's whole point.
	crossOrgAssertion := e.assertionFor(uuid.New())
	if rec := e.doWithHeaders("POST", "/performances", base, map[string]string{
		staffWriteHeader:         testStaffWriteToken,
		organizerAssertionHeader: crossOrgAssertion,
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-organizer: status %d", rec.Code)
	}

	if rec := e.do("POST", "/performances", base); rec.Code != http.StatusCreated {
		t.Fatalf("valid: status %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublishEmitsExactlyOnceOnTransition(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true)
	if len(e.pub.published) != 1 {
		t.Fatalf("expected 1 emission, got %d", len(e.pub.published))
	}
	// Idempotent re-publish: 200, no second emission.
	rec := e.do("POST", "/performances/"+perfID.String()+"/publish", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-publish: %d", rec.Code)
	}
	if len(e.pub.published) != 1 {
		t.Fatalf("re-publish must not re-emit, got %d emissions", len(e.pub.published))
	}
	if got := e.pub.published[0].ID; got != perfID {
		t.Fatalf("emitted performance %s, want %s", got, perfID)
	}
}

func TestPublishRetriesEmissionAfterFailure(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(false)
	e.pub.failNext = true
	rec := e.do("POST", "/performances/"+perfID.String()+"/publish", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed emission should 500, got %d", rec.Code)
	}
	// The recovery hint must survive the production ResponseValidator (TKT-108).
	if !strings.Contains(rec.Body.String(), "performance is published but the domain event was not emitted; retry publish") {
		t.Fatalf("recovery body lost, got: %s", rec.Body.String())
	}
	// The performance is published but the event is still owed: retry emits.
	rec = e.do("POST", "/performances/"+perfID.String()+"/publish", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry: %d", rec.Code)
	}
	if len(e.pub.published) != 1 {
		t.Fatalf("retry should emit exactly once, got %d", len(e.pub.published))
	}
}

// Each transition that could not send an event answers 500 with one body, which says what to retry. A handler that went
// on after that answer would add the slot to the body.
func TestATransitionWithAnUnsentEventAnswersOnlyWhatToRetry(t *testing.T) {
	slot := func(publish bool) func(*env) (string, uuid.UUID) {
		return func(e *env) (string, uuid.UUID) {
			_, id := e.createFixture(publish)
			return "/performances/" + id.String(), id
		}
	}
	closed := func(e *env) (string, uuid.UUID) {
		path, id := slot(true)(e)
		if rec := e.do("POST", path+"/close", nil); rec.Code != http.StatusOK {
			t.Fatalf("close: %d %s", rec.Code, rec.Body)
		}
		return path, id
	}
	group := func(kind string, publish bool) func(*env) (string, uuid.UUID) {
		return func(e *env) (string, uuid.UUID) {
			var path string
			var id uuid.UUID
			if kind == "series" {
				var eventID uuid.UUID
				eventID, id = e.createFixture(false)
				series := decode[Series](t, e.do("POST", "/series", SeriesCreate{EventId: eventID, Name: LocalizedString{"en": "Run", "fr": "Série"}}))
				path = "/series/" + series.Id.String()
				e.do("POST", path+"/performances", SeriesPerformanceAttach{PerformanceId: id, Position: 1})
			} else {
				venueID, eventID := e.dayEnv()
				id = e.createFestivalDay(venueID, eventID, 1).Id
				festival := decode[Festival](t, e.do("POST", "/festivals", FestivalCreate{Name: LocalizedString{"en": "Fest", "fr": "Fest"}, SharedCapacity: 1000}))
				path = "/festivals/" + festival.Id.String()
				e.do("POST", path+"/days", FestivalDayAttach{PerformanceId: id})
			}
			if publish {
				if rec := e.do("POST", path+"/publish", nil); rec.Code != http.StatusOK {
					t.Fatalf("publish %s: %d %s", kind, rec.Code, rec.Body)
				}
			}
			return path, id
		}
	}
	owePublication := func(e *env, id uuid.UUID) { e.store.emitted[id] = false; e.pub.failNext = true }
	refuseArchive := func(e *env, _ uuid.UUID) { e.pub.failArchiveNext = true }
	refuseClosure := func(e *env, _ uuid.UUID) { e.pub.failClosureNext = true }
	for _, tc := range []struct {
		name   string
		setUp  func(*env) (path string, id uuid.UUID)
		refuse func(*env, uuid.UUID)
		verb   string
		want   string
	}{
		{"publish", slot(false), owePublication, "publish", "performance is published but the domain event was not emitted; retry publish"},
		{"archive, publication", slot(true), owePublication, "archive", "performance is archived but its publication event was not emitted; retry archive"},
		{"archive", slot(true), refuseArchive, "archive", "performance is archived but the archive event was not emitted; retry archive"},
		{"close, publication", slot(true), owePublication, "close", "slot state changed but its publication event was not emitted; retry close"},
		{"close", slot(true), refuseClosure, "close", "slot state changed but the closure event was not emitted; retry close"},
		{"reopen, publication", closed, owePublication, "reopen", "slot state changed but its publication event was not emitted; retry reopen"},
		{"reopen", closed, refuseClosure, "reopen", "slot state changed but the closure event was not emitted; retry reopen"},
		{"publish series", group("series", false), owePublication, "publish", "series is published but a member event is still owed; retry publish"},
		{"archive series, publication", group("series", true), owePublication, "archive", "series is archived but a member publication event is still owed; retry archive"},
		{"archive series", group("series", true), refuseArchive, "archive", "series is archived but a member archive event is still owed; retry archive"},
		{"publish festival", group("festival", false), owePublication, "publish", "festival is published but a member event is still owed; retry publish"},
		{"archive festival, publication", group("festival", true), owePublication, "archive", "festival is archived but a member publication event is still owed; retry archive"},
		{"archive festival", group("festival", true), refuseArchive, "archive", "festival is archived but a member archive event is still owed; retry archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			path, id := tc.setUp(e)
			tc.refuse(e, id)
			rec := e.do("POST", path+"/"+tc.verb, nil)
			if want := `{"error":"` + tc.want + `"}`; rec.Code != http.StatusInternalServerError || strings.TrimSpace(rec.Body.String()) != want {
				t.Errorf("answer = %d %s\nwant 500 %s", rec.Code, rec.Body, want)
			}
			if rec = e.do("POST", path+"/"+tc.verb, nil); rec.Code != http.StatusOK {
				t.Errorf("retry = %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestPublishUnknownPerformance(t *testing.T) {
	e := newEnv(t)
	rec := e.do("POST", "/performances/"+uuid.NewString()+"/publish", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestArchiveEmitsOnceAndIsIdempotent(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true)
	rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive: %d %s", rec.Code, rec.Body.String())
	}
	p := decode[Performance](t, rec)
	if p.Status != PerformanceStatusArchived || p.ArchivedAt == nil {
		t.Fatalf("archived response = %+v", p)
	}
	if len(e.pub.archived) != 1 {
		t.Fatalf("expected 1 archive emission, got %d", len(e.pub.archived))
	}
	if rec = e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("re-archive: %d", rec.Code)
	}
	if len(e.pub.archived) != 1 {
		t.Fatalf("re-archive must not re-emit, got %d", len(e.pub.archived))
	}
}

func TestArchiveRejectsDraftUnknownAndRepublish(t *testing.T) {
	e := newEnv(t)
	_, draftID := e.createFixture(false)
	if rec := e.do("POST", "/performances/"+draftID.String()+"/archive", nil); rec.Code != http.StatusConflict {
		t.Fatalf("archive draft: want 409, got %d", rec.Code)
	}
	if rec := e.do("POST", "/performances/"+uuid.NewString()+"/archive", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("archive unknown: want 404, got %d", rec.Code)
	}
	_, publishedID := e.createFixture(true)
	if rec := e.do("POST", "/performances/"+publishedID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("archive published: %d", rec.Code)
	}
	if rec := e.do("POST", "/performances/"+publishedID.String()+"/publish", nil); rec.Code != http.StatusConflict {
		t.Fatalf("republish archived: want 409, got %d", rec.Code)
	}
}

func TestArchiveRetriesEmissionAfterFailure(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true)
	e.pub.failArchiveNext = true
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed archive emission: want 500, got %d", rec.Code)
	} else if !strings.Contains(rec.Body.String(), "performance is archived but the archive event was not emitted; retry archive") {
		t.Fatalf("recovery body lost, got: %s", rec.Body.String())
	}
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("archive retry: %d", rec.Code)
	}
	if len(e.pub.archived) != 1 {
		t.Fatalf("retry should emit archive once, got %d", len(e.pub.archived))
	}
}

func TestArchiveEmitsOwedPublishBeforeArchive(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(false)
	e.pub.failNext = true
	if rec := e.do("POST", "/performances/"+perfID.String()+"/publish", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed publish emission: want 500, got %d", rec.Code)
	}
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("archive: %d %s", rec.Code, rec.Body.String())
	}
	if len(e.pub.published) != 1 || len(e.pub.archived) != 1 {
		t.Fatalf("owed events: published=%d archived=%d", len(e.pub.published), len(e.pub.archived))
	}
	// The owed publication must be emitted BEFORE the archive event — asserting
	// on the ordered call log, not just slice lengths, so a reversal is caught.
	if want := []string{"published", "archived"}; !slices.Equal(e.pub.calls, want) {
		t.Fatalf("emission order = %v, want %v", e.pub.calls, want)
	}
}

// TestArchiveRetryReplaysOwedPublishBeforeArchive covers the interleaving where
// the owed publication emits but the archive emission then fails: the retry
// must replay the still-owed publication (same deterministic id) again before
// the archive, never emitting the archive first.
func TestArchiveRetryReplaysOwedPublishBeforeArchive(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(false)
	// Publish with a failed emission so the publication stays owed.
	e.pub.failNext = true
	if rec := e.do("POST", "/performances/"+perfID.String()+"/publish", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed publish emission: want 500, got %d", rec.Code)
	}
	// First archive: the owed publication emits, then the archive emission fails.
	e.pub.failArchiveNext = true
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("failed archive emission: want 500, got %d", rec.Code)
	}
	// Retry archive: the archive emission failed before the publish marker was
	// written, so the still-owed publication is replayed (safe: its deterministic
	// id de-duplicates at the stream) and only then is the archive emitted. The
	// contract is at-least-once emission, NOT invocation-exactly-once — so the
	// invariant is ordering, not call count: no archive event is ever emitted
	// before its owed publication.
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("archive retry: %d %s", rec.Code, rec.Body.String())
	}
	if len(e.pub.archived) < 1 {
		t.Fatalf("archive event never emitted: calls=%v", e.pub.calls)
	}
	// The final emission is the archive; every archive in the log is preceded by
	// at least one publication (publication is always emitted first).
	if got := e.pub.calls[len(e.pub.calls)-1]; got != "archived" {
		t.Fatalf("last emission = %q, want archived; calls=%v", got, e.pub.calls)
	}
	seenPublished := false
	for _, c := range e.pub.calls {
		switch c {
		case "published":
			seenPublished = true
		case "archived":
			if !seenPublished {
				t.Fatalf("archive emitted before any publication: calls=%v", e.pub.calls)
			}
		}
	}
}

func TestArchivedPerformanceExcludedFromPublicReads(t *testing.T) {
	e := newEnv(t)
	eventID, perfID := e.createFixture(true)
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("archive: %d", rec.Code)
	}
	list := decode[PublicEventList](t, e.do("GET", "/public/events?locale=en", nil))
	if len(list.Events) != 0 {
		t.Fatalf("archived performance remains listed: %+v", list.Events)
	}
	if rec := e.do("GET", "/public/events/"+eventID.String()+"?locale=en", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("all-archived detail: want 404, got %d", rec.Code)
	}
}

func TestPublicListIsLocalizedAndCacheTiered(t *testing.T) {
	e := newEnv(t)
	e.createFixture(true)

	for locale, wantName := range map[string]string{"fr": "Nuit Électrique", "en": "Electric Night"} {
		rec := e.do("GET", "/public/events?locale="+locale, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("[%s] status %d: %s", locale, rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != CacheControlPublicReads {
			t.Fatalf("[%s] public reads carry the minutes tier, got %q", locale, cc)
		}
		list := decode[PublicEventList](t, rec)
		if len(list.Events) != 1 {
			t.Fatalf("[%s] want 1 event, got %d", locale, len(list.Events))
		}
		ev := list.Events[0]
		if ev.Name != wantName {
			t.Fatalf("[%s] name %q, want %q", locale, ev.Name, wantName)
		}
		if len(ev.Performances) != 1 {
			t.Fatalf("[%s] want 1 performance, got %d", locale, len(ev.Performances))
		}
		p := ev.Performances[0]
		if p.FromPrice.Amount != 4550 || p.FromPrice.Currency != "EUR" {
			t.Fatalf("[%s] from_price %+v", locale, p.FromPrice)
		}
		if p.VenueName != "Le Zénith" {
			t.Fatalf("[%s] venue %q", locale, p.VenueName)
		}
	}
}

func TestPublicListExcludesDraftsAndPublishRequiresPrice(t *testing.T) {
	e := newEnv(t)
	e.createFixture(false) // draft: not listed

	// Publishing without a ticket type is refused (409): the publication
	// event and public visibility must never disagree.
	venue := decode[Venue](e.t, e.do("POST", "/venues",
		VenueCreate{Name: "Halle B", GaCapacity: 50}))
	event := decode[Event](e.t, e.do("POST", "/events", EventCreate{
		Name: LocalizedString{"fr": "Brouillon", "en": "Draft"},
	}))
	startsAt := time.Now().UTC()
	perf := decode[Performance](e.t, e.do("POST", "/performances", PerformanceCreate{
		EventId: event.Id, VenueId: venue.Id,
		StartsAt: &startsAt, Timezone: "Europe/Paris",
	}))
	if rec := e.do("POST", "/performances/"+perf.Id.String()+"/publish", nil); rec.Code != http.StatusConflict {
		t.Fatalf("unpriced publish: want 409, got %d", rec.Code)
	}
	if len(e.pub.published) != 0 {
		t.Fatalf("refused publish must not emit, got %d emissions", len(e.pub.published))
	}

	list := decode[PublicEventList](t, e.do("GET", "/public/events?locale=en", nil))
	if len(list.Events) != 0 {
		t.Fatalf("draft performances must not be listed, got %d events", len(list.Events))
	}
}

func TestPublicListRejectsUnsupportedLocale(t *testing.T) {
	e := newEnv(t)
	if rec := e.do("GET", "/public/events?locale=xx", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
	// Missing locale: rejected by the spec middleware (required param).
	if rec := e.do("GET", "/public/events", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing locale: status %d", rec.Code)
	}
}

func TestPublicDetail(t *testing.T) {
	e := newEnv(t)
	eventID, _ := e.createFixture(true)

	rec := e.do("GET", "/public/events/"+eventID.String()+"?locale=fr", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != CacheControlPublicReads {
		t.Fatalf("Cache-Control %q", cc)
	}
	detail := decode[PublicEventDetail](t, rec)
	if detail.Name != "Nuit Électrique" {
		t.Fatalf("name %q", detail.Name)
	}
	tts := detail.Performances[0].TicketTypes
	if len(tts) != 1 || tts[0].Name != "Admission générale" || tts[0].Price.Amount != 4550 {
		t.Fatalf("ticket types %+v", tts)
	}

	if rec := e.do("GET", "/public/events/"+uuid.NewString()+"?locale=fr", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown event: status %d", rec.Code)
	}
}

func TestOpenAPISpecServedVerbatim(t *testing.T) {
	e := newEnv(t)
	rec := e.do("GET", "/openapi.yaml", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if !bytes.Equal(rec.Body.Bytes(), apispec.Spec) {
		t.Fatal("served spec must be byte-identical to the committed contract (ADR-009)")
	}
}

func TestSeriesSeasonLifecycleAndPublicGrouping(t *testing.T) {
	e := newEnv(t)
	eventID, firstID := e.createFixture(false)
	first := e.store.performances[firstID]
	startsAt := first.StartsAt.Add(24 * time.Hour)
	second := decode[Performance](t, e.do("POST", "/performances", PerformanceCreate{EventId: eventID, VenueId: first.VenueID, StartsAt: &startsAt, Timezone: first.Timezone}))
	e.do("POST", "/ticket-types", TicketTypeCreate{PerformanceId: second.Id, Name: LocalizedString{"en": "Second", "fr": "Deuxième"}, Price: Money{Amount: 5000, Currency: "EUR"}})

	series := decode[Series](t, e.do("POST", "/series", SeriesCreate{EventId: eventID, Name: LocalizedString{"en": "Autumn run", "fr": "Série automne"}}))
	series = decode[Series](t, e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: second.Id, Position: 2}))
	series = decode[Series](t, e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: firstID, Position: 1}))
	if len(series.Members) != 2 || series.Members[0].PerformanceId != firstID {
		t.Fatalf("series members = %+v", series.Members)
	}
	season := decode[Season](t, e.do("POST", "/seasons", SeasonCreate{Name: LocalizedString{"en": "2026 season", "fr": "Saison 2026"}}))
	e.do("POST", "/seasons/"+season.Id.String()+"/series", SeasonSeriesAttach{SeriesId: series.Id})
	e.do("POST", "/seasons/"+season.Id.String()+"/events", SeasonEventAttach{EventId: eventID})

	result := decode[SeriesLifecycleResult](t, e.do("POST", "/series/"+series.Id.String()+"/publish", nil))
	if len(result.Performances) != 2 || len(e.pub.published) != 2 {
		t.Fatalf("publish result=%d events=%d", len(result.Performances), len(e.pub.published))
	}
	e.do("POST", "/series/"+series.Id.String()+"/publish", nil)
	if len(e.pub.published) != 2 {
		t.Fatal("idempotent series publish re-emitted")
	}

	detail := decode[PublicEventDetail](t, e.do("GET", "/public/events/"+eventID.String()+"?locale=fr", nil))
	if len(detail.Series) != 1 || detail.Series[0].Name != "Série automne" || len(detail.Series[0].PerformanceIds) != 2 || detail.Series[0].PerformanceIds[0] != firstID {
		t.Fatalf("series context = %+v", detail.Series)
	}
	publicSeason := decode[PublicSeasonDetail](t, e.do("GET", "/public/seasons/"+season.Id.String()+"?locale=en", nil))
	if len(publicSeason.Events) != 1 {
		t.Fatalf("season duplicate event count = %d", len(publicSeason.Events))
	}

	conflictRec := e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: uuid.New(), Position: 3})
	if conflictRec.Code != http.StatusNotFound {
		t.Fatalf("attach unknown = %d", conflictRec.Code)
	}
}

func (e *env) createFestivalDay(venueID, eventID uuid.UUID, day int) Performance {
	e.t.Helper()
	kind := SlotKind(store.KindFestivalDay)
	opens, closes := "12:00", "23:00"
	date := openapi_types.Date{Time: time.Date(2026, 8, day, 0, 0, 0, 0, time.UTC)}
	p := decode[Performance](e.t, e.do("POST", "/performances", PerformanceCreate{
		EventId: eventID, VenueId: venueID, Kind: &kind,
		OperatingDate: &date, OpensAt: &opens, ClosesAt: &closes, Timezone: "America/Toronto",
	}))
	e.do("POST", "/ticket-types", TicketTypeCreate{
		PerformanceId: p.Id,
		Name:          LocalizedString{"en": fmt.Sprintf("Day %d", day), "fr": fmt.Sprintf("Jour %d", day)},
		Price:         Money{Amount: 7500, Currency: "CAD"},
	})
	return p
}

func TestFestivalCreateAttachDaysAndSharedCapacity(t *testing.T) {
	e := newEnv(t)
	venueID, eventID := e.dayEnv()
	first, second := e.createFestivalDay(venueID, eventID, 1), e.createFestivalDay(venueID, eventID, 2)
	festival := decode[Festival](t, e.do("POST", "/festivals", FestivalCreate{
		Name: LocalizedString{"en": "Summer Fest", "fr": "Festival d'été"}, SharedCapacity: 1000,
	}))
	festival = decode[Festival](t, e.do("POST", "/festivals/"+festival.Id.String()+"/days", FestivalDayAttach{PerformanceId: first.Id}))
	festival = decode[Festival](t, e.do("POST", "/festivals/"+festival.Id.String()+"/days", FestivalDayAttach{PerformanceId: second.Id}))
	if festival.SharedCapacity != 1000 || len(festival.MemberIds) != 2 {
		t.Fatalf("festival = %+v", festival)
	}
	for _, id := range []uuid.UUID{first.Id, second.Id} {
		if group := e.store.performances[id].CapacityGroupID; group == nil || *group != festival.Id {
			t.Fatalf("day %s capacity group = %v", id, group)
		}
	}

	_, performanceID := e.createFixture(false)
	if rec := e.do("POST", "/festivals/"+festival.Id.String()+"/days", FestivalDayAttach{PerformanceId: performanceID}); rec.Code != http.StatusConflict {
		t.Fatalf("performance-kind attach: %d", rec.Code)
	}
	crossOrg := e.store.performances[first.Id]
	crossOrg.CapacityGroupID = nil
	crossOrg.OrganizerID = uuid.New()
	e.store.performances[first.Id] = crossOrg
	otherFestival := decode[Festival](t, e.do("POST", "/festivals", FestivalCreate{Name: LocalizedString{"en": "Other", "fr": "Autre"}, SharedCapacity: 50}))
	// TKT-251: this slot now belongs to ANOTHER organizer, so the answer is 404 —
	// indistinguishable from an id that names no row. It was 400 ("entities must
	// belong to the same organizer") until the day lookup became organizer-scoped,
	// and that answer confirmed a guessed id names a real row someone else owns.
	crossTenantRec := e.do("POST", "/festivals/"+otherFestival.Id.String()+"/days", FestivalDayAttach{PerformanceId: first.Id})
	if crossTenantRec.Code != http.StatusNotFound {
		t.Fatalf("cross-organizer attach: %d, want 404", crossTenantRec.Code)
	}
	// And an id that names nothing answers IDENTICALLY. Comparing the bodies, not
	// just the codes (ai-review pass 2 [medium]): two 404s whose bodies differ
	// still tell the caller which id named a real row someone else owns, which is
	// the whole property this ticket buys.
	unknownRec := e.do("POST", "/festivals/"+otherFestival.Id.String()+"/days", FestivalDayAttach{PerformanceId: uuid.New()})
	if unknownRec.Code != crossTenantRec.Code || unknownRec.Body.String() != crossTenantRec.Body.String() {
		t.Fatalf("cross-tenant and unknown-id answers differ:\n cross-tenant: %d %s\n unknown:      %d %s",
			crossTenantRec.Code, crossTenantRec.Body.String(), unknownRec.Code, unknownRec.Body.String())
	}
	crossOrg.OrganizerID = orgID
	crossOrg.CapacityGroupID = &festival.Id
	e.store.performances[first.Id] = crossOrg
	if rec := e.do("POST", "/festivals/"+otherFestival.Id.String()+"/days", FestivalDayAttach{PerformanceId: first.Id}); rec.Code != http.StatusConflict {
		t.Fatalf("already-grouped attach: %d", rec.Code)
	}
	launched := e.store.festivals[otherFestival.Id]
	launched.Status = "published"
	e.store.festivals[otherFestival.Id] = launched
	third := e.createFestivalDay(venueID, eventID, 3)
	if rec := e.do("POST", "/festivals/"+otherFestival.Id.String()+"/days", FestivalDayAttach{PerformanceId: third.Id}); rec.Code != http.StatusConflict {
		t.Fatalf("non-draft festival attach: %d", rec.Code)
	}
}

func TestFestivalPublishCascadesAndEmitsSharedCapacity(t *testing.T) {
	e := newEnv(t)
	venueID, eventID := e.dayEnv()
	days := []Performance{e.createFestivalDay(venueID, eventID, 1), e.createFestivalDay(venueID, eventID, 2)}
	festival := decode[Festival](t, e.do("POST", "/festivals", FestivalCreate{Name: LocalizedString{"en": "Summer Fest", "fr": "Festival d'été"}, SharedCapacity: 1000}))
	for _, day := range days {
		e.do("POST", "/festivals/"+festival.Id.String()+"/days", FestivalDayAttach{PerformanceId: day.Id})
	}
	result := decode[FestivalLifecycleResult](t, e.do("POST", "/festivals/"+festival.Id.String()+"/publish", nil))
	if len(result.Performances) != 2 || len(e.pub.published) != 2 {
		t.Fatalf("publish result=%d events=%d", len(result.Performances), len(e.pub.published))
	}
	for _, p := range e.pub.published {
		if p.Status != "published" || p.CapacityGroupID == nil || *p.CapacityGroupID != festival.Id || p.SharedCapacity == nil || *p.SharedCapacity != 1000 {
			t.Fatalf("published festival day = %+v", p)
		}
	}
	e.do("POST", "/festivals/"+festival.Id.String()+"/publish", nil)
	if len(e.pub.published) != 2 {
		t.Fatal("idempotent festival publish re-emitted")
	}
	for _, day := range days {
		e.store.emitted[day.Id] = false
	}
	e.pub.calls = nil
	e.do("POST", "/festivals/"+festival.Id.String()+"/archive", nil)
	if !slices.Equal(e.pub.calls, []string{"published", "archived", "published", "archived"}) {
		t.Fatalf("owed publication/archive order = %v", e.pub.calls)
	}
}

func TestGroupedFestivalDayLifecycleMustUseFestivalCascade(t *testing.T) {
	e := newEnv(t)
	venueID, eventID := e.dayEnv()
	day := e.createFestivalDay(venueID, eventID, 1)
	festival := decode[Festival](t, e.do("POST", "/festivals", FestivalCreate{
		Name: LocalizedString{"en": "Summer Fest", "fr": "Festival d'été"}, SharedCapacity: 1000,
	}))
	e.do("POST", "/festivals/"+festival.Id.String()+"/days", FestivalDayAttach{PerformanceId: day.Id})

	rec := e.do("POST", "/performances/"+day.Id.String()+"/publish", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("direct grouped publish: %d", rec.Code)
	}
	if body := decode[Error](t, rec); body.Error != "grouped festival day must be published/archived via its festival" {
		t.Fatalf("direct grouped publish error = %q", body.Error)
	}
	if rec := e.do("POST", "/festivals/"+festival.Id.String()+"/publish", nil); rec.Code != http.StatusOK {
		t.Fatalf("festival publish: %d", rec.Code)
	}
	if got := e.store.performances[day.Id].Status; got != "published" {
		t.Fatalf("day after festival publish = %q", got)
	}

	rec = e.do("POST", "/performances/"+day.Id.String()+"/archive", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("direct grouped archive: %d", rec.Code)
	}
	if body := decode[Error](t, rec); body.Error != "grouped festival day must be published/archived via its festival" {
		t.Fatalf("direct grouped archive error = %q", body.Error)
	}
	if rec := e.do("POST", "/festivals/"+festival.Id.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("festival archive: %d", rec.Code)
	}
	if got := e.store.performances[day.Id].Status; got != "archived" {
		t.Fatalf("day after festival archive = %q", got)
	}
}

func TestFestivalPublicGroupedRead(t *testing.T) {
	e := newEnv(t)
	venueID, eventID := e.dayEnv()
	festival := decode[Festival](t, e.do("POST", "/festivals", FestivalCreate{Name: LocalizedString{"en": "Summer Fest", "fr": "Festival d'été"}, SharedCapacity: 1000}))
	if rec := e.do("GET", "/public/festivals/"+festival.Id.String()+"?locale=en", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("draft festival public read: %d", rec.Code)
	}
	for _, day := range []Performance{e.createFestivalDay(venueID, eventID, 1), e.createFestivalDay(venueID, eventID, 2)} {
		e.do("POST", "/festivals/"+festival.Id.String()+"/days", FestivalDayAttach{PerformanceId: day.Id})
	}
	e.do("POST", "/festivals/"+festival.Id.String()+"/publish", nil)
	rec := e.do("GET", "/public/festivals/"+festival.Id.String()+"?locale=en", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != CacheControlPublicReads {
		t.Fatalf("public festival: %d cache=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	detail := decode[PublicFestivalDetail](t, rec)
	if detail.Name != "Summer Fest" || len(detail.Days) != 2 {
		t.Fatalf("public festival = %+v", detail)
	}
}

func TestSeriesPublishConflictNamesBlockingSlotAndIsAtomic(t *testing.T) {
	e := newEnv(t)
	eventID, sellableID := e.createFixture(false)
	sellable := e.store.performances[sellableID]
	startsAt := sellable.StartsAt.Add(48 * time.Hour)
	blocking := decode[Performance](t, e.do("POST", "/performances", PerformanceCreate{
		EventId: eventID, VenueId: sellable.VenueID,
		StartsAt: &startsAt, Timezone: sellable.Timezone,
	}))
	series := decode[Series](t, e.do("POST", "/series", SeriesCreate{
		EventId: eventID,
		Name:    LocalizedString{"en": "Run", "fr": "Série"},
	}))
	e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: sellableID, Position: 1})
	e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: blocking.Id, Position: 2})

	rec := e.do("POST", "/series/"+series.Id.String()+"/publish", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("publish conflict: %d %s", rec.Code, rec.Body.String())
	}
	conflict := decode[SeriesTransitionConflict](t, rec)
	if conflict.BlockingPerformanceId == nil || *conflict.BlockingPerformanceId != blocking.Id {
		t.Fatalf("blocking performance = %v, want %s", conflict.BlockingPerformanceId, blocking.Id)
	}
	if e.store.performances[sellableID].Status != "draft" || e.store.performances[blocking.Id].Status != "draft" || len(e.pub.published) != 0 {
		t.Fatal("failed all-or-nothing preflight mutated or emitted a member")
	}

	e.do("POST", "/ticket-types", TicketTypeCreate{
		PerformanceId: blocking.Id,
		Name:          LocalizedString{"en": "Admission", "fr": "Admission"},
		Price:         Money{Amount: 2500, Currency: "CAD"},
	})
	if rec = e.do("POST", "/series/"+series.Id.String()+"/publish", nil); rec.Code != http.StatusOK {
		t.Fatalf("publish after repair: %d %s", rec.Code, rec.Body.String())
	}
	newStart := startsAt.Add(24 * time.Hour)
	late := decode[Performance](t, e.do("POST", "/performances", PerformanceCreate{
		EventId: eventID, VenueId: sellable.VenueID,
		StartsAt: &newStart, Timezone: sellable.Timezone,
	}))
	if rec = e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: late.Id, Position: 3}); rec.Code != http.StatusConflict {
		t.Fatalf("membership after launch: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSeriesArchiveBlocksOwedClosureThenEmitsInOrder(t *testing.T) {
	e := newEnv(t)
	eventID, firstID := e.createFixture(false)
	first := e.store.performances[firstID]
	startsAt := first.StartsAt.Add(24 * time.Hour)
	second := decode[Performance](t, e.do("POST", "/performances", PerformanceCreate{
		EventId: eventID, VenueId: first.VenueID,
		StartsAt: &startsAt, Timezone: first.Timezone,
	}))
	e.do("POST", "/ticket-types", TicketTypeCreate{
		PerformanceId: second.Id,
		Name:          LocalizedString{"en": "Second", "fr": "Deuxième"},
		Price:         Money{Amount: 5000, Currency: "EUR"},
	})
	series := decode[Series](t, e.do("POST", "/series", SeriesCreate{
		EventId: eventID,
		Name:    LocalizedString{"en": "Run", "fr": "Série"},
	}))
	e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: firstID, Position: 1})
	e.do("POST", "/series/"+series.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: second.Id, Position: 2})
	e.do("POST", "/series/"+series.Id.String()+"/publish", nil)

	owed := e.store.performances[firstID]
	owed.Closure.Version = 1
	e.store.performances[firstID] = owed
	rec := e.do("POST", "/series/"+series.Id.String()+"/archive", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("owed closure archive: %d %s", rec.Code, rec.Body.String())
	}
	conflict := decode[SeriesTransitionConflict](t, rec)
	if conflict.BlockingPerformanceId == nil || *conflict.BlockingPerformanceId != firstID {
		t.Fatalf("blocking performance = %v, want %s", conflict.BlockingPerformanceId, firstID)
	}
	if e.store.performances[firstID].Status != "published" || e.store.performances[second.Id].Status != "published" {
		t.Fatal("failed archive preflight partially mutated the series")
	}

	e.store.closureEmitted[firstID] = 1
	e.store.emitted[firstID] = false // exercise owed publication before archive
	e.pub.calls = nil
	rec = e.do("POST", "/series/"+series.Id.String()+"/archive", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive: %d %s", rec.Code, rec.Body.String())
	}
	if !slices.Equal(e.pub.calls, []string{"published", "archived", "archived"}) {
		t.Fatalf("event order = %v", e.pub.calls)
	}
	if e.store.performances[firstID].Status != "archived" || e.store.performances[second.Id].Status != "archived" {
		t.Fatal("series members were not archived")
	}
	e.do("POST", "/series/"+series.Id.String()+"/archive", nil)
	if !slices.Equal(e.pub.calls, []string{"published", "archived", "archived"}) {
		t.Fatalf("idempotent archive re-emitted: %v", e.pub.calls)
	}
}

func TestSeriesEmptyFrozenAndOrganizerMismatchContracts(t *testing.T) {
	e := newEnv(t)
	eventID, performanceID := e.createFixture(true)
	empty := decode[Series](t, e.do("POST", "/series", SeriesCreate{
		EventId: eventID,
		Name:    LocalizedString{"en": "Empty", "fr": "Vide"},
	}))
	for _, action := range []string{"publish", "archive"} {
		if rec := e.do("POST", "/series/"+empty.Id.String()+"/"+action, nil); rec.Code != http.StatusConflict {
			t.Fatalf("empty series %s: %d %s", action, rec.Code, rec.Body.String())
		}
	}
	if rec := e.do("POST", "/series/"+empty.Id.String()+"/performances", SeriesPerformanceAttach{PerformanceId: performanceID, Position: 1}); rec.Code != http.StatusConflict {
		t.Fatalf("attach published target: %d %s", rec.Code, rec.Body.String())
	}

	otherOrg, otherEventID, otherPerformanceID, otherSeriesID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	otherEvent := e.store.events[eventID]
	otherEvent.ID, otherEvent.OrganizerID = otherEventID, otherOrg
	e.store.events[otherEventID] = otherEvent
	otherPerformance := e.store.performances[performanceID]
	otherPerformance.ID, otherPerformance.OrganizerID, otherPerformance.EventID, otherPerformance.Status = otherPerformanceID, otherOrg, otherEventID, "draft"
	e.store.performances[otherPerformanceID] = otherPerformance
	otherSeries := store.Series{ID: otherSeriesID, OrganizerID: otherOrg, EventID: otherEventID, Name: store.LocalizedText{"en": "Other", "fr": "Autre"}, Members: []store.SeriesMember{}, CreatedAt: time.Now().UTC()}
	e.store.series[otherSeriesID] = otherSeries
	season := decode[Season](t, e.do("POST", "/seasons", SeasonCreate{Name: LocalizedString{"en": "Season", "fr": "Saison"}}))

	// TKT-251 (ai-review [high]): these fixtures build resources owned by ANOTHER
	// organizer, so they are the CROSS-TENANT case and now answer 404 — the same
	// as an id naming no row. Asserting 400 here pinned the distinguishable
	// behaviour this ticket removes, and it stayed green only because the fake
	// did not scope. The equivalence with an unknown id is asserted alongside,
	// because "both refuse" is weaker than "both refuse IDENTICALLY".
	crossTenant := []struct {
		path string
		body any
	}{
		{"/series/" + empty.Id.String() + "/performances", SeriesPerformanceAttach{PerformanceId: otherPerformanceID, Position: 1}},
		{"/seasons/" + season.Id.String() + "/series", SeasonSeriesAttach{SeriesId: otherSeriesID}},
		{"/seasons/" + season.Id.String() + "/events", SeasonEventAttach{EventId: otherEventID}},
	}
	unknown := []any{
		SeriesPerformanceAttach{PerformanceId: uuid.New(), Position: 1},
		SeasonSeriesAttach{SeriesId: uuid.New()},
		SeasonEventAttach{EventId: uuid.New()},
	}
	for i, tc := range crossTenant {
		rec := e.do("POST", tc.path, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("cross-tenant attach %s: %d %s, want 404", tc.path, rec.Code, rec.Body.String())
		}
		other := e.do("POST", tc.path, unknown[i])
		if other.Code != rec.Code || other.Body.String() != rec.Body.String() {
			t.Fatalf("cross-tenant and unknown-id answers differ for %s:\n cross-tenant: %d %s\n unknown:      %d %s\n"+
				"A distinguishable refusal confirms a guessed id names a real row owned by someone else.",
				tc.path, rec.Code, rec.Body.String(), other.Code, other.Body.String())
		}
	}

	// The LEGITIMATE mismatch still refuses with its own 400: the caller owns
	// both rows, they just belong to different events. Collapsing this into 404
	// would leave the owner unable to tell what is actually wrong.
	sameTenantOtherEventID := uuid.New()
	sameTenantEvent := e.store.events[eventID]
	sameTenantEvent.ID = sameTenantOtherEventID
	e.store.events[sameTenantOtherEventID] = sameTenantEvent
	sameTenantSlotID := uuid.New()
	sameTenantSlot := e.store.performances[performanceID]
	sameTenantSlot.ID, sameTenantSlot.EventID, sameTenantSlot.Status = sameTenantSlotID, sameTenantOtherEventID, "draft"
	e.store.performances[sameTenantSlotID] = sameTenantSlot
	if rec := e.do("POST", "/series/"+empty.Id.String()+"/performances",
		SeriesPerformanceAttach{PerformanceId: sameTenantSlotID, Position: 1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("same-tenant cross-event attach: %d %s, want 400 — the owner owns both rows",
			rec.Code, rec.Body.String())
	}
}

// --- US-009: typed dated slot (kinds, attributes, closure) ---

// dayEnv creates a venue + event and returns their ids for slot-kind tests.
func (e *env) dayEnv() (venueID, eventID uuid.UUID) {
	e.t.Helper()
	v := decode[Venue](e.t, e.do("POST", "/venues", VenueCreate{Name: "La Ronde", GaCapacity: 800}))
	ev := decode[Event](e.t, e.do("POST", "/events", EventCreate{
		Name: LocalizedString{"fr": "Journée parc", "en": "Park day"},
	}))
	return v.Id, ev.Id
}

func TestCreateOperatingDaySlot(t *testing.T) {
	e := newEnv(t)
	venueID, eventID := e.dayEnv()
	kind := SlotKind("operating_day")
	opens, closes := "10:00", "02:00" // spans midnight
	opDate := openapi_types.Date{Time: time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC)}
	max := int32(3)
	rec := e.do("POST", "/performances", PerformanceCreate{
		EventId: eventID, VenueId: venueID, Kind: &kind,
		OperatingDate: &opDate, OpensAt: &opens, ClosesAt: &closes, Timezone: "America/Toronto",
		ReEntry: &ReEntryPolicy{Mode: "count_limited", MaxEntries: &max, RequiresExit: true},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create operating_day: %d %s", rec.Code, rec.Body.String())
	}
	p := decode[Performance](t, rec)
	if p.Kind != "operating_day" || p.StartsAt != nil || p.OperatingDate == nil ||
		p.OpensAt == nil || *p.OpensAt != "10:00" || *p.ClosesAt != "02:00" {
		t.Fatalf("operating_day attributes not persisted: %+v", p)
	}
	if p.ReEntry.Mode != "count_limited" || p.ReEntry.MaxEntries == nil || *p.ReEntry.MaxEntries != 3 || !p.ReEntry.RequiresExit {
		t.Fatalf("re_entry not persisted: %+v", p.ReEntry)
	}
	if p.Closure.Status != "open" {
		t.Fatalf("new slot must be open, got %q", p.Closure.Status)
	}
}

func TestCreateSlotKindValidations(t *testing.T) {
	e := newEnv(t)
	venueID, eventID := e.dayEnv()
	base := func() PerformanceCreate {
		return PerformanceCreate{EventId: eventID, VenueId: venueID, Timezone: "America/Toronto"}
	}
	opens, closes := "09:00", "17:00"
	opDate := openapi_types.Date{Time: time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC)}
	instant := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	festival := SlotKind("festival_day")
	perfKind := SlotKind("performance")
	max := int32(2)

	cases := []struct {
		name string
		body PerformanceCreate
	}{
		{"performance without starts_at", func() PerformanceCreate { b := base(); b.Kind = &perfKind; return b }()},
		{"performance with operating window", func() PerformanceCreate {
			b := base()
			b.Kind = &perfKind
			b.StartsAt = &instant
			b.OpensAt = &opens
			return b
		}()},
		{"day kind with starts_at", func() PerformanceCreate {
			b := base()
			b.Kind = &festival
			b.StartsAt = &instant
			b.OperatingDate = &opDate
			b.OpensAt = &opens
			b.ClosesAt = &closes
			return b
		}()},
		{"day kind missing closes_at", func() PerformanceCreate {
			b := base()
			b.Kind = &festival
			b.OperatingDate = &opDate
			b.OpensAt = &opens
			return b
		}()},
		{"count_limited without max", func() PerformanceCreate {
			b := base()
			b.StartsAt = &instant
			b.ReEntry = &ReEntryPolicy{Mode: "count_limited"}
			return b
		}()},
		{"max on non-count_limited", func() PerformanceCreate {
			b := base()
			b.StartsAt = &instant
			b.ReEntry = &ReEntryPolicy{Mode: "single", MaxEntries: &max}
			return b
		}()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if rec := e.do("POST", "/performances", c.body); rec.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPublishEmitsSlotKind(t *testing.T) {
	e := newEnv(t)
	venueID, eventID := e.dayEnv()
	kind := SlotKind("festival_day")
	opens, closes := "12:00", "23:00"
	opDate := openapi_types.Date{Time: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	perf := decode[Performance](t, e.do("POST", "/performances", PerformanceCreate{
		EventId: eventID, VenueId: venueID, Kind: &kind,
		OperatingDate: &opDate, OpensAt: &opens, ClosesAt: &closes, Timezone: "Europe/Paris",
	}))
	e.do("POST", "/ticket-types", TicketTypeCreate{
		PerformanceId: perf.Id,
		Name:          LocalizedString{"fr": "Pass jour", "en": "Day pass"}, Price: Money{Amount: 9000, Currency: "EUR"},
	})
	if rec := e.do("POST", "/performances/"+perf.Id.String()+"/publish", nil); rec.Code != http.StatusOK {
		t.Fatalf("publish: %d %s", rec.Code, rec.Body.String())
	}
	if len(e.pub.published) != 1 || e.pub.published[0].Kind != "festival_day" {
		t.Fatalf("publication event must carry the slot kind, got %+v", e.pub.published)
	}
}

func TestClosureToggleLifecycle(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true) // published performance
	reason := "storm"

	// close
	rec := e.do("POST", "/performances/"+perfID.String()+"/close", SlotCloseRequest{Reason: &reason})
	if rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body.String())
	}
	p := decode[Performance](t, rec)
	if p.Closure.Status != "closed" || p.Closure.Reason == nil || *p.Closure.Reason != "storm" || p.Closure.ClosedAt == nil {
		t.Fatalf("closure not applied: %+v", p.Closure)
	}
	if len(e.pub.closed) != 1 {
		t.Fatalf("close must emit once, got %d", len(e.pub.closed))
	}

	// idempotent re-close: no new emission
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusOK {
		t.Fatalf("re-close: %d", rec.Code)
	}
	if len(e.pub.closed) != 1 {
		t.Fatalf("idempotent re-close must not re-emit, got %d", len(e.pub.closed))
	}

	// reopen
	rec = e.do("POST", "/performances/"+perfID.String()+"/reopen", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reopen: %d %s", rec.Code, rec.Body.String())
	}
	p = decode[Performance](t, rec)
	if p.Closure.Status != "open" || p.Closure.ClosedAt != nil {
		t.Fatalf("reopen not applied: %+v", p.Closure)
	}
	if len(e.pub.reopened) != 1 {
		t.Fatalf("reopen must emit once, got %d", len(e.pub.reopened))
	}
}

// Archive stays legal from a closed slot (spike §Case 3): closure is orthogonal
// to the lifecycle, so a closed day can be archived without first reopening.
func TestArchiveLegalFromClosed(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true)
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusOK {
		t.Fatalf("close: %d", rec.Code)
	}
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("archive from closed must be legal, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestClosureRejectsUnpublished(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(false) // draft
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusConflict {
		t.Fatalf("closing a draft must be 409, got %d %s", rec.Code, rec.Body.String())
	}
}

// A closure must never overtake the slot's publication event. If publish
// commits but its emission fails, a subsequent close emits the owed publication
// first, then the closure — consumers see publish before closed.
func TestCloseEmitsOwedPublishBeforeClosure(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(false) // draft + priced (publishable)
	// publish, but the emission fails: status becomes published, its event owed.
	e.pub.failNext = true
	if rec := e.do("POST", "/performances/"+perfID.String()+"/publish", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("publish emission failure must be 500, got %d", rec.Code)
	}
	if len(e.pub.calls) != 0 {
		t.Fatalf("failed publish must record nothing, got %v", e.pub.calls)
	}
	// close: owed publication emitted before the closure event.
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusOK {
		t.Fatalf("close: %d %s", rec.Code, rec.Body.String())
	}
	if want := []string{"published", "closed"}; !slices.Equal(e.pub.calls, want) {
		t.Fatalf("emission order = %v, want %v", e.pub.calls, want)
	}
	// idempotent re-close emits nothing new.
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusOK {
		t.Fatalf("re-close: %d", rec.Code)
	}
	if len(e.pub.calls) != 2 {
		t.Fatalf("idempotent re-close must not re-emit, got %v", e.pub.calls)
	}
}

// Archiving must not strand an owed closure event: while the closed event is
// unemitted, archive is refused (409) so the toggle can still re-emit it. Once
// emitted, archive-from-closed proceeds (spike §Case 3).
func TestArchiveRefusedWhileClosureOwed(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true)
	e.pub.failClosureNext = true
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("close emission failure: %d", rec.Code)
	}
	// closure event owed (emitted=0 < version=1): archive must refuse.
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusConflict {
		t.Fatalf("archive while closure owed must be 409, got %d %s", rec.Code, rec.Body.String())
	}
	// re-emit the owed closure, then archive succeeds.
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusOK {
		t.Fatalf("retry close: %d", rec.Code)
	}
	if rec := e.do("POST", "/performances/"+perfID.String()+"/archive", nil); rec.Code != http.StatusOK {
		t.Fatalf("archive after closure emitted: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCloseRetriesEmissionAfterFailure(t *testing.T) {
	e := newEnv(t)
	_, perfID := e.createFixture(true)
	e.pub.failClosureNext = true
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("emission failure must surface as 500, got %d", rec.Code)
	} else if !strings.Contains(rec.Body.String(), "slot state changed but the closure event was not emitted; retry close") {
		t.Fatalf("recovery body lost, got: %s", rec.Body.String())
	}
	if len(e.pub.closed) != 0 {
		t.Fatalf("failed emission must not record, got %d", len(e.pub.closed))
	}
	// retry re-emits the still-owed transition (same deterministic id at the stream)
	if rec := e.do("POST", "/performances/"+perfID.String()+"/close", nil); rec.Code != http.StatusOK {
		t.Fatalf("retry close: %d %s", rec.Code, rec.Body.String())
	}
	if len(e.pub.closed) != 1 {
		t.Fatalf("retry must emit the owed closure, got %d", len(e.pub.closed))
	}
}

// TestListPublicVenues covers the US-018 back-office venue read: organizer-scoped,
// hours-tier Cache-Control (ADR-004, distinct from the minutes tier), full Venue
// payload conforming to the contract (ADR-028), and a 400 on a missing/invalid
// organizer_id. Response validation runs through env.do (spec conformance).
func TestListPublicVenues(t *testing.T) {
	e := newEnv(t)
	otherOrg := uuid.MustParse("00000000-0000-0000-0000-0000000000ff")
	// Two venues for orgID, one for another organizer — the read must scope.
	//
	// The third is created by a caller ACTING FOR otherOrg (TKT-245): the organizer
	// is no longer a body field, so the only way to seed another tenant's row is to
	// present that tenant's assertion. Writing it any other way would leave all
	// three venues under orgID and the "want 2" assertion below could not fail —
	// a fixture that cannot construct the state it claims to test.
	_ = decode[Venue](t, e.do("POST", "/venues",
		VenueCreate{Name: "Zed Hall", GaCapacity: 900}))
	_ = decode[Venue](t, e.do("POST", "/venues",
		VenueCreate{Name: "Alpha Room", GaCapacity: 200}))
	_ = decode[Venue](t, e.doWithHeaders("POST", "/venues",
		VenueCreate{Name: "Not Ours", GaCapacity: 100}, map[string]string{
			staffWriteHeader:         testStaffWriteToken,
			organizerAssertionHeader: e.assertionFor(otherOrg),
		}))

	rec := e.do("GET", "/public/venues?organizer_id="+orgID.String(), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list venues: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600, s-maxage=3600" {
		t.Fatalf("venue read must carry the ADR-004 hours tier, got %q", got)
	}
	out := decode[PublicVenueList](t, rec)
	if len(out.Venues) != 2 {
		t.Fatalf("read must be organizer-scoped: want 2, got %d", len(out.Venues))
	}
	// Deterministic order (ORDER BY name) for the smoke assertion + screenshot.
	if out.Venues[0].Name != "Alpha Room" || out.Venues[1].Name != "Zed Hall" {
		t.Fatalf("venues must be name-ordered, got %q, %q", out.Venues[0].Name, out.Venues[1].Name)
	}
	for _, v := range out.Venues {
		if v.OrganizerId != orgID {
			t.Fatalf("scoping leak: got organizer %s", v.OrganizerId)
		}
		if v.GaCapacity == 0 || v.Id == (uuid.UUID{}) {
			t.Fatalf("venue payload incomplete: %+v", v)
		}
	}
}

func TestListPublicVenuesRejectsBadOrganizer(t *testing.T) {
	e := newEnv(t)
	for _, tt := range []struct {
		name, query string
	}{
		{"missing", ""},
		{"malformed", "?organizer_id=not-a-uuid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := e.do("GET", "/public/venues"+tt.query, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("want 400, got %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestInternalSeatMapPinsRead covers the reconciliation read route (TKT-112): it is
// credential-guarded like every other /internal path, it bounds the page, and it hands back
// the pin fields the reconciler needs. Catalog declares some internal operations and hand-mounts
// others; this ticket moves 3 declared to 6, against 7 that stay hand-mounted. It does not
// unify the convention and must not claim to.
func TestInternalSeatMapPinsRead(t *testing.T) {
	e := newEnv(t)
	pinID, org, seatMap := uuid.New(), uuid.New(), uuid.New()
	e.store.pinPage = []store.SeatMapPin{{ID: pinID, OrganizerID: org, SeatMapID: seatMap,
		SeatIdentity: "Orchestra/A/1", PinnedBy: "hold:" + uuid.New().String()}}
	for _, tt := range []struct {
		name, token, query string
		want               int
	}{
		{name: "missing credential", query: "", want: http.StatusUnauthorized},
		{name: "wrong credential", token: "wrong", want: http.StatusUnauthorized},
		{name: "first page", token: "test-internal-token", want: http.StatusOK},
		{name: "explicit cursor and limit", token: "test-internal-token", query: "?after=" + uuid.New().String() + "&limit=10", want: http.StatusOK},
		{name: "malformed cursor", token: "test-internal-token", query: "?after=not-a-uuid", want: http.StatusBadRequest},
		{name: "non-numeric limit", token: "test-internal-token", query: "?limit=lots", want: http.StatusBadRequest},
		{name: "zero limit", token: "test-internal-token", query: "?limit=0", want: http.StatusBadRequest},
		{name: "limit over the bound", token: "test-internal-token",
			query: fmt.Sprintf("?limit=%d", store.MaxSeatMapPinPage+1), want: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hdr := map[string]string{}
			if tt.token != "" {
				hdr["X-Internal-Token"] = tt.token
			}
			res := e.doWithHeaders(http.MethodGet, "/internal/seat-map-pins"+tt.query, nil, hdr)
			if res.Code != tt.want {
				t.Fatalf("status=%d want=%d body=%s", res.Code, tt.want, res.Body.String())
			}
			if tt.want != http.StatusOK {
				return
			}
			var body struct {
				Pins []struct {
					ID           uuid.UUID `json:"id"`
					OrganizerID  uuid.UUID `json:"organizer_id"`
					SeatMapID    uuid.UUID `json:"seat_map_id"`
					SeatIdentity string    `json:"seat_identity"`
					PinnedBy     string    `json:"pinned_by"`
				} `json:"pins"`
			}
			if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %s: %v", res.Body.String(), err)
			}
			if len(body.Pins) != 1 {
				t.Fatalf("pins = %d want 1 (%s)", len(body.Pins), res.Body.String())
			}
			got := body.Pins[0]
			if got.ID != pinID || got.OrganizerID != org || got.SeatMapID != seatMap ||
				got.SeatIdentity != "Orchestra/A/1" {
				t.Fatalf("pin payload %+v", got)
			}
		})
	}
	if e.store.pinLimits[0] != reconcileDefaultPinPage {
		t.Fatalf("default limit = %d want %d", e.store.pinLimits[0], reconcileDefaultPinPage)
	}
}

// TestInternalSeatMapPinWriteBounds tests both pin and unpin operations against the real router.
// It verifies:
//  1. Unauthenticated requests return 401, not 400 (the schema oracle guard).
//  2. Valid 200/45 values reach the fake store exactly once.
//  3. Malformation classes (syntax, type, absence, identity, range) are rejected without store calls,
//     or map to appropriate statuses (404, 409) when reaching the store.
//
// Mutation that makes this test red:
//  1. In services/catalog/api/openapi.yaml, changing SeatPinRequest.pinned_by.maxLength from 45 to 46
//     makes the 46-char limit+1 test expect 400 but receive 200.
//  2. Removing guardInternalSurface makes unauthenticated malformed requests return 400 instead of 401.
func TestInternalSeatMapPinWriteBounds(t *testing.T) {
	operations := []struct {
		name       string
		pathSuffix string
		isPin      bool
	}{
		{name: "pin", pathSuffix: "/pins", isPin: true},
		{name: "unpin", pathSuffix: "/unpins", isPin: false},
	}

	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			setup := func() *env {
				return newEnv(t)
			}

			doReq := func(e *env, token, path, body string) *httptest.ResponseRecorder {
				hdr := map[string]string{}
				if token != "" {
					hdr["X-Internal-Token"] = token
				}
				return e.doWithHeaders(http.MethodPost, path, body, hdr)
			}

			getCalls := func(e *env) []store.BatchPinInput {
				if op.isPin {
					return e.store.pinCalls
				}
				return e.store.unpinCalls
			}

			orgID := uuid.New()
			seatMapID := uuid.New()
			path := "/internal/seat-maps/" + seatMapID.String() + op.pathSuffix

			// 1. Schema oracle guard: unauthenticated or bad-token requests must return 401, NOT 400,
			// even when the request body or path is malformed.
			t.Run("schema oracle guard returns 401", func(t *testing.T) {
				for _, tc := range []struct {
					name  string
					token string
					body  string
				}{
					{name: "missing token with valid body", token: "", body: fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"],"pinned_by":"hold:1"}`, orgID)},
					{name: "missing token with syntax error body", token: "", body: `{"broken_json`},
					{name: "missing token with over-limit identity", token: "", body: fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["%s"],"pinned_by":"hold:1"}`, orgID, strings.Repeat("A", 201))},
					{name: "wrong token with syntax error body", token: "wrong", body: `{"broken_json`},
				} {
					t.Run(tc.name, func(t *testing.T) {
						e := setup()
						rec := doReq(e, tc.token, path, tc.body)
						if rec.Code != http.StatusUnauthorized {
							t.Fatalf("status=%d want 401 body=%s", rec.Code, rec.Body.String())
						}
						if len(getCalls(e)) != 0 {
							t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
						}
					})
				}
			})

			// 2. Valid exact-limit values (200-char seat identity and 45-char pinned_by) reach fake store exactly once.
			t.Run("valid exact-limit reaches fake store once", func(t *testing.T) {
				e := setup()
				identity200 := strings.Repeat("s", 200)
				pinnedBy45 := strings.Repeat("p", 45)
				body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["%s"],"pinned_by":"%s"}`, orgID, identity200, pinnedBy45)

				rec := doReq(e, "test-internal-token", path, body)
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
				}
				calls := getCalls(e)
				if len(calls) != 1 {
					t.Fatalf("expected 1 store call, got %d", len(calls))
				}
				call := calls[0]
				if call.OrganizerID != orgID || call.SeatMapID != seatMapID || len(call.SeatIdentities) != 1 ||
					call.SeatIdentities[0] != identity200 || call.PinnedBy != pinnedBy45 {
					t.Fatalf("unexpected call input: %+v", call)
				}
			})

			// 3. Malformation classes
			// Class: syntax
			t.Run("class syntax", func(t *testing.T) {
				for _, tc := range []struct {
					name string
					body string
				}{
					{name: "malformed json", body: `{"organizer_id":`},
					{name: "truncated json array", body: fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"`, orgID)},
				} {
					t.Run(tc.name, func(t *testing.T) {
						e := setup()
						rec := doReq(e, "test-internal-token", path, tc.body)
						if rec.Code != http.StatusBadRequest {
							t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
						}
						if len(getCalls(e)) != 0 {
							t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
						}
					})
				}
			})

			// Class: type
			t.Run("class type", func(t *testing.T) {
				for _, tc := range []struct {
					name string
					body string
				}{
					{name: "pinned_by is number", body: fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"],"pinned_by":7}`, orgID)},
					{name: "organizer_id is number", body: `{"organizer_id":123,"seat_identities":["A1"],"pinned_by":"hold:1"}`},
					{name: "seat_identities is string", body: fmt.Sprintf(`{"organizer_id":"%s","seat_identities":"A1","pinned_by":"hold:1"}`, orgID)},
					{name: "seat_identities element is number", body: fmt.Sprintf(`{"organizer_id":"%s","seat_identities":[123],"pinned_by":"hold:1"}`, orgID)},
				} {
					t.Run(tc.name, func(t *testing.T) {
						e := setup()
						rec := doReq(e, "test-internal-token", path, tc.body)
						if rec.Code != http.StatusBadRequest {
							t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
						}
						if len(getCalls(e)) != 0 {
							t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
						}
					})
				}
			})

			// Class: absence
			t.Run("class absence", func(t *testing.T) {
				for _, tc := range []struct {
					name string
					body string
				}{
					{name: "missing organizer_id", body: `{"seat_identities":["A1"],"pinned_by":"hold:1"}`},
					{name: "missing seat_identities", body: fmt.Sprintf(`{"organizer_id":"%s","pinned_by":"hold:1"}`, orgID)},
					{name: "missing pinned_by", body: fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"]}`, orgID)},
					{name: "nil organizer_id uuid", body: `{"organizer_id":"00000000-0000-0000-0000-000000000000","seat_identities":["A1"],"pinned_by":"hold:1"}`},
				} {
					t.Run(tc.name, func(t *testing.T) {
						e := setup()
						rec := doReq(e, "test-internal-token", path, tc.body)
						if rec.Code != http.StatusBadRequest {
							t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
						}
						if len(getCalls(e)) != 0 {
							t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
						}
					})
				}
			})

			// Class: identity
			t.Run("class identity", func(t *testing.T) {
				validBody := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"],"pinned_by":"hold:1"}`, orgID)

				t.Run("malformed path uuid", func(t *testing.T) {
					e := setup()
					rec := doReq(e, "test-internal-token", "/internal/seat-maps/not-a-uuid"+op.pathSuffix, validBody)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})

				if op.isPin {
					t.Run("identity not found in store returns 409", func(t *testing.T) {
						e := setup()
						e.store.pinErr = store.ErrSeatIdentityNotFound
						rec := doReq(e, "test-internal-token", path, validBody)
						if rec.Code != http.StatusConflict {
							t.Fatalf("status=%d want 409 body=%s", rec.Code, rec.Body.String())
						}
						if len(getCalls(e)) != 1 {
							t.Fatalf("expected 1 store call, got %d", len(getCalls(e)))
						}
					})
				}

				t.Run("seat map not found in store returns 404", func(t *testing.T) {
					e := setup()
					if op.isPin {
						e.store.pinErr = store.ErrNotFound
					} else {
						e.store.unpinErr = store.ErrNotFound
					}
					rec := doReq(e, "test-internal-token", path, validBody)
					if rec.Code != http.StatusNotFound {
						t.Fatalf("status=%d want 404 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 1 {
						t.Fatalf("expected 1 store call, got %d", len(getCalls(e)))
					}
				})

				if !op.isPin {
					t.Run("unpin family not found in store returns 200 idempotent", func(t *testing.T) {
						e := setup()
						e.store.unpinErr = store.ErrSeatMapFamilyNotFound
						rec := doReq(e, "test-internal-token", path, validBody)
						if rec.Code != http.StatusOK {
							t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
						}
						if len(getCalls(e)) != 1 {
							t.Fatalf("expected 1 store call, got %d", len(getCalls(e)))
						}
					})
				}
			})

			// Class: range
			t.Run("class range", func(t *testing.T) {
				t.Run("seat_identities empty array", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":[],"pinned_by":"hold:1"}`, orgID)
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})

				t.Run("seat_identities element empty string", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":[""],"pinned_by":"hold:1"}`, orgID)
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})

				// Pins TKT-143's deliberate contract change: a whitespace-only identity was
				// forwarded to the store (409 on pin, idempotent 200 on unpin) and is now
				// refused as malformed. See decodeSeatPinRequest for why. This assertion is
				// about the new rule, not about preserved behaviour.
				t.Run("seat_identities element whitespace only", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["   "],"pinned_by":"hold:1"}`, orgID)
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})

				t.Run("seat_identities element exact limit 200 chars", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["%s"],"pinned_by":"hold:1"}`, orgID, strings.Repeat("s", 200))
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusOK {
						t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 1 {
						t.Fatalf("expected 1 store call, got %d", len(getCalls(e)))
					}
				})

				t.Run("seat_identities element limit+1 201 chars", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["%s"],"pinned_by":"hold:1"}`, orgID, strings.Repeat("s", 201))
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})

				t.Run("pinned_by empty string", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"],"pinned_by":""}`, orgID)
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})

				t.Run("pinned_by whitespace only", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"],"pinned_by":"   "}`, orgID)
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})

				t.Run("pinned_by exact limit 45 chars", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"],"pinned_by":"%s"}`, orgID, strings.Repeat("p", 45))
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusOK {
						t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 1 {
						t.Fatalf("expected 1 store call, got %d", len(getCalls(e)))
					}
				})

				t.Run("pinned_by limit+1 46 chars", func(t *testing.T) {
					e := setup()
					body := fmt.Sprintf(`{"organizer_id":"%s","seat_identities":["A1"],"pinned_by":"%s"}`, orgID, strings.Repeat("p", 46))
					rec := doReq(e, "test-internal-token", path, body)
					if rec.Code != http.StatusBadRequest {
						t.Fatalf("status=%d want 400 body=%s", rec.Code, rec.Body.String())
					}
					if len(getCalls(e)) != 0 {
						t.Fatalf("expected 0 store calls, got %d", len(getCalls(e)))
					}
				})
			})
		})
	}
}

// TKT-235 sales-channel registry. The fake mirrors the real store's SEMANTICS,
// not its SQL: per-organizer code uniqueness, code immutability on update, and
// the enabled filter applied at lookup rather than by the caller. A fake that
// let the handler get away with post-filtering would make the API tests agree
// with a store that leaks disabled channels to the public read.
func (f *fakeStore) CreateChannel(_ context.Context, in store.ChannelInput) (store.Channel, error) {
	if err := f.rejectUnknownOrganizer(in.OrganizerID); err != nil {
		return store.Channel{}, err
	}
	if f.channels == nil {
		f.channels = map[uuid.UUID]store.Channel{}
	}
	for _, c := range f.channels {
		// Exact, case-sensitive, per organizer — 'POS' and 'pos' coexist.
		if c.OrganizerID == in.OrganizerID && c.Code == in.Code {
			return store.Channel{}, store.ErrChannelCodeTaken
		}
	}
	now := time.Now().UTC()
	c := store.Channel{
		ID:          uuid.New(),
		OrganizerID: in.OrganizerID,
		Code:        in.Code,
		DisplayName: in.DisplayName,
		Kind:        in.Kind,
		Enabled:     in.Enabled,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	f.channels[c.ID] = c
	return c, nil
}

func (f *fakeStore) UpdateChannel(_ context.Context, organizerID, id uuid.UUID, in store.ChannelUpdate) (store.Channel, error) {
	c, ok := f.channels[id]
	// Scoped to the tenant, exactly as the real store is: a channel belonging to
	// another organizer is ErrNotFound, indistinguishable from one that does not
	// exist. A fake that skipped this would let the handler tests agree with a
	// store that leaks across tenants.
	if !ok || c.OrganizerID != organizerID {
		return store.Channel{}, store.ErrNotFound
	}
	// TKT-325: the same order as the real store — ownership, then revision,
	// then code — and the bump happens only on success. This fake compares in
	// Go with no lock, so API tests prove the handler forwards the token and
	// maps the refusal; the lock and the SQL order are proved by the store
	// smoke tests (channels_smoke_test.go), the tier where they exist.
	if in.ExpectedRevision != c.Revision {
		return store.Channel{}, store.ErrChannelRevisionMismatch
	}
	if in.Code != c.Code {
		return store.Channel{}, store.ErrChannelCodeImmutable
	}
	c.DisplayName = in.DisplayName
	c.Kind = in.Kind
	c.Enabled = in.Enabled
	c.Revision++
	// Written explicitly, as the real store does — there is no trigger.
	c.UpdatedAt = time.Now().UTC().Add(time.Millisecond)
	f.channels[id] = c
	return c, nil
}

func (f *fakeStore) ListChannels(_ context.Context, organizerID uuid.UUID) ([]store.Channel, error) {
	out := make([]store.Channel, 0)
	for _, c := range f.channels {
		if c.OrganizerID == organizerID {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out, nil
}

func (f *fakeStore) ListEnabledChannels(_ context.Context, organizerID uuid.UUID) ([]store.PublicChannel, error) {
	out := make([]store.PublicChannel, 0)
	for _, c := range f.channels {
		if c.OrganizerID == organizerID && c.Enabled {
			out = append(out, store.PublicChannel{Code: c.Code, DisplayName: c.DisplayName})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out, nil
}

// TestEveryTransitionPassesTheVerifiedOrganizerToTheStore closes the gap between
// "the handler calls organizerFor" and "the handler passes what organizerFor
// returned".
//
// TKT-251 ai-review [medium], confirmed: the fake recorded the organizer every
// transition was called with, and NOTHING read it. A handler passing uuid.Nil, a
// hard-coded organizer, or another request's organizer would have left the whole
// API suite green — the store smoke tests call the store directly and cannot see
// a caller error, and the AST invariant only proves the handler MENTIONS
// organizerFor, not what it does with the value.
//
// Driven through the real router so the assertion is filled the way production
// fills it, and the expected value is the one the ASSERTION names — derived from
// the request, never read back from what the handler happened to pass.
//
// ai-review pass 2 [high], confirmed by mutation: an earlier version drove every
// case with the env's default organizer, which IS the package-global `orgID`.
// Replacing a handler's argument with that constant left the test green — it
// proved the value was not uuid.Nil, not that it came from the assertion. Each
// case now runs under TWO organizers, both freshly generated and distinct from
// `orgID`, so a hard-coded constant and a value leaked from a previous request
// both fail.
func TestEveryTransitionPassesTheVerifiedOrganizerToTheStore(t *testing.T) {
	e := newEnv(t)
	eventID, performanceID := e.createFixture(false)

	series := decode[Series](t, e.do("POST", "/series", SeriesCreate{
		EventId: eventID, Name: LocalizedString{"en": "S", "fr": "S"},
	}))
	season := decode[Season](t, e.do("POST", "/seasons", SeasonCreate{
		Name: LocalizedString{"en": "Se", "fr": "Se"},
	}))
	festival := decode[Festival](t, e.do("POST", "/festivals", FestivalCreate{
		Name: LocalizedString{"en": "F", "fr": "F"}, SharedCapacity: 10,
	}))
	venue := decode[Venue](t, e.do("POST", "/venues", VenueCreate{Name: "V", GaCapacity: 10}))
	seatMap := decode[SeatMap](t, e.do("POST", "/venues/"+venue.Id.String()+"/seat-maps",
		SeatMapCreate{Name: "M"}))

	// One row per transition. The bodies need not succeed — the organizer is
	// recorded on entry to the store, so a 404/409 still proves the wiring.
	for _, tc := range []struct {
		method string
		path   string
		body   any
		store  string
	}{
		{"POST", "/performances/" + performanceID.String() + "/publish", nil, "PublishPerformance"},
		{"POST", "/performances/" + performanceID.String() + "/archive", nil, "ArchivePerformance"},
		{"POST", "/performances/" + performanceID.String() + "/close", SlotCloseRequest{}, "CloseSlot"},
		{"POST", "/performances/" + performanceID.String() + "/reopen", nil, "ReopenSlot"},
		{"POST", "/series/" + series.Id.String() + "/publish", nil, "PublishSeries"},
		{"POST", "/series/" + series.Id.String() + "/archive", nil, "ArchiveSeries"},
		{"POST", "/series/" + series.Id.String() + "/performances", SeriesPerformanceAttach{PerformanceId: performanceID, Position: 1}, "AttachPerformanceToSeries"},
		{"POST", "/seasons/" + season.Id.String() + "/series", SeasonSeriesAttach{SeriesId: series.Id}, "AttachSeriesToSeason"},
		{"POST", "/seasons/" + season.Id.String() + "/events", SeasonEventAttach{EventId: eventID}, "AttachEventToSeason"},
		{"POST", "/festivals/" + festival.Id.String() + "/publish", nil, "PublishFestival"},
		{"POST", "/festivals/" + festival.Id.String() + "/archive", nil, "ArchiveFestival"},
		{"POST", "/festivals/" + festival.Id.String() + "/days", FestivalDayAttach{PerformanceId: performanceID}, "AttachDayToFestival"},
		{"POST", "/seat-maps/" + seatMap.Id.String() + "/publish", nil, "PublishSeatMap"},
	} {
		t.Run(tc.store, func(t *testing.T) {
			// Two DIFFERENT organizers, neither of them orgID and neither of them
			// the other. One run cannot distinguish "took it from the assertion"
			// from "happens to equal this fixture's tenant"; two runs that each
			// report their own organizer can only come from the assertion.
			for _, acting := range []uuid.UUID{uuid.New(), uuid.New()} {
				delete(e.store.organizerSeen, tc.store)
				e.doWithHeaders(tc.method, tc.path, tc.body, map[string]string{
					staffWriteHeader:         testStaffWriteToken,
					organizerAssertionHeader: e.assertionFor(acting),
				})

				got, ok := e.store.organizerSeen[tc.store]
				if !ok {
					t.Fatalf("%s never reached the store — this row cannot prove anything about "+
						"the organizer it was called with", tc.store)
				}
				if got != acting {
					t.Fatalf("%s got organizer %v, want %v (the one THIS request's assertion names). "+
						"A handler passing uuid.Nil, a hard-coded id, or a value left over from "+
						"another request writes for the wrong tenant.",
						tc.store, got, acting)
				}
			}
		})
	}
}
