//go:build smoke

package store

import (
	"context"
	"database/sql"
	"reflect"
	"testing"

	"github.com/google/uuid"
)

// seedSeatedSlot inserts a published seated performance bound to a NEW seat-map version
// with the given rule setting, and returns (performance id, bound map id, family id).
// A second version of the same family can be added with seedMapVersion.
func seedSeatedSlot(t *testing.T, ctx context.Context, db *sql.DB, rule bool) (uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	orgID, venueID, eventID, perfID, mapID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `WITH o AS (
		INSERT INTO organizers(id,name) VALUES($1,'orphan-wave') RETURNING id
	), v AS (
		INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',250 FROM o RETURNING id
	), e AS (
		INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o RETURNING id
	), m AS (
		INSERT INTO seat_maps(id,organizer_id,venue_id,name,version,status,orphan_prevention_enabled)
		SELECT $5,o.id,v.id,'stalls',1,'published',$6 FROM o,v RETURNING id
	)
	INSERT INTO performances(id,organizer_id,event_id,venue_id,kind,starts_at,timezone,
		re_entry_mode,requires_exit,status,published_at,seat_map_id)
	SELECT $4,o.id,e.id,v.id,'performance',TIMESTAMPTZ '2026-09-01T20:00:00Z','America/Toronto',
		'single',false,'published',now(),m.id
	FROM o,e,v,m`, orgID, venueID, eventID, perfID, mapID, rule); err != nil {
		t.Fatal(err)
	}
	return perfID, mapID, venueID
}

// TestHydratedFlagFollowsTheBoundVersionNotTheFamily is AC4 at the layer that decides it.
// A published seat-map version is immutable and a slot is bound to exactly one (ADR-029),
// so publishing a NEWER version of the same family with a different setting must not
// change what this slot emits. Joining the family's current version instead would look
// identical until the first edit, and then every emission would silently describe a
// version the slot is not bound to.
func TestHydratedFlagFollowsTheBoundVersionNotTheFamily(t *testing.T) {
	ctx, db, st := festivalSmokeStore(t)
	perfID, boundMapID, venueID := seedSeatedSlot(t, ctx, db, true)

	// v2 of the same family, in the same venue, rule OFF and published later.
	var orgID uuid.UUID
	if err := db.QueryRowContext(ctx, `SELECT organizer_id FROM seat_maps WHERE id=$1`, boundMapID).
		Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO seat_maps(id,organizer_id,venue_id,name,version,status,orphan_prevention_enabled)
		 VALUES($1,$2,$3,'stalls',2,'published',false)`,
		uuid.New(), orgID, venueID); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetPublishedPerformance(ctx, perfID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.OrphanPreventionEnabled || got.SeatMapID == nil || *got.SeatMapID != boundMapID {
		t.Fatalf("slot hydrated as %+v — it is bound to v1 (%s) and a later v2 must not change that", got, boundMapID)
	}
}

// The event of a publication is built from this read, so each mode of the re-entry policy must survive it.
func TestAPublishedSlotKeepsItsReEntryPolicy(t *testing.T) {
	ctx, db, st := festivalSmokeStore(t)
	three := int32(3)
	for _, want := range []ReEntryPolicy{
		{Mode: "single"},
		{Mode: "multi", RequiresExit: true},
		{Mode: "count_limited", MaxEntries: &three},
	} {
		perfID, _, _ := seedSeatedSlot(t, ctx, db, false)
		if _, err := db.ExecContext(ctx, `UPDATE performances SET re_entry_mode=$2, max_entries=$3, requires_exit=$4 WHERE id=$1`,
			perfID, want.Mode, want.MaxEntries, want.RequiresExit); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetPublishedPerformance(ctx, perfID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.ReEntry, want) || got.Capacity != 250 {
			t.Errorf("%s: policy = %+v with capacity %d, want %+v and 250", want.Mode, got.ReEntry, got.Capacity, want)
		}
	}
}
