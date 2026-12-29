//go:build smoke

package store

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// ADR-009, amendment of 2026-12-29. The relay sees each row that still owes an event after the grace period, and no other.
func TestListOwedPerformancesFindsEachKindOfOwedEvent(t *testing.T) {
	ctx, db, st := festivalSmokeStore(t)
	const grace = time.Minute
	type expected struct {
		name string
		owed OwedEvents
	}
	want := map[uuid.UUID]expected{}
	add := func(name, set string, owed *OwedEvents) uuid.UUID {
		t.Helper()
		_, _, _, id := seedFestivalDay(t, ctx, db, true)
		if _, err := db.ExecContext(ctx, `UPDATE performances SET `+set+` WHERE id=$1`, id); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if owed != nil {
			want[id] = expected{name, *owed}
		}
		return id
	}
	const (
		old, recent = `now()-interval '61 seconds'`, `now()-interval '50 seconds'`
		published   = `status='published',published_at=` + old
		sent        = `,event_emitted_at=now()`
		closed      = `,closure_status='closed',closed_at=now(),closure_version=1,closure_changed_at=`
		archived    = `status='archived',published_at=` + old + `,archived_at=`
	)
	add("draft", `status='draft'`, nil)
	// No code makes this row, but no constraint forbids it, and the relay would announce a draft to the public.
	add("draft with a publication date", `status='draft',published_at=`+old, nil)
	add("published and sent", published+sent, nil)
	add("just published", `status='published',published_at=`+recent, nil)
	add("just closed", published+sent+closed+recent, nil)
	add("just archived", archived+recent+sent, nil)
	add("closed and sent", published+sent+closed+old+`,closure_emitted_version=1`, nil)
	add("archived and sent", archived+old+sent+`,archive_emitted_at=now()`, nil)
	add("publication", published, &OwedEvents{Publication: true})
	add("closure", published+sent+closed+old, &OwedEvents{Closure: true})
	add("archive", archived+old+sent, &OwedEvents{Archive: true})
	add("publication and archive", archived+old, &OwedEvents{Publication: true, Archive: true})
	// Listed for its old publication, with the newer closure, so that the caller keeps their order.
	add("old publication, new closure", published+closed+recent, &OwedEvents{Publication: true, Closure: true})

	got := map[uuid.UUID]OwedEvents{}
	after, pages := uuid.Nil, 0
	for {
		rows, err := st.ListOwedPerformances(ctx, grace, after, 2)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 0 {
			break
		}
		pages++
		for _, row := range rows {
			if _, twice := got[row.Performance.ID]; twice {
				t.Errorf("%s listed twice", row.Performance.ID)
			}
			got[row.Performance.ID], after = row.Owed, row.Performance.ID
			if row.Performance.OrganizerID == uuid.Nil || row.Performance.Capacity == 0 || row.Performance.PublishedAt == nil {
				t.Errorf("row is not complete: %+v", row.Performance)
			}
		}
	}
	if pages != 3 {
		t.Errorf("%d pages of 2, want 3", pages)
	}
	for id, w := range want {
		if owed, ok := got[id]; !ok || owed != w.owed {
			t.Errorf("%s: listed=%v owed=%+v, want %+v", w.name, ok, owed, w.owed)
		}
		delete(got, id)
	}
	if len(got) != 0 {
		t.Errorf("%d row(s) listed that owe nothing old: %v", len(got), got)
	}

	// The markers of the emitter end each debt.
	for id, w := range want {
		if err := st.MarkPerformanceEventEmitted(ctx, id); err != nil {
			t.Fatal(err)
		}
		if w.owed.Closure {
			if err := st.MarkClosureEmitted(ctx, id, 1); err != nil {
				t.Fatal(err)
			}
		}
		if w.owed.Archive {
			if err := st.MarkPerformanceArchiveEmitted(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	if rows, err := st.ListOwedPerformances(ctx, 0, uuid.Nil, 100); err != nil || len(rows) != 3 {
		t.Errorf("after the markers: %d row(s) err=%v, want only the three recent ones, which this test did not mark", len(rows), err)
	}
}

func TestListOwedSeatMapsFindsAnUnsentPublication(t *testing.T) {
	ctx, db, st := festivalSmokeStore(t)
	org, venue := uuid.New(), uuid.New()
	if _, err := db.ExecContext(ctx, `WITH o AS (INSERT INTO organizers(id,name) VALUES($1,'o') RETURNING id) INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',10 FROM o`, org, venue); err != nil {
		t.Fatal(err)
	}
	add := func(set string) uuid.UUID {
		t.Helper()
		m, err := st.CreateSeatMap(ctx, SeatMapInput{OrganizerID: org, VenueID: venue, Name: uuid.NewString()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.ExecContext(ctx, `UPDATE seat_maps SET `+set+` WHERE id=$1`, m.ID); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	add(`status='draft'`)
	add(`status='published',published_at=now()-interval '50 seconds'`)
	add(`status='published',published_at=now()-interval '61 seconds',event_emitted_at=now()`)
	owed := add(`status='published',published_at=now()-interval '61 seconds'`)
	rows, err := st.ListOwedSeatMaps(ctx, time.Minute, uuid.Nil, 100)
	if err != nil || len(rows) != 1 || rows[0].ID != owed || rows[0].PublishedAt == nil || rows[0].OrganizerID != org || rows[0].VenueID != venue {
		t.Fatalf("owed seat maps = %+v err=%v, want %s", rows, err, owed)
	}
	if rows, err = st.ListOwedSeatMaps(ctx, time.Minute, owed, 100); err != nil || len(rows) != 0 {
		t.Errorf("after the last id: %+v err=%v", rows, err)
	}
	if err = st.MarkSeatMapEventEmitted(ctx, owed); err != nil {
		t.Fatal(err)
	}
	if rows, err = st.ListOwedSeatMaps(ctx, time.Minute, uuid.Nil, 100); err != nil || len(rows) != 0 {
		t.Errorf("after the marker: %+v err=%v", rows, err)
	}
}
