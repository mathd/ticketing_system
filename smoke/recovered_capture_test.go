//go:build smoke

package smoke_test

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// paymentsCommand runs an operator command as an operator does: the packaged binary in its own container.
func paymentsCommand(t *testing.T, name string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("docker", "exec", project+"-payments-1", "/app", name)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, stderr.String())
	}
	return stdout.String()
}

// The packaged commands of ADR-048 §3f. The row is what an older build leaves after a rollback: the plan of the
// bind, the evidence of a status call, and no journal fact. The report offers the repair, the repair writes the
// record once, and the report is then silent about the order.
func TestRecoveredCaptureCommands(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	db := connectOutcomeDB(t, "payments")
	org, order, key := uuid.NewString(), uuid.NewString(), "smoke-recovered-"+uuid.NewString()
	if _, err := db.Exec(ctx, `INSERT INTO payment_operations(organizer_id,idempotency_key,request_fingerprint,order_id,buyer_id,request_amount,request_currency,
			payment_method_ref,settlement_plan,provider_state,authorized_amount,captured_amount,confirmed_captured_amount,confirmed_currency,provider_state_at)
		VALUES($1,$2,'smoke',$3,$4,2500,'EUR','fake-ok','[{"kind":"face_value","amount":2500,"currency":"EUR"}]','captured',2500,2500,2500,'EUR',now())`,
		org, key, order, uuid.NewString()); err != nil {
		t.Fatal(err)
	}

	line := "organizer=" + org + " order=" + order + " amount=2500 currency=EUR"
	if out := paymentsCommand(t, "list-unjournaled-captures"); !strings.Contains(out, line) || !strings.Contains(out, "repair=settle-recovered-captures") {
		t.Fatalf("report = %q, want %q with its repair", out, line)
	}
	for _, run := range []string{"first", "second"} {
		if out := paymentsCommand(t, "settle-recovered-captures"); strings.Contains(out, order) {
			t.Errorf("%s repair still lists the order: %q", run, out)
		}
		var facts, lines int
		var status string
		if err := db.QueryRow(ctx, `SELECT (SELECT count(*) FROM journal_entries WHERE organizer_id=$1),(SELECT count(*) FROM settlement_entries WHERE organizer_id=$1 AND amount=2500),
			(SELECT status FROM payment_operations WHERE organizer_id=$1)`, org).Scan(&facts, &lines, &status); err != nil {
			t.Fatal(err)
		}
		if facts != 2 || lines != 1 || status != "captured" {
			t.Errorf("after the %s repair: %d facts, %d lines, status %s; want 2, 1, captured", run, facts, lines, status)
		}
	}
	if out := paymentsCommand(t, "list-unjournaled-captures"); strings.Contains(out, order) {
		t.Errorf("report after the repair = %q, want no line of the order", out)
	}
}
