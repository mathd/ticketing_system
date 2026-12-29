package api

// Slot and group lifecycle handlers: publish, archive, close and reopen, plus
// ticket-type creation. Resource-idempotent and at-least-once on the event
// (ADR-018); a grouped member refuses its own transition.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"ticketing/services/catalog/internal/emission"
	"ticketing/services/catalog/internal/store"

	"github.com/google/uuid"
)

// PublishPerformance is idempotent on the resource and at-least-once on the
// event: the domain event is emitted only while unacknowledged
// (event_emitted_at null), so a failed emission is retried by re-POSTing
// publish, or by the relay (package emission) when nobody retries, for example
// after a crash between the commit and the ack (ADR-009).
//
// **Organizer-scoped since TKT-251 — TKT-199 is closed.** The organizer comes
// from the verified assertion via organizerFor, never from the request, and the
// store's UPDATE carries `organizer_id = $2`. A cross-tenant caller gets
// ErrNotFound, indistinguishable from "no such slot": the store re-asserts
// ownership before classifying the no-op, because the classification is itself
// an information channel (see PublishPerformance in store/postgres.go).
// Pinned by TestPerformanceTransitionsAreScopedToTheOwningOrganizer — deleting
// the predicate makes the attacker's publish succeed and only that test fails.
func (s *Server) PublishPerformance(w http.ResponseWriter, r *http.Request, performanceId PerformanceId) {
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	p, needsEmit, err := s.lifecycle.PublishPerformance(r.Context(), organizerID, performanceId)
	if err != nil {
		s.writeStoreError(w, r, err)
		return
	}
	if !s.emitOwed(w, r, p, store.OwedEvents{Publication: needsEmit}, map[emission.Event]string{
		emission.Publication: "performance is published but the domain event was not emitted; retry publish",
	}) {
		return
	}
	writeJSON(w, http.StatusOK, performanceToAPI(p))
}

// ArchivePerformance is resource-idempotent and event-at-least-once. If the
// publication marker is still null, publication is emitted and marked before
// the archive event so the lifecycle cannot silently drop a domain event.
func (s *Server) ArchivePerformance(w http.ResponseWriter, r *http.Request, performanceId PerformanceId) {
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	p, publishNeedsEmit, archiveNeedsEmit, err := s.lifecycle.ArchivePerformance(r.Context(), organizerID, performanceId)
	if err != nil {
		s.writeStoreError(w, r, err)
		return
	}
	if !s.emitOwed(w, r, p, store.OwedEvents{Publication: publishNeedsEmit, Archive: archiveNeedsEmit}, map[emission.Event]string{
		emission.Publication: "performance is archived but its publication event was not emitted; retry archive",
		emission.Archive:     "performance is archived but the archive event was not emitted; retry archive",
	}) {
		return
	}
	writeJSON(w, http.StatusOK, performanceToAPI(p))
}

// emitOwed sends the events that p owes. When one was not sent, it answers 500 with the caller's text for that event and
// returns false. The transition is committed in each case: a retry or the relay sends the event.
func (s *Server) emitOwed(w http.ResponseWriter, r *http.Request, p store.Performance, owed store.OwedEvents, failed map[emission.Event]string) bool {
	event, err := s.emitter.Performance(r.Context(), p, owed)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, Error{Error: failed[event]})
		return false
	}
	return true
}

func (s *Server) PublishSeries(w http.ResponseWriter, r *http.Request, seriesId SeriesId) {
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	if performances, ok := s.transitionGroup(w, r, organizerID, seriesId, "series", s.lifecycle.PublishSeries, publishGroupFailures); ok {
		writeJSON(w, http.StatusOK, SeriesLifecycleResult{SeriesId: seriesId, Performances: performances})
	}
}

func (s *Server) ArchiveSeries(w http.ResponseWriter, r *http.Request, seriesId SeriesId) {
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	if performances, ok := s.transitionGroup(w, r, organizerID, seriesId, "series", s.lifecycle.ArchiveSeries, archiveGroupFailures); ok {
		writeJSON(w, http.StatusOK, SeriesLifecycleResult{SeriesId: seriesId, Performances: performances})
	}
}

func (s *Server) PublishFestival(w http.ResponseWriter, r *http.Request, festivalId FestivalId) {
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	if performances, ok := s.transitionGroup(w, r, organizerID, festivalId, "festival", s.lifecycle.PublishFestival, publishGroupFailures); ok {
		writeJSON(w, http.StatusOK, FestivalLifecycleResult{FestivalId: festivalId, Performances: performances})
	}
}

func (s *Server) ArchiveFestival(w http.ResponseWriter, r *http.Request, festivalId FestivalId) {
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	if performances, ok := s.transitionGroup(w, r, organizerID, festivalId, "festival", s.lifecycle.ArchiveFestival, archiveGroupFailures); ok {
		writeJSON(w, http.StatusOK, FestivalLifecycleResult{FestivalId: festivalId, Performances: performances})
	}
}

// The answers for a group whose member event was not sent. The kind of the group goes before each text.
var (
	publishGroupFailures = map[emission.Event]string{
		emission.Publication: " is published but a member event is still owed; retry publish",
	}
	archiveGroupFailures = map[emission.Event]string{
		emission.Publication: " is archived but a member publication event is still owed; retry archive",
		emission.Archive:     " is archived but a member archive event is still owed; retry archive",
	}
)

// transitionGroup moves every member of a series or a festival, and then sends the events that the members owe. It
// answers each failure itself and returns false. Each handler reads the organizer itself: the contract test finds the
// organizer-scoped handlers by that call.
func (s *Server) transitionGroup(w http.ResponseWriter, r *http.Request, organizerID, id uuid.UUID, kind string,
	transition func(ctx context.Context, organizerID, id uuid.UUID) ([]store.OwedPerformance, error), failed map[emission.Event]string) ([]Performance, bool) {
	items, err := transition(r.Context(), organizerID, id)
	var conflict *store.GroupTransitionConflict
	switch {
	case errors.As(err, &conflict):
		writeJSON(w, http.StatusConflict, SeriesTransitionConflict{Error: kind + " transition blocked", Reason: conflict.Reason, BlockingPerformanceId: &conflict.PerformanceID})
		return nil, false
	case errors.Is(err, store.ErrEmptySeries), errors.Is(err, store.ErrEmptyFestival):
		writeJSON(w, http.StatusConflict, SeriesTransitionConflict{Error: kind + " transition blocked", Reason: kind + " has no members"})
		return nil, false
	case err != nil:
		s.writeStoreError(w, r, err)
		return nil, false
	}
	performances := make([]Performance, 0, len(items))
	for _, item := range items {
		if event, err := s.emitter.Performance(r.Context(), item.Performance, item.Owed); err != nil {
			writeJSON(w, http.StatusInternalServerError, Error{Error: kind + failed[event]})
			return nil, false
		}
		performances = append(performances, performanceToAPI(item.Performance))
	}
	return performances, true
}

// CloseSlot sets the orthogonal closure attribute to closed and emits the
// closed event at least once while owed (deterministic id per closure_version,
// so retried or raced emissions de-duplicate). Any publication event still owed
// for this slot is emitted first, so a closure never overtakes the slot's
// publication. Resource-idempotent: closing an already-closed slot returns 200
// and only re-emits while an event is still owed.
func (s *Server) CloseSlot(w http.ResponseWriter, r *http.Request, performanceId PerformanceId) {
	var in SlotCloseRequest
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, Error{Error: "invalid body"})
		return
	}
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	p, publishNeedsEmit, closureNeedsEmit, err := s.lifecycle.CloseSlot(r.Context(), organizerID, performanceId, in.Reason)
	if err != nil {
		s.writeStoreError(w, r, err)
		return
	}
	s.emitClosure(w, r, p, publishNeedsEmit, closureNeedsEmit, "close")
}

// ReopenSlot mirrors CloseSlot for the reverse transition.
func (s *Server) ReopenSlot(w http.ResponseWriter, r *http.Request, performanceId PerformanceId) {
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	p, publishNeedsEmit, closureNeedsEmit, err := s.lifecycle.ReopenSlot(r.Context(), organizerID, performanceId)
	if err != nil {
		s.writeStoreError(w, r, err)
		return
	}
	s.emitClosure(w, r, p, publishNeedsEmit, closureNeedsEmit, "reopen")
}

// emitClosure sends any owed publication first and then the closure event, so a closure never overtakes the publication.
func (s *Server) emitClosure(w http.ResponseWriter, r *http.Request, p store.Performance, publishNeedsEmit, closureNeedsEmit bool, verb string) {
	if s.emitOwed(w, r, p, store.OwedEvents{Publication: publishNeedsEmit, Closure: closureNeedsEmit}, map[emission.Event]string{
		emission.Publication: "slot state changed but its publication event was not emitted; retry " + verb,
		emission.Closure:     "slot state changed but the closure event was not emitted; retry " + verb,
	}) {
		writeJSON(w, http.StatusOK, performanceToAPI(p))
	}
}

func (s *Server) CreateTicketType(w http.ResponseWriter, r *http.Request, params CreateTicketTypeParams) {
	var in TicketTypeCreate
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, Error{Error: "invalid body"})
		return
	}
	if err := validateLocalized("name", in.Name); err != nil {
		writeJSON(w, http.StatusBadRequest, Error{Error: err.Error()})
		return
	}
	organizerID, ok := s.organizerFor(w, r)
	if !ok {
		return
	}
	tt, err := s.authoring.CreateTicketType(r.Context(), store.TicketTypeInput{
		OrganizerID:    organizerID,
		PerformanceID:  in.PerformanceId,
		Name:           store.LocalizedText(in.Name),
		PriceAmount:    in.Price.Amount,
		Currency:       in.Price.Currency,
		IdempotencyKey: string(params.IdempotencyKey),
	})
	if err != nil {
		s.writeStoreError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, TicketType{
		Id: tt.ID, OrganizerId: tt.OrganizerID, PerformanceId: tt.PerformanceID,
		Name:      LocalizedString(tt.Name),
		Price:     Money{Amount: tt.PriceAmount, Currency: tt.Currency},
		CreatedAt: tt.CreatedAt,
	})
}
