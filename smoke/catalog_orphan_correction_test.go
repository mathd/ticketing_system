//go:build smoke

package smoke_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// orphanCorrectionCountLine is the count line of the reemit-orphan-prevention
// command. The other two re-emission commands print their own command name, so
// an entry point that calls another command's runner fails this match.
var orphanCorrectionCountLine = regexp.MustCompile(`(?m)^catalog reemit-orphan-prevention: corrected=(\d+)\r?$`)

// TestOrphanPreventionCorrectionCLIRepublishesARuleEnabledSlot runs the
// reemit-orphan-prevention one-shot through its real CLI entry point, against
// the stack's database and NATS, as the reemit-policies and
// reemit-best-available-ordering smoke tests do for theirs (ai-review R1-1,
// TKT-617).
//
// The candidate is a published slot bound to a rule-enabled seat-map version.
// The command must list it with the orphan prevention query and publish it
// under the orphan correction identity. The expected message id is derived here
// from the documented key (ADR-041 correction identity), not read from catalog
// code. An entry point that called the best-available ordering runner would
// print another count line and would not list this slot at all, because that
// query selects only rule-off versions.
func TestOrphanPreventionCorrectionCLIRepublishesARuleEnabledSlot(t *testing.T) {
	slotID, seatMapID := createRuleEnabledSeatedPerformance(t)
	publishedAt := catalogPublishedAt(t, slotID)

	nc, err := nats.Connect(natsURL)
	if err != nil {
		t.Fatalf("nats connect: %v", err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("jetstream: %v", err)
	}
	stream, err := js.Stream(t.Context(), "PLATFORM")
	if err != nil {
		t.Fatalf("PLATFORM stream: %v", err)
	}
	cons, err := stream.CreateOrUpdateConsumer(t.Context(), jetstream.ConsumerConfig{
		Durable:       "smoke-orphan-correction-" + slotID[:8],
		FilterSubject: "platform.catalog.performance.published",
		DeliverPolicy: jetstream.DeliverNewPolicy,
	})
	if err != nil {
		t.Fatalf("published consumer: %v", err)
	}
	// t.Context() is already cancelled when cleanups run.
	t.Cleanup(func() { _ = stream.DeleteConsumer(context.Background(), "smoke-orphan-correction-"+slotID[:8]) })

	out := runOrphanPreventionCorrection(t)
	m := orphanCorrectionCountLine.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("output has no %q line:\n%s", "catalog reemit-orphan-prevention: corrected=<n>", out)
	}
	if n, _ := strconv.Atoi(m[1]); n < 1 {
		t.Fatalf("corrected=%d, want at least the rule-enabled slot this test published", n)
	}

	key := "platform.catalog.performance.published:orphan-prevention:orphan-prevention-schema5-1:" +
		slotID + ":" + publishedAt.UTC().Format(time.RFC3339Nano)
	wantID := uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
	env := awaitPublishedWithMsgID(t, cons, slotID, wantID)
	if env.Schema != 5 || env.Data.OrphanPrevention == nil || !*env.Data.OrphanPrevention {
		t.Fatalf("correction schema=%d orphan_prevention_enabled=%v, want schema 5 with the flag set",
			env.Schema, env.Data.OrphanPrevention)
	}
	if env.Data.SeatMapID != seatMapID {
		t.Fatalf("correction seat_map_id = %s, want the bound version %s", env.Data.SeatMapID, seatMapID)
	}
}

// createRuleEnabledSeatedPerformance publishes a seated slot bound to a
// published seat-map version with the orphan rule on, and returns the slot id
// and the seat-map id.
func createRuleEnabledSeatedPerformance(t *testing.T) (string, string) {
	t.Helper()
	catalog := gatewayURL + "/api/catalog"
	random := make([]byte, 4)
	_, _ = rand.Read(random)
	suffix := hex.EncodeToString(random)
	venue := created(t, catalog+"/venues", map[string]any{"name": "Orphan Correction Hall " + suffix, "ga_capacity": 400})
	event := created(t, catalog+"/events", map[string]any{
		"name": map[string]string{"en": "Show " + suffix, "fr": "Show " + suffix},
	})
	seatMap := created(t, catalog+"/venues/"+fmt.Sprint(venue["id"])+"/seat-maps", map[string]any{
		"name": "Stalls " + suffix, "orphan_prevention_enabled": true,
	})
	section := created(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/sections", map[string]any{
		"name": "Stalls", "position": 1,
	})
	row := created(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/rows", map[string]any{
		"section_id": section["id"], "label": "A", "position": 1,
	})
	for seat := 1; seat <= 4; seat++ {
		created(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/seats", map[string]any{
			"row_id": row["id"], "label": fmt.Sprint(seat), "position": seat,
		})
	}
	if code, body := postJSON(t, catalog+"/seat-maps/"+fmt.Sprint(seatMap["id"])+"/publish", nil); code != http.StatusOK {
		t.Fatalf("publish seat map: %d %s", code, body)
	}
	performance := created(t, catalog+"/performances", map[string]any{
		"event_id": event["id"], "venue_id": venue["id"],
		"starts_at": "2027-03-01T20:00:00Z", "timezone": "Europe/Paris", "seat_map_id": seatMap["id"],
	})
	created(t, catalog+"/ticket-types", map[string]any{
		"performance_id": performance["id"], "name": map[string]string{"en": "Seat", "fr": "Place"},
		"price": map[string]any{"amount": 5000, "currency": "EUR"},
	})
	if code, body := postJSON(t, fmt.Sprintf("%s/performances/%v/publish", catalog, performance["id"]), nil); code != http.StatusOK {
		t.Fatalf("publish seated performance: %d %s", code, body)
	}
	return fmt.Sprint(performance["id"]), fmt.Sprint(seatMap["id"])
}

// catalogPublishedAt reads the slot's publication instant, which is part of the
// correction identity.
func catalogPublishedAt(t *testing.T, slotID string) time.Time {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), dsn("catalog", "catalog"))
	if err != nil {
		t.Fatalf("connect catalog database: %v", err)
	}
	defer func() { _ = conn.Close(t.Context()) }()
	var at time.Time
	if err := conn.QueryRow(t.Context(), `SELECT published_at FROM performances WHERE id=$1`, slotID).Scan(&at); err != nil {
		t.Fatalf("read published_at: %v", err)
	}
	return at
}

// runOrphanPreventionCorrection runs the catalog reemit-orphan-prevention
// one-shot against the stack (ADR-022 one-shot job shape) and returns its
// combined output.
func runOrphanPreventionCorrection(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("docker", "run", "--rm", "--network", project+"_default",
		"-e", "DATABASE_URL="+containerDSN("catalog", "catalog"),
		"-e", "NATS_URL="+containerNATSURL("catalog"),
		project+"-catalog", "reemit-orphan-prevention").CombinedOutput()
	if err != nil {
		t.Fatalf("reemit-orphan-prevention failed: %v: %s", err, out)
	}
	return string(out)
}

// awaitPublishedWithMsgID returns the performance.published envelope for the
// slot whose Nats-Msg-Id is wantID. It skips other messages, including other
// publications of the same slot.
func awaitPublishedWithMsgID(t *testing.T, cons jetstream.Consumer, slotID, wantID string) publishedEnvelope {
	t.Helper()
	var seen []string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := cons.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			continue
		}
		_ = msg.Ack()
		var env publishedEnvelope
		if err := json.Unmarshal(msg.Data(), &env); err != nil {
			t.Fatalf("published envelope decode: %v (%s)", err, msg.Data())
		}
		if env.Data.PerformanceID != slotID {
			continue
		}
		id := msg.Headers().Get("Nats-Msg-Id")
		if id == wantID {
			return env
		}
		seen = append(seen, id)
	}
	t.Fatalf("no performance.published for slot %s with Nats-Msg-Id %s; ids seen for the slot: %v", slotID, wantID, seen)
	return publishedEnvelope{}
}
