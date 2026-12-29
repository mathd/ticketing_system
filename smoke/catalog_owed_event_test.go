//go:build smoke

package smoke_test

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestAPublicationThatWasNeverSentGetsItsInventory is ADR-009's crash: Catalog committed the publication, and the process
// stopped before the event reached the stream. The relay sends it without another publish request, and Inventory creates
// the pool.
func TestAPublicationThatWasNeverSentGetsItsInventory(t *testing.T) {
	catalog := gatewayURL + "/api/catalog"
	venue := created(t, catalog+"/venues", map[string]any{"name": "Relay Hall", "ga_capacity": 7})
	event := created(t, catalog+"/events", map[string]any{"name": map[string]string{"fr": "Relais", "en": "Relay"}})
	perf := created(t, catalog+"/performances", map[string]any{"event_id": event["id"], "venue_id": venue["id"], "starts_at": "2026-11-01T20:00:00Z", "timezone": "UTC"})
	created(t, catalog+"/ticket-types", map[string]any{"performance_id": perf["id"], "name": map[string]string{"fr": "GA", "en": "GA"}, "price": map[string]any{"amount": 2500, "currency": "EUR"}})
	slot := fmt.Sprint(perf["id"])
	availability := fmt.Sprintf("%s/api/inventory/slots/%s/availability?organizer_id=%s", gatewayURL, slot, organizerID)
	if code, body := get(t, availability, nil); code != 404 {
		t.Fatalf("a draft has inventory: %d %s", code, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	psql := func(sql string) string {
		t.Helper()
		out, err := dockerRun(ctx, "exec", project+"-postgres-1", "psql", "-U", "postgres", "-d", "catalog", "-v", "ON_ERROR_STOP=1", "-tAc", sql)
		if err != nil {
			t.Fatalf("psql: %v: %s", err, out)
		}
		return out
	}
	// The state that the crash leaves. A minute old, so that the grace period of the relay is over.
	psql(fmt.Sprintf(`UPDATE performances SET status='published', published_at=now()-interval '1 minute' WHERE id='%s' AND status='draft'`, slot))

	retry(t, 60*time.Second, func() error {
		if code, body := get(t, availability, nil); code != 200 {
			return fmt.Errorf("not provisioned: %d %s", code, body)
		}
		return nil
	})
	if _, _, _, available := staffAvailability(t, slot); available != 7 {
		t.Errorf("available = %d, want the 7 places of the venue", available)
	}
	retry(t, 10*time.Second, func() error {
		if got := psql(fmt.Sprintf(`SELECT event_emitted_at IS NOT NULL FROM performances WHERE id='%s'`, slot)); got != "t" && got != "t\n" {
			return fmt.Errorf("publication marker = %q", got)
		}
		return nil
	})
}
