//go:build smoke

package store

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

// Rollback targets, named rather than counted. These tests assert that a
// specific migration's Down guard refuses to discard data, which means naming
// the version to roll back *to* — a bare provider.Down() pops whatever happens
// to be on top, so every new migration shifted these assertions onto the wrong
// one (TKT-60's 0007 index is what surfaced it: the guards silently started
// testing the migration below their target).
const (
	versionBeforeTypedSlot          = 3  // roll 0004_typed_slot down
	versionBeforeSeries             = 4  // roll 0005_series_seasons down
	versionBeforeFestivals          = 5  // roll 0006_festivals down
	versionBeforeArchived           = 2  // roll 0003_archived_performance_lifecycle down
	versionBeforeSeatMaps           = 8  // roll 0009_seat_maps down
	versionBeforeSeatedPerformances = 9  // roll 0010_publish_seat_maps down
	versionBeforeStaffAccounts      = 14 // roll 0015_staff_accounts down (TKT-190)
	versionBeforeFeeRules           = 15 // roll 0016_fee_rules down (TKT-214)
	versionBeforeChannels           = 17 // roll 0018_channels down (TKT-235)
	versionBeforePriceRuleChannel   = 18 // roll 0019_price_rule_channels down (TKT-237)
	versionBeforeMoneyBounds        = 20 // roll 0021_ticket_type_money_bounds down (TKT-154)
	versionBeforeSeatIdentityLength = 21 // roll 0022_seat_identity_length down
	versionBeforeSeatMapPinLengths  = 22 // roll 0023_seat_map_pin_lengths down
	versionBeforeChannelRevision    = 24 // roll 0025_channel_revision down (TKT-325)
)

// migrationSubtestBudget limits one subtest of the rollback-guard test: its
// schema, its migrations and its queries. newDB starts one budget for each
// subtest, so a slow subtest cannot use up the time of later ones (TKT-677).
const migrationSubtestBudget = 60 * time.Second

func TestArchivedLifecycleMigrationRollbackGuard(t *testing.T) {
	dsn := os.Getenv("CATALOG_MIGRATION_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("CATALOG_MIGRATION_TEST_DATABASE_URL is not set")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	migrations, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}

	newDB := func(t *testing.T) (context.Context, *sql.DB, *goose.Provider) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), migrationSubtestBudget)
		t.Cleanup(func() {
			// A refusal check accepts any error, the deadline included, so a
			// subtest that used up its budget fails here.
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Errorf("subtest used up its %s budget", migrationSubtestBudget)
			}
			cancel()
		})
		schema := "catalog_migration_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
		if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
		db, err := sql.Open("pgx", dsn+"?search_path="+schema)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations)
		if err != nil {
			t.Fatal(err)
		}
		return ctx, db, provider
	}

	t.Run("rollback succeeds without archived rows", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		// Name the target: a bare Down() pops whichever migration happens to be
		// newest, so this case silently stopped exercising 0003 the moment 0007
		// was added — it was passing on an index drop. Roll all the way past
		// 0003 and assert its columns are gone, so "0003 rolls back cleanly"
		// is actually what fails when it doesn't.
		if _, err := provider.DownTo(ctx, versionBeforeArchived); err != nil {
			t.Fatalf("down to before 0003: %v", err)
		}
		var archivedCols int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='performances'
			AND column_name IN ('archived_at','archive_emitted_at')`).Scan(&archivedCols); err != nil {
			t.Fatal(err)
		}
		if archivedCols != 0 {
			t.Fatalf("0003 down left %d archived-lifecycle column(s) behind", archivedCols)
		}
	})

	t.Run("festival migration installs capacity-group integrity constraints and index", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		var festivalTable, groupIndex, groupFK, groupKind, festivalTenantKey bool
		if err := db.QueryRowContext(ctx, `SELECT
			to_regclass(current_schema() || '.festivals') IS NOT NULL,
			to_regclass(current_schema() || '.performances_capacity_group_idx') IS NOT NULL,
			EXISTS (SELECT 1 FROM information_schema.table_constraints
			 WHERE constraint_schema=current_schema() AND table_name='performances'
			 AND constraint_name='performances_capacity_group_fk' AND constraint_type='FOREIGN KEY'),
			EXISTS (SELECT 1 FROM information_schema.table_constraints
			 WHERE constraint_schema=current_schema() AND table_name='performances'
			 AND constraint_name='performances_capacity_group_kind' AND constraint_type='CHECK'),
			EXISTS (SELECT 1 FROM information_schema.table_constraints
			 WHERE constraint_schema=current_schema() AND table_name='festivals'
			 AND constraint_name='festivals_id_organizer_unique' AND constraint_type='UNIQUE')`).
			Scan(&festivalTable, &groupIndex, &groupFK, &groupKind, &festivalTenantKey); err != nil {
			t.Fatal(err)
		}
		if !festivalTable || !groupIndex || !groupFK || !groupKind || !festivalTenantKey {
			t.Fatalf("festival migration: table=%v index=%v fk=%v kind_check=%v tenant_key=%v",
				festivalTable, groupIndex, groupFK, groupKind, festivalTenantKey)
		}
	})

	t.Run("festival rollback guard preserves schema", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID, eventID, festivalID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',10 FROM o RETURNING id
		), e AS (
			INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o RETURNING id
		), f AS (
			INSERT INTO festivals(id,organizer_id,name,shared_capacity)
			SELECT $4,id,'{"en":"f","fr":"f"}',10 FROM o RETURNING id
		)
		INSERT INTO performances(organizer_id,event_id,venue_id,kind,operating_date,opens_at,closes_at,timezone,capacity_group_id)
		SELECT $1,e.id,v.id,'festival_day',DATE '2026-07-04','10:00','18:00','UTC',f.id FROM e,v,f`,
			organizerID, venueID, eventID, festivalID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeFestivals); err == nil {
			t.Fatal("0006 down unexpectedly accepted festival data")
		}
		var festivalTable, groupIndex, groupFK, groupKind bool
		if err := db.QueryRowContext(ctx, `SELECT
			to_regclass(current_schema() || '.festivals') IS NOT NULL,
			to_regclass(current_schema() || '.performances_capacity_group_idx') IS NOT NULL,
			EXISTS (SELECT 1 FROM information_schema.table_constraints
			 WHERE constraint_schema=current_schema() AND table_name='performances'
			 AND constraint_name='performances_capacity_group_fk'),
			EXISTS (SELECT 1 FROM information_schema.table_constraints
			 WHERE constraint_schema=current_schema() AND table_name='performances'
			 AND constraint_name='performances_capacity_group_kind')`).
			Scan(&festivalTable, &groupIndex, &groupFK, &groupKind); err != nil {
			t.Fatal(err)
		}
		if !festivalTable || !groupIndex || !groupFK || !groupKind {
			t.Fatalf("failed 0006 down partially dropped festival schema: table=%v index=%v fk=%v kind_check=%v",
				festivalTable, groupIndex, groupFK, groupKind)
		}
	})

	t.Run("festival membership requires matching organizer", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		festivalOrganizerID, memberOrganizerID := uuid.New(), uuid.New()
		venueID, eventID, festivalID := uuid.New(), uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'festival'),($2,'member') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity)
			SELECT $3,id,'v',10 FROM o WHERE id=$2 RETURNING id
		), e AS (
			INSERT INTO events(id,organizer_id,name)
			SELECT $4,id,'{"en":"e","fr":"e"}' FROM o WHERE id=$2 RETURNING id
		)
		INSERT INTO festivals(id,organizer_id,name,shared_capacity)
		SELECT $5,id,'{"en":"f","fr":"f"}',10 FROM o WHERE id=$1`,
			festivalOrganizerID, memberOrganizerID, venueID, eventID, festivalID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO performances
			(organizer_id,event_id,venue_id,kind,operating_date,opens_at,closes_at,timezone,capacity_group_id)
			VALUES($1,$2,$3,'festival_day',DATE '2026-07-04','10:00','18:00','UTC',$4)`,
			memberOrganizerID, eventID, venueID, festivalID); err == nil {
			t.Fatal("capacity-group foreign key accepted a member from another organizer")
		}
	})

	t.Run("only festival days may carry a capacity group", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID, eventID, festivalID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',10 FROM o RETURNING id
		), e AS (
			INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o RETURNING id
		)
		INSERT INTO festivals(id,organizer_id,name,shared_capacity)
		SELECT $4,id,'{"en":"f","fr":"f"}',10 FROM o`, organizerID, venueID, eventID, festivalID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO performances
			(organizer_id,event_id,venue_id,starts_at,timezone,capacity_group_id)
			VALUES($1,$2,$3,now(),'UTC',$4)`, organizerID, eventID, venueID, festivalID); err == nil {
			t.Fatal("capacity-group CHECK accepted a non-festival-day performance")
		}
	})

	t.Run("series and season rollback guard preserves schema", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, eventID := uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		)
		INSERT INTO events(id,organizer_id,name) SELECT $2,id,'{"en":"e","fr":"e"}' FROM o`, organizerID, eventID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO series(organizer_id,event_id,name) VALUES($1,$2,'{"en":"run","fr":"série"}')`, organizerID, eventID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeSeries); err == nil {
			t.Fatal("0005 down unexpectedly accepted series data")
		}
		var allTablesPresent bool
		if err := db.QueryRowContext(ctx, `SELECT count(*)=5 FROM information_schema.tables
			WHERE table_schema=current_schema() AND table_name IN ('series','series_performances','seasons','season_series','season_events')`).Scan(&allTablesPresent); err != nil {
			t.Fatal(err)
		}
		if !allTablesPresent {
			t.Fatal("failed 0005 down partially dropped grouping tables")
		}
	})

	t.Run("existing performance backfills to kind performance", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID, eventID := uuid.New(), uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',10 FROM o RETURNING id
		), e AS (
			INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o RETURNING id
		)
		INSERT INTO performances(organizer_id,event_id,venue_id,starts_at,timezone,status)
		SELECT $1,e.id,v.id,now(),'UTC','published' FROM e,v`, organizerID, venueID, eventID); err != nil {
			t.Fatal(err)
		}
		var kind, reMode, closure string
		if err := db.QueryRowContext(ctx,
			`SELECT kind, re_entry_mode, closure_status FROM performances`).Scan(&kind, &reMode, &closure); err != nil {
			t.Fatal(err)
		}
		if kind != "performance" || reMode != "single" || closure != "open" {
			t.Fatalf("backfill defaults wrong: kind=%q re=%q closure=%q", kind, reMode, closure)
		}
	})

	t.Run("typed-slot CHECK constraints reject invalid rows", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID, eventID := uuid.New(), uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',10 FROM o RETURNING id
		)
		INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o`,
			organizerID, venueID, eventID); err != nil {
			t.Fatal(err)
		}
		ins := func(cols, vals string) error {
			_, err := db.ExecContext(ctx, `INSERT INTO performances
				(organizer_id,event_id,venue_id,timezone`+cols+`)
				VALUES ($1,$2,$3,'UTC'`+vals+`)`, organizerID, eventID, venueID)
			return err
		}
		bad := map[string][2]string{
			"performance carrying an operating window": {",kind,operating_date,opens_at,closes_at,starts_at", ",'performance',DATE '2026-07-04','10:00','18:00',now()"},
			"day kind carrying starts_at":              {",kind,operating_date,opens_at,closes_at,starts_at", ",'operating_day',DATE '2026-07-04','10:00','18:00',now()"},
			"count_limited without max_entries":        {",starts_at,re_entry_mode", ",now(),'count_limited'"},
			"max_entries on single mode":               {",starts_at,re_entry_mode,max_entries", ",now(),'single',5"},
			"open closure carrying closed_at":          {",starts_at,closure_status,closed_at", ",now(),'open',now()"},
		}
		for name, cv := range bad {
			if err := ins(cv[0], cv[1]); err == nil {
				t.Fatalf("CHECK should have rejected: %s", name)
			}
		}
	})

	t.Run("rollback refuses performance rows carrying typed-slot state", func(t *testing.T) {
		// Each case is an otherwise-baseline performance made non-pristine by
		// TKT-51 state that 0003's schema cannot hold; the down must refuse it
		// rather than silently drop the state.
		cases := []struct{ name, cols, vals string }{
			{"closed", ",closure_status,closed_at,closure_version,closure_changed_at", ",'closed',now(),1,now()"},
			{"non-default re-entry", ",re_entry_mode,requires_exit", ",'multi',true"},
			{"closure history after reopen", ",closure_version,closure_emitted_version", ",2,2"},
			{"capacity group", ",capacity_group_id", ",gen_random_uuid()"},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				ctx, db, provider := newDB(t)
				if _, err := provider.Up(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := provider.DownTo(ctx, versionBeforeSeries+1); err != nil { // down to 0005 applied
					t.Fatalf("down to 0005: %v", err)
				}
				organizerID, venueID, eventID := uuid.New(), uuid.New(), uuid.New()
				if _, err := db.ExecContext(ctx, `WITH o AS (
					INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
				), v AS (
					INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',10 FROM o RETURNING id
				), e AS (
					INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o RETURNING id
				)
				INSERT INTO performances(organizer_id,event_id,venue_id,timezone,starts_at`+c.cols+`)
				SELECT $1,e.id,v.id,'UTC',now()`+c.vals+` FROM e,v`, organizerID, venueID, eventID); err != nil {
					t.Fatal(err)
				}
				if _, err := provider.DownTo(ctx, versionBeforeTypedSlot); err == nil {
					t.Fatalf("down unexpectedly accepted a performance carrying %s state", c.name)
				}
				var kindCol bool
				if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
					WHERE table_schema=current_schema() AND table_name='performances' AND column_name='kind')`).Scan(&kindCol); err != nil {
					t.Fatal(err)
				}
				if !kindCol {
					t.Fatal("failed down partially dropped the typed-slot columns")
				}
			})
		}
	})

	t.Run("rollback refuses non-performance slots without partial DDL", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeSeries+1); err != nil { // down to 0005 applied
			t.Fatalf("down to 0005: %v", err)
		}
		organizerID, venueID, eventID := uuid.New(), uuid.New(), uuid.New()
		// an operating_day slot: no starts_at, carries the operating window.
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',10 FROM o RETURNING id
		), e AS (
			INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o RETURNING id
		)
		INSERT INTO performances(organizer_id,event_id,venue_id,kind,operating_date,opens_at,closes_at,timezone,status)
		SELECT $1,e.id,v.id,'operating_day',DATE '2026-07-04','10:00','18:00','America/Toronto','published' FROM e,v`,
			organizerID, venueID, eventID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeTypedSlot); err == nil {
			t.Fatal("down unexpectedly accepted a non-performance slot")
		}
		var kindCol bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='performances' AND column_name='kind')`).Scan(&kindCol); err != nil {
			t.Fatal(err)
		}
		if !kindCol {
			t.Fatal("failed down partially dropped the typed-slot columns")
		}
	})

	t.Run("0010 down refuses a seated performance", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID, eventID, mapID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		// A GA venue that also carries a (published) seat map, then a performance
		// seated against it — the exact coexistence TKT-103 introduces.
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',100 FROM o RETURNING id
		), e AS (
			INSERT INTO events(id,organizer_id,name) SELECT $3,id,'{"en":"e","fr":"e"}' FROM o RETURNING id
		), m AS (
			INSERT INTO seat_maps(id,organizer_id,venue_id,name,status,published_at)
			SELECT $4,o.id,v.id,'main','published',now() FROM o,v RETURNING id
		)
		INSERT INTO performances(organizer_id,event_id,venue_id,starts_at,timezone,status,seat_map_id)
		SELECT $1,e.id,v.id,now(),'UTC','published',m.id FROM e,v,m`,
			organizerID, venueID, eventID, mapID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeSeatedPerformances); err == nil {
			t.Fatal("0010 down unexpectedly accepted a seated performance")
		}
		var seatMapCol, publishedAtCol bool
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='performances' AND column_name='seat_map_id'),
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='seat_maps' AND column_name='published_at')`).
			Scan(&seatMapCol, &publishedAtCol); err != nil {
			t.Fatal(err)
		}
		if !seatMapCol || !publishedAtCol {
			t.Fatalf("failed 0010 down partially dropped seated columns: seat_map_id=%v published_at=%v", seatMapCol, publishedAtCol)
		}
	})

	t.Run("0010 composite FK rejects a cross-tenant seated reference via direct SQL", func(t *testing.T) {
		// ai-review L1: tenancy is enforced at the DATABASE, not only in the store
		// query. A direct INSERT wiring a performance to a seat map of another
		// organizer or another venue must be UNREPRESENTABLE — the composite FK
		// (seat_map_id, organizer_id, venue_id) -> seat_maps(id, organizer_id,
		// venue_id) makes it fail, exactly as the festival capacity-group FK does.
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		orgA, orgB := uuid.New(), uuid.New()
		venueA, venueB, eventA, mapA := uuid.New(), uuid.New(), uuid.New(), uuid.New()
		// orgA owns venueA + eventA + a map on venueA; orgB owns venueB.
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'a'),($2,'b') RETURNING id
		), va AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $3,id,'va',100 FROM o WHERE id=$1 RETURNING id
		), vb AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $4,id,'vb',100 FROM o WHERE id=$2 RETURNING id
		), e AS (
			INSERT INTO events(id,organizer_id,name) SELECT $5,id,'{"en":"e","fr":"e"}' FROM o WHERE id=$1 RETURNING id
		)
		INSERT INTO seat_maps(id,organizer_id,venue_id,name,status,published_at)
		SELECT $6,id,$3,'m','published',now() FROM o WHERE id=$1`,
			orgA, orgB, venueA, venueB, eventA, mapA); err != nil {
			t.Fatal(err)
		}
		// Wrong organizer: orgB referencing orgA's map -> composite FK violation.
		if _, err := db.ExecContext(ctx, `INSERT INTO performances
			(organizer_id,event_id,venue_id,starts_at,timezone,seat_map_id)
			VALUES($1,$2,$3,now(),'UTC',$4)`, orgB, eventA, venueB, mapA); err == nil {
			t.Fatal("composite FK accepted a cross-organizer seated reference")
		}
		// Wrong venue: orgA's performance in a DIFFERENT venue than the map's venue.
		if _, err := db.ExecContext(ctx, `INSERT INTO performances
			(organizer_id,event_id,venue_id,starts_at,timezone,seat_map_id)
			VALUES($1,$2,$3,now(),'UTC',$4)`, orgA, eventA, venueB, mapA); err == nil {
			t.Fatal("composite FK accepted a cross-venue seated reference")
		}
		// The correct wiring (same organizer + same venue) is accepted.
		if _, err := db.ExecContext(ctx, `INSERT INTO performances
			(organizer_id,event_id,venue_id,starts_at,timezone,seat_map_id)
			VALUES($1,$2,$3,now(),'UTC',$4)`, orgA, eventA, venueA, mapA); err != nil {
			t.Fatalf("composite FK rejected a valid same-tenant seated reference: %v", err)
		}
	})

	t.Run("0010 down refuses a published seat map", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID, mapID := uuid.New(), uuid.New(), uuid.New()
		// A published map with no seated performance still blocks 0010's down. This
		// matters for a PARTIAL rollback that stops above 0009 (DownTo(9), as here):
		// 0009's own guard would also refuse a full rollback-to-zero (it blocks when
		// *any* seat map exists), but only 0010's guard protects the intermediate
		// state where the schema still has the publish columns and a publication
		// must not be silently discarded.
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'m') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'v',100 FROM o RETURNING id
		)
		INSERT INTO seat_maps(id,organizer_id,venue_id,name,status,published_at)
		SELECT $3,o.id,v.id,'main','published',now() FROM o,v`,
			organizerID, venueID, mapID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeSeatedPerformances); err == nil {
			t.Fatal("0010 down unexpectedly accepted a published seat map")
		}
	})

	t.Run("rollback refuses archived rows without partial DDL", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID, eventID := uuid.New(), uuid.New(), uuid.New()
		_, err := db.ExecContext(ctx, `WITH inserted_organizer AS (
			INSERT INTO organizers(id,name) VALUES($1,'migration test') RETURNING id
		), inserted_venue AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity)
			SELECT $2,id,'venue',1 FROM inserted_organizer RETURNING id
		), inserted_event AS (
			INSERT INTO events(id,organizer_id,name)
			SELECT $3,id,'{"en":"event","fr":"event"}' FROM inserted_organizer RETURNING id
		)
		INSERT INTO performances(organizer_id,event_id,venue_id,starts_at,timezone,status,archived_at)
		SELECT $1,inserted_event.id,inserted_venue.id,now(),'UTC','archived',now()
		FROM inserted_event, inserted_venue`, organizerID, venueID, eventID)
		if err != nil {
			t.Fatal(err)
		}
		// Everything above 0003 has no data that its guard objects to (no grouping
		// rows; the row is kind 'performance' with starts_at set), so those roll
		// back cleanly. The archived-row guard being asserted lives in 0003.
		if _, err := provider.DownTo(ctx, versionBeforeArchived+1); err != nil {
			t.Fatalf("down to 0003 applied should succeed: %v", err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeArchived); err == nil {
			t.Fatal("0003 down unexpectedly accepted archived row")
		}
		var archivedAt, archiveEmittedAt bool
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='performances' AND column_name='archived_at'),
			EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='performances' AND column_name='archive_emitted_at')`).Scan(&archivedAt, &archiveEmittedAt); err != nil {
			t.Fatal(err)
		}
		if !archivedAt || !archiveEmittedAt {
			t.Fatal("failed down partially dropped archived lifecycle columns")
		}
	})

	// TKT-214. The first version of this assertion executed a DO block COPIED
	// from 0016 rather than running the migration, so deleting the guard — or
	// the whole Down body — from 0016_fee_rules.sql would not have failed it:
	// the test's private copy would still have raised. Caught at ai-review. A
	// rollback guard can only be proved by rolling back.
	t.Run("0016 down refuses to discard fee rules", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID := uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'fees') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'hall',10 FROM o RETURNING id
		)
		INSERT INTO fee_rules(organizer_id,scope_level,scope_id,fee_code,basis,amount,currency,incidence)
		SELECT $1,'venue',v.id,'service','per_ticket_fixed',300,'EUR','passed_on' FROM v`,
			organizerID, venueID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeFeeRules); err == nil {
			t.Fatal("0016 down unexpectedly discarded fee-rule data")
		}
		// A refused Down must leave the schema INTACT, not half-dropped: the
		// index and the table both survive, and the row with them.
		var table, index bool
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT
			to_regclass(current_schema() || '.fee_rules') IS NOT NULL,
			to_regclass(current_schema() || '.fee_rules_scope') IS NOT NULL,
			(SELECT count(*) FROM fee_rules)`).Scan(&table, &index, &rows); err != nil {
			t.Fatal(err)
		}
		if !table || !index || rows != 1 {
			t.Fatalf("failed 0016 down partially dropped fee schema: table=%v index=%v rows=%d",
				table, index, rows)
		}
	})

	// The other half, and the one that makes the guard a guard rather than a
	// wall: with no fee rows the rollback SUCCEEDS and removes the table.
	// Without this, an unconditional `RAISE` would pass the test above.
	t.Run("0016 down succeeds with no fee rules", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeFeeRules); err != nil {
			t.Fatalf("0016 down with no data should succeed: %v", err)
		}
		var table bool
		if err := db.QueryRowContext(ctx,
			`SELECT to_regclass(current_schema() || '.fee_rules') IS NOT NULL`).Scan(&table); err != nil {
			t.Fatal(err)
		}
		if table {
			t.Fatal("0016 down left fee_rules behind")
		}
	})

	// TKT-235. Same guard, same two halves, for the channel registry. Written
	// by rolling back rather than by re-executing a copy of 0018's DO block —
	// the mistake ai-review caught on 0016, where the test's private copy would
	// have raised even with the guard deleted from the migration.
	t.Run("0018 down refuses to discard channels", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(name) VALUES('channels') RETURNING id
		)
		INSERT INTO channels(organizer_id,code,display_name,kind)
		SELECT id,'pos','Box office','pos' FROM o`); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeChannels); err == nil {
			t.Fatal("0018 down unexpectedly discarded channel registry data")
		}
		var table, index bool
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT
			to_regclass(current_schema() || '.channels') IS NOT NULL,
			to_regclass(current_schema() || '.channels_enabled_by_organizer') IS NOT NULL,
			(SELECT count(*) FROM channels)`).Scan(&table, &index, &rows); err != nil {
			t.Fatal(err)
		}
		if !table || !index || rows != 1 {
			t.Fatalf("failed 0018 down partially dropped the registry: table=%v index=%v rows=%d",
				table, index, rows)
		}
	})

	// TKT-237. A NULLABLE column added to a populated table, which is the shape
	// where a guard most easily goes vacuous in REVERSE: legacy price rules are
	// expected and all carry NULL, so a row-count guard would refuse every
	// rollback including the safe ones. 0019 keys its refusal on a NON-NULL
	// channel_code, and these two subtests are what prove that — the first needs
	// a channelled row to be refused, the second needs plain legacy rows to pass.
	t.Run("0019 down refuses to discard per-channel price rules", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID := uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'chan-prices') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'hall',10 FROM o RETURNING id
		)
		INSERT INTO price_rules(organizer_id,scope_level,scope_id,action_kind,amount,currency,channel_code)
		SELECT $1,'venue',v.id,'absolute',2500,'EUR','reseller' FROM v`,
			organizerID, venueID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforePriceRuleChannel); err == nil {
			t.Fatal("0019 down unexpectedly discarded per-channel price-rule data")
		}
		// A refused Down leaves the column AND the row intact, not half-dropped.
		var hasColumn bool
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM information_schema.columns
			       WHERE table_schema=current_schema() AND table_name='price_rules' AND column_name='channel_code'),
			(SELECT count(*) FROM price_rules WHERE channel_code IS NOT NULL)`).Scan(&hasColumn, &rows); err != nil {
			t.Fatal(err)
		}
		if !hasColumn || rows != 1 {
			t.Fatalf("failed 0019 down partially dropped the channel column: column=%v channelled_rows=%d", hasColumn, rows)
		}
	})

	// The half that makes it a guard rather than a wall — AND the half that
	// catches a row-count guard. These legacy rules carry NULL channel_code,
	// exactly like every row that existed before 0019, so a guard counting rows
	// rather than non-NULL values would refuse this rollback and fail here.
	t.Run("0019 down succeeds over legacy channel-less price rules", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		organizerID, venueID := uuid.New(), uuid.New()
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(id,name) VALUES($1,'legacy-prices') RETURNING id
		), v AS (
			INSERT INTO venues(id,organizer_id,name,ga_capacity) SELECT $2,id,'hall',10 FROM o RETURNING id
		)
		INSERT INTO price_rules(organizer_id,scope_level,scope_id,action_kind,amount,currency)
		SELECT $1,'venue',v.id,'absolute',2500,'EUR' FROM v`,
			organizerID, venueID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforePriceRuleChannel); err != nil {
			t.Fatalf("0019 down over legacy channel-less rules should succeed: %v", err)
		}
		var hasColumn bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='price_rules' AND column_name='channel_code')`).Scan(&hasColumn); err != nil {
			t.Fatal(err)
		}
		if hasColumn {
			t.Fatal("0019 down left price_rules.channel_code behind")
		}
	})

	// The half that makes it a guard rather than a wall.
	t.Run("0018 down succeeds with no channels", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeChannels); err != nil {
			t.Fatalf("0018 down with no data should succeed: %v", err)
		}
		var table bool
		if err := db.QueryRowContext(ctx,
			`SELECT to_regclass(current_schema() || '.channels') IS NOT NULL`).Scan(&table); err != nil {
			t.Fatal(err)
		}
		if table {
			t.Fatal("0018 down left channels behind")
		}
	})
	// TKT-154. The two CHECKs are what stops a row the contract-declared price
	// read would 500 on, so "0021 rolls back cleanly" has to mean those two
	// constraints specifically, named, and not whichever constraint happens to
	// exist on the table.
	//
	// The BEFORE assertion is positive and exact -- count == 2, not "> 0" and
	// not merely "gone afterwards". A name that never matches (a typo, a
	// schema-qualified lookup that misses the isolated test schema) returns
	// zero rows in BOTH halves, and a present-then-absent shape would read as
	// proof while proving nothing.
	t.Run("money-bounds migration installs both ticket_types CHECKs and rolls them back", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		countBounds := func() int {
			t.Helper()
			var n int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
				WHERE conrelid = (current_schema() || '.ticket_types')::regclass
				AND conname IN ('ticket_types_price_amount_max','ticket_types_currency_format')`).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if got := countBounds(); got != 2 {
			t.Fatalf("0021 up installed %d of the 2 named money-bound CHECKs — "+
				"if this is 0, the constraint names in this test do not match the migration", got)
		}
		if _, err := provider.DownTo(ctx, versionBeforeMoneyBounds); err != nil {
			t.Fatalf("down to before 0021: %v", err)
		}
		if got := countBounds(); got != 0 {
			t.Fatalf("0021 down left %d money-bound CHECK(s) behind", got)
		}
	})

	t.Run("seat-identity migration refuses legacy overflow and installs the bound", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.UpTo(ctx, versionBeforeSeatIdentityLength); err != nil {
			t.Fatal(err)
		}
		var mapID, sectionID, rowID uuid.UUID
		if err := db.QueryRowContext(ctx, `
			INSERT INTO seat_maps(organizer_id,venue_id,name)
			VALUES($1,$2,'legacy identity') RETURNING id`, seatMapOrg, seatMapVenue).Scan(&mapID); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `
			INSERT INTO seat_map_sections(organizer_id,seat_map_id,name,position)
			VALUES($1,$2,'S',1) RETURNING id`, seatMapOrg, mapID).Scan(&sectionID); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `
			INSERT INTO seat_map_rows(organizer_id,seat_map_id,section_id,label,position)
			VALUES($1,$2,$3,'R',1) RETURNING id`, seatMapOrg, mapID, sectionID).Scan(&rowID); err != nil {
			t.Fatal(err)
		}
		longIdentity := strings.Repeat("S", 197) + "/R/1"
		var seatID uuid.UUID
		if err := db.QueryRowContext(ctx, `
			INSERT INTO seat_map_seats(organizer_id,seat_map_id,row_id,seat_identity,label,position)
			VALUES($1,$2,$3,$4,'1',1) RETURNING id`, seatMapOrg, mapID, rowID, longIdentity).Scan(&seatID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Up(ctx); err == nil || !strings.Contains(err.Error(), "existing identity is longer than 200 characters") {
			t.Fatalf("0022 with legacy overflow error = %v", err)
		}
		var preserved bool
		if err := db.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM seat_map_seats WHERE id=$1)`, seatID).Scan(&preserved); err != nil {
			t.Fatal(err)
		}
		if !preserved {
			t.Fatal("failed migration changed the legacy seat")
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM seat_map_seats WHERE id=$1`, seatID); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Up(ctx); err != nil {
			t.Fatalf("0022 after removing legacy overflow: %v", err)
		}
		var constraints int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
			WHERE conrelid=(current_schema() || '.seat_map_seats')::regclass
			AND conname='seat_map_seats_identity_length'`).Scan(&constraints); err != nil {
			t.Fatal(err)
		}
		if constraints != 1 {
			t.Fatalf("0022 installed %d named seat-identity constraints, want 1", constraints)
		}
		if _, err := db.ExecContext(ctx, `
			INSERT INTO seat_map_seats(organizer_id,seat_map_id,row_id,seat_identity,label,position)
			VALUES($1,$2,$3,$4,'1',1)`, seatMapOrg, mapID, rowID, longIdentity); err == nil {
			t.Fatal("database accepted a 201-character seat identity")
		}
		if _, err := provider.DownTo(ctx, versionBeforeSeatIdentityLength); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
			WHERE conrelid=(current_schema() || '.seat_map_seats')::regclass
			AND conname='seat_map_seats_identity_length'`).Scan(&constraints); err != nil {
			t.Fatal(err)
		}
		if constraints != 0 {
			t.Fatalf("0022 down left %d seat-identity constraints", constraints)
		}
	})

	t.Run("seat-map-pins length migration refuses legacy overflow and installs the bounds", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.UpTo(ctx, versionBeforeSeatMapPinLengths); err != nil {
			t.Fatal(err)
		}
		var mapID uuid.UUID
		if err := db.QueryRowContext(ctx, `
			INSERT INTO seat_maps(organizer_id,venue_id,name)
			VALUES($1,$2,'legacy pin map') RETURNING id`, seatMapOrg, seatMapVenue).Scan(&mapID); err != nil {
			t.Fatal(err)
		}
		var familyID uuid.UUID
		if err := db.QueryRowContext(ctx, `SELECT map_family_id FROM seat_maps WHERE id=$1`, mapID).Scan(&familyID); err != nil {
			t.Fatal(err)
		}

		// 1. Fixture with over-limit seat_identity (201 chars).
		overIdentity := strings.Repeat("S", 201)
		var pinID1 uuid.UUID
		if err := db.QueryRowContext(ctx, `
			INSERT INTO seat_map_pins(organizer_id,map_family_id,seat_identity,pinned_by)
			VALUES($1,$2,$3,$4) RETURNING id`, seatMapOrg, familyID, overIdentity, "hold:test1").Scan(&pinID1); err != nil {
			t.Fatal(err)
		}

		// Migration Up should fail and name field ('seat_identity'), row id, length (201).
		_, err := provider.Up(ctx)
		if err == nil {
			t.Fatal("0023 with over-limit seat_identity succeeded; want error")
		}
		errMsg := err.Error()
		if !strings.Contains(errMsg, "seat_identity") || !strings.Contains(errMsg, "201") || !strings.Contains(errMsg, pinID1.String()) {
			t.Fatalf("0023 error message = %q, want it to name field 'seat_identity', length 201, and row id %s", errMsg, pinID1)
		}

		// Assert seeded bytes are unchanged (no truncation).
		var preservedIdentity string
		if err := db.QueryRowContext(ctx, `SELECT seat_identity FROM seat_map_pins WHERE id=$1`, pinID1).Scan(&preservedIdentity); err != nil {
			t.Fatal(err)
		}
		if preservedIdentity != overIdentity {
			t.Fatalf("failed migration mutated seat_identity: got len %d, want len %d", len(preservedIdentity), len(overIdentity))
		}

		// Remove the over-limit seat_identity row.
		if _, err := db.ExecContext(ctx, `DELETE FROM seat_map_pins WHERE id=$1`, pinID1); err != nil {
			t.Fatal(err)
		}

		// 2. Fixture with over-limit pinned_by (46 chars).
		overPinnedBy := strings.Repeat("P", 46)
		var pinID2 uuid.UUID
		if err := db.QueryRowContext(ctx, `
			INSERT INTO seat_map_pins(organizer_id,map_family_id,seat_identity,pinned_by)
			VALUES($1,$2,$3,$4) RETURNING id`, seatMapOrg, familyID, "Orchestra/A/1", overPinnedBy).Scan(&pinID2); err != nil {
			t.Fatal(err)
		}

		// Migration Up should fail and name field ('pinned_by'), row id, length (46).
		_, err = provider.Up(ctx)
		if err == nil {
			t.Fatal("0023 with over-limit pinned_by succeeded; want error")
		}
		errMsg = err.Error()
		if !strings.Contains(errMsg, "pinned_by") || !strings.Contains(errMsg, "46") || !strings.Contains(errMsg, pinID2.String()) {
			t.Fatalf("0023 error message = %q, want it to name field 'pinned_by', length 46, and row id %s", errMsg, pinID2)
		}

		// Assert seeded bytes are unchanged (no truncation).
		var preservedPinnedBy string
		if err := db.QueryRowContext(ctx, `SELECT pinned_by FROM seat_map_pins WHERE id=$1`, pinID2).Scan(&preservedPinnedBy); err != nil {
			t.Fatal(err)
		}
		if preservedPinnedBy != overPinnedBy {
			t.Fatalf("failed migration mutated pinned_by: got len %d, want len %d", len(preservedPinnedBy), len(overPinnedBy))
		}

		// Remove the over-limit pinned_by row.
		if _, err := db.ExecContext(ctx, `DELETE FROM seat_map_pins WHERE id=$1`, pinID2); err != nil {
			t.Fatal(err)
		}

		// Now migration Up should succeed.
		if _, err := provider.Up(ctx); err != nil {
			t.Fatalf("0023 Up after removing offenders: %v", err)
		}

		// Assert both named constraints exist on seat_map_pins.
		var constraints int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
			WHERE conrelid=(current_schema() || '.seat_map_pins')::regclass
			AND conname IN ('seat_map_pins_identity_length', 'seat_map_pins_pinned_by_length')`).Scan(&constraints); err != nil {
			t.Fatal(err)
		}
		if constraints != 2 {
			t.Fatalf("0023 installed %d named constraints on seat_map_pins, want 2", constraints)
		}

		// Exact-limit insert succeeds (200-char identity, 45-char pinned_by).
		exactIdentity := strings.Repeat("S", MaxSeatIdentityCharacters)
		exactPinnedBy := strings.Repeat("P", MaxPinnedByCharacters)
		if _, err := db.ExecContext(ctx, `
			INSERT INTO seat_map_pins(organizer_id,map_family_id,seat_identity,pinned_by)
			VALUES($1,$2,$3,$4)`, seatMapOrg, familyID, exactIdentity, exactPinnedBy); err != nil {
			t.Fatalf("exact-limit insert failed: %v", err)
		}

		// Over-limit seat_identity fails.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO seat_map_pins(organizer_id,map_family_id,seat_identity,pinned_by)
			VALUES($1,$2,$3,$4)`, seatMapOrg, familyID, overIdentity, "hold:test"); err == nil {
			t.Fatal("database accepted a 201-character seat identity into seat_map_pins")
		}

		// Over-limit pinned_by fails.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO seat_map_pins(organizer_id,map_family_id,seat_identity,pinned_by)
			VALUES($1,$2,$3,$4)`, seatMapOrg, familyID, "Orchestra/A/2", overPinnedBy); err == nil {
			t.Fatal("database accepted a 46-character pinned_by into seat_map_pins")
		}

		// Empty seat_identity fails.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO seat_map_pins(organizer_id,map_family_id,seat_identity,pinned_by)
			VALUES($1,$2,$3,$4)`, seatMapOrg, familyID, "", "hold:test"); err == nil {
			t.Fatal("database accepted an empty seat identity into seat_map_pins")
		}

		// Empty pinned_by fails.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO seat_map_pins(organizer_id,map_family_id,seat_identity,pinned_by)
			VALUES($1,$2,$3,$4)`, seatMapOrg, familyID, "Orchestra/A/3", ""); err == nil {
			t.Fatal("database accepted an empty pinned_by into seat_map_pins")
		}

		// DownTo(22) rolls back 0023 and removes both constraints.
		if _, err := provider.DownTo(ctx, versionBeforeSeatMapPinLengths); err != nil {
			t.Fatalf("down to before 0023: %v", err)
		}
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint
			WHERE conrelid=(current_schema() || '.seat_map_pins')::regclass
			AND conname IN ('seat_map_pins_identity_length', 'seat_map_pins_pinned_by_length')`).Scan(&constraints); err != nil {
			t.Fatal(err)
		}
		if constraints != 0 {
			t.Fatalf("0023 down left %d seat_map_pins constraints", constraints)
		}
	})
	// TKT-325 (ADR-080). 0025 adds channels.revision. A channel that existed
	// before it keeps every field and starts at revision 0: the default needs
	// no backfill, and zero is what a client reads and sends back.
	t.Run("0025 starts an existing channel at revision 0 and keeps its fields", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.UpTo(ctx, versionBeforeChannelRevision); err != nil {
			t.Fatalf("up to 24: %v", err)
		}
		var id uuid.UUID
		var before struct {
			code, name, kind string
			enabled          bool
			created, updated time.Time
		}
		if err := db.QueryRowContext(ctx, `WITH o AS (
			INSERT INTO organizers(name) VALUES('pre-revision') RETURNING id
		)
		INSERT INTO channels(organizer_id,code,display_name,kind,enabled,created_at,updated_at)
		SELECT id,'pos','Box office','pos',false,
		       TIMESTAMPTZ '2026-01-02 03:04:05.123456+00', TIMESTAMPTZ '2026-02-03 04:05:06.654321+00'
		FROM o
		RETURNING id, code, display_name, kind, enabled, created_at, updated_at`).
			Scan(&id, &before.code, &before.name, &before.kind, &before.enabled, &before.created, &before.updated); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.Up(ctx); err != nil {
			t.Fatalf("apply 0025: %v", err)
		}
		var revision int64
		var code, name, kind string
		var enabled bool
		var created, updated time.Time
		if err := db.QueryRowContext(ctx, `SELECT code, display_name, kind, enabled, created_at, updated_at, revision
			FROM channels WHERE id=$1`, id).Scan(&code, &name, &kind, &enabled, &created, &updated, &revision); err != nil {
			t.Fatal(err)
		}
		if revision != 0 {
			t.Fatalf("pre-existing channel has revision %d after 0025, want 0", revision)
		}
		if code != before.code || name != before.name || kind != before.kind || enabled != before.enabled ||
			!created.Equal(before.created) || !updated.Equal(before.updated) {
			t.Fatalf("0025 changed an existing channel: got %q %q %q %v %v %v, want %+v",
				code, name, kind, enabled, created, updated, before)
		}
	})

	// The CHECK, proved with raw SQL: the store never writes a negative value,
	// so going through it would prove the store. The SQLSTATE is asserted
	// because "column revision does not exist" is also an error, and a test
	// that accepted any error would pass with the migration missing.
	t.Run("0025 CHECK refuses a negative revision", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(name) VALUES('negative') RETURNING id
		)
		INSERT INTO channels(organizer_id,code,display_name,kind) SELECT id,'pos','Box office','pos' FROM o`); err != nil {
			t.Fatal(err)
		}
		_, err := db.ExecContext(ctx, `UPDATE channels SET revision = -1`)
		type coder interface{ SQLState() string }
		var c coder
		if !errors.As(err, &c) || c.SQLState() != "23514" {
			t.Fatalf("UPDATE to revision -1 = %v, want a CHECK violation (23514)", err)
		}
	})

	// The half that makes it a guard rather than a wall: every channel is still
	// at 0, so nothing relies on the revision yet and the rollback proceeds.
	t.Run("0025 down succeeds while every revision is 0", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `WITH o AS (
			INSERT INTO organizers(name) VALUES('zero') RETURNING id
		)
		INSERT INTO channels(organizer_id,code,display_name,kind) SELECT id,'pos','Box office','pos' FROM o`); err != nil {
			t.Fatal(err)
		}
		// Present first, or "gone afterwards" proves nothing: with no 0025 the
		// Down is a no-op and the column is absent in both halves.
		var present bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.columns
			WHERE table_schema=current_schema() AND table_name='channels' AND column_name='revision')`).Scan(&present); err != nil {
			t.Fatal(err)
		}
		if !present {
			t.Fatal("channels.revision is absent before the Down — 0025 did not apply")
		}
		if _, err := provider.DownTo(ctx, versionBeforeChannelRevision); err != nil {
			t.Fatalf("0025 down with every revision at 0 should succeed: %v", err)
		}
		var hasColumn bool
		var rows int
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM information_schema.columns
			       WHERE table_schema=current_schema() AND table_name='channels' AND column_name='revision'),
			(SELECT count(*) FROM channels)`).Scan(&hasColumn, &rows); err != nil {
			t.Fatal(err)
		}
		if hasColumn || rows != 1 {
			t.Fatalf("0025 down: revision column present=%v, channel rows=%d; want the column gone and the row kept", hasColumn, rows)
		}
	})

	// A revision above 0 means an editor relies on the protection now; dropping
	// the column would return its saves to last-write-wins. The revision is
	// moved through UpdateChannel, not a raw UPDATE, so the guard is tested
	// against the state production creates.
	t.Run("0025 down refuses once a revision is in use", func(t *testing.T) {
		ctx, db, provider := newDB(t)
		if _, err := provider.Up(ctx); err != nil {
			t.Fatal(err)
		}
		st := &Postgres{db: db}
		var org uuid.UUID
		if err := db.QueryRowContext(ctx, `INSERT INTO organizers(name) VALUES('in-use') RETURNING id`).Scan(&org); err != nil {
			t.Fatal(err)
		}
		c, err := st.CreateChannel(ctx, ChannelInput{OrganizerID: org, Code: "pos", DisplayName: "Box office", Kind: ChannelKindPOS, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpdateChannel(ctx, org, c.ID, ChannelUpdate{
			Code: "pos", DisplayName: "Counter", Kind: ChannelKindPOS, Enabled: true, ExpectedRevision: c.Revision,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := provider.DownTo(ctx, versionBeforeChannelRevision); err == nil {
			t.Fatal("0025 down unexpectedly dropped a revision in use")
		}
		var revision int64
		if err := db.QueryRowContext(ctx, `SELECT revision FROM channels WHERE id=$1`, c.ID).Scan(&revision); err != nil {
			t.Fatalf("after a refused 0025 down the revision column must remain: %v", err)
		}
		if revision != 1 {
			t.Fatalf("revision = %d after a refused down, want 1", revision)
		}
	})
}
