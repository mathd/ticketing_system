//go:build smoke

package smoke_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// What unwind-exchange tells an operator when it does not release the target hold (ADR-067 §7, §9), with the real command,
// Commerce and Inventory. Each test compares the whole stderr: the instruction, and then the error that the command
// returned. Both lines must say the same thing, because an operator reads both.

const unwindRunbookLine = `See "Wedged exchange operator unwind" in the order recovery runbook.` + "\n"

// refusedUpgrade is an upgrade whose card was declined. Its target hold is finalizing and no money moved.
func refusedUpgrade(t *testing.T, ctx context.Context, name string) (h upgradeHall, order, key string, exchange, hold uuid.UUID) {
	t.Helper()
	h = newUpgradeHall(t, ctx, "Target Unwind Hall "+name)
	order, key = h.buy(t, name), name+"-"+h.suffix
	exchange = h.refuse(t, order, key)
	hold, status := h.targetHold(t, ctx, exchange)
	if status != "finalizing" {
		t.Fatalf("target hold after the refusal = %s, want finalizing", status)
	}
	return h, order, key, exchange, hold
}

// unwindFails runs the command and asserts a non-zero exit and the whole stderr.
func unwindFails(t *testing.T, run string, exchange uuid.UUID, want string) {
	t.Helper()
	stdout, stderr, err := commerceCLI(t, "unwind-exchange", organizerID, exchange.String(), "the buyer has no other card")
	if err == nil {
		t.Errorf("%s ended with status 0, want a failure", run)
	}
	if stderr != want || stdout != "" {
		t.Errorf("%s: stdout %q, stderr\n%s\nwant\n%s", run, stdout, stderr, want)
	}
}

func TestAKeptTargetHoldIsNotReleased(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	h, order, key, exchange, hold := refusedUpgrade(t, ctx, "kept-target")
	// No request can make this reservation any more, so SQL does.
	other := uuid.New()
	if _, err := h.commerce.Exec(ctx, `
		INSERT INTO reservations(id,organizer_id,hold_id,slot_id,ticket_type_id,buyer_id,quantity,
		                         unit_amount,total_amount,face_value_amount,currency,status)
		VALUES($1,$2,$3,$4,$5,$6,1,$7,$7,$7,'EUR','held')`,
		other, organizerID, hold, h.slot, h.target, uuid.New(), upgradeTargetPrice); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.commerce.Exec(context.Background(), `DELETE FROM reservations WHERE id=$1`, other) })

	// The card is good, so a request that used the claim would take money.
	const owned = `{"code":"exchange_target_owned","error":"exchange target belongs to another reservation; do not repeat the request, an operator must handle the exchange"}`
	if code, body := h.exchange(t, order, key, "fake-ok"); code != http.StatusConflict || strings.TrimSpace(string(body)) != owned {
		t.Errorf("the repeat = %d %s, want 409 %s", code, body, owned)
	}

	h.age(t, ctx, exchange)
	want := fmt.Sprintf("KEPT: exchange %s is unwound. Its target hold %s belongs to another reservation, so it was not released. "+
		"Do not run this command again, and do not release the hold or return its capacity by hand. Stop and give the case to the "+
		"platform owner. %s"+
		"commerce unwind-exchange: the exchange is unwound, but its target hold belongs to another reservation, so it was not "+
		"released (hold %s)\n", exchange, hold, unwindRunbookLine, hold)
	for _, run := range []string{"the first run", "the repeat"} {
		unwindFails(t, run, exchange, want)
		if _, status := h.targetHold(t, ctx, exchange); status != "finalizing" {
			t.Errorf("after %s the claim of the other reservation is %s, want finalizing", run, status)
		}
	}
}

func TestARefusedReleaseChangesNoCapacity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	h, _, _, exchange, hold := refusedUpgrade(t, ctx, "refused-release")
	confirmed := func() (n int) {
		t.Helper()
		if err := h.inventory.QueryRow(ctx, `SELECT confirmed_quantity FROM inventory_pools WHERE slot_id=$1`, h.slot).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// A settlement that stops late leaves a confirmed claim.
	if code, body := internalJSON(t, http.MethodPost, fmt.Sprintf("%s/internal/holds/%s/confirm?organizer_id=%s", inventoryURL, hold, organizerID), "", nil); code != http.StatusOK {
		t.Fatalf("confirm the target = %d %s, want 200", code, body)
	}
	h.age(t, ctx, exchange)
	want := fmt.Sprintf("INCOMPLETE: exchange %s is unwound. Inventory refused (409) to release its target hold %s, and this command "+
		"did not change capacity. A repeat gets the same answer. Do not return the capacity by hand. Stop and give the case to the "+
		"platform owner. %s"+
		"commerce unwind-exchange: the exchange is unwound, but Commerce could not confirm the release of its target hold (hold %s): "+
		"inventory refused (409) the release of hold %s\n", exchange, hold, unwindRunbookLine, hold, hold)
	unwindFails(t, "the first run", exchange, want)

	// The refusal says nothing about the capacity that is left: here all of it is already back.
	if code, body := internalJSON(t, http.MethodPost, fmt.Sprintf("%s/internal/holds/%s/refund-capacity", inventoryURL, hold), "",
		map[string]any{"organizer_id": organizerID, "refund_id": uuid.New(), "quantity": 1}); code != http.StatusOK {
		t.Fatalf("return the capacity = %d %s, want 200", code, body)
	}
	var quantity, returned int
	if err := h.inventory.QueryRow(ctx, `SELECT quantity, returned_quantity FROM claims WHERE id=$1`, hold).Scan(&quantity, &returned); err != nil {
		t.Fatal(err)
	}
	if quantity != 1 || returned != quantity {
		t.Fatalf("%d of %d units are returned, want the full quantity of 1", returned, quantity)
	}
	claim, capacity := h.claimRow(t, ctx, hold), confirmed()
	unwindFails(t, "the repeat", exchange, want)
	if after := h.claimRow(t, ctx, hold); after != claim {
		t.Errorf("the repeat changed the claim from %s to %s", claim, after)
	}
	if after := confirmed(); after != capacity {
		t.Errorf("the repeat changed the confirmed quantity from %d to %d", capacity, after)
	}
}

func TestAnUnconfirmedReleaseIsReportedAsUnknown(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	h, _, _, exchange, hold := refusedUpgrade(t, ctx, "unconfirmed-release")
	h.age(t, ctx, exchange)
	stdout, stderr, err := commerceCLIWith(t, []string{"INVENTORY_URL=http://127.0.0.1:1"},
		"unwind-exchange", organizerID, exchange.String(), "the buyer has no other card")
	if err == nil || stdout != "" {
		t.Errorf("without inventory: err %v, stdout %q; want a failure and no stdout", err, stdout)
	}
	// The transport error is the rest of the second line, and its text belongs to the Go library.
	want := fmt.Sprintf("INCOMPLETE: exchange %s is unwound. Inventory did not confirm the release of its target hold %s, so this "+
		"command does not know if that capacity is free. Fix the reason and run the same command again: it reads the owner first, "+
		"and a repeated release is safe. Do not return the capacity by hand. If the error stays, give the case to the platform "+
		"owner. %s"+
		"commerce unwind-exchange: the exchange is unwound, but Commerce could not confirm the release of its target hold (hold %s): ",
		exchange, hold, unwindRunbookLine, hold)
	cause, found := strings.CutPrefix(stderr, want)
	if !found || strings.Count(stderr, "\n") != 2 || !strings.HasSuffix(stderr, "\n") || !strings.Contains(cause, "127.0.0.1:1") {
		t.Errorf("stderr\n%s\nwant\n%s<the transport error>", stderr, want)
	}
	if _, status := h.targetHold(t, ctx, exchange); status != "finalizing" {
		t.Errorf("the target hold is %s, want finalizing", status)
	}

	if stdout, stderr, err := commerceCLI(t, "unwind-exchange", organizerID, exchange.String(), "the buyer has no other card"); err != nil {
		t.Errorf("the repeat with inventory: %v\n%s\n%s", err, stdout, stderr)
	}
	if _, status := h.targetHold(t, ctx, exchange); status != "released" {
		t.Errorf("the target hold after the repeat is %s, want released", status)
	}
}
