package main

// Operator commands for WEDGED exchanges (TKT-255, ADR-067).
//
// A wedged exchange is one whose inventory target claim went terminal before settlement:
// `finalize` refuses forever, so the request answers 409 on every retry, and the durable
// `order_exchanges` row leaves the source order both un-exchangeable and un-refundable.
// Nothing in the service resolves it — migration 0010 records deliberately that an exchange
// has no cancelled state, which is what makes the row permanent.
//
// The same command closes an upgrade whose charge was refused and whose buyer does not want to
// pay with another card. Its target claim is healthy, so the command releases it.
//
// CLI subcommands rather than an HTTP surface, following the same reasoning as
// `list-parked`/`unpark-order` above: unwinding is a deliberate operator act taken during an
// incident, and a command that must work during an incident should not depend on the service
// being up.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchangeunwind"
	store "ticketing/services/commerce/internal/store"
	"ticketing/shared/runtimecfg"
)

// paymentsEvidenceTimeout bounds the two read-only payments calls. Shorter than
// operatorDBTimeout because it is one HTTP round trip to a sibling service, and because a
// payments that is slow to answer must surface as an indeterminate refusal rather than as a
// command that appears to hang.
const paymentsEvidenceTimeout = 10 * time.Second

// openOperatorDB opens the Commerce database for unwind-exchange and record-refund-outcome. It
// is a variable so that their tests can count opens: pgx connects lazily, so a connection counter
// cannot see a configuration check that runs after sql.Open but before the first query (TKT-595).
var openOperatorDB = func(dsn string) (*sql.DB, error) { return sql.Open("pgx", dsn) }

// listWedgedExchanges reports every unsettled exchange.
//
// Usage: commerce list-wedged-exchanges
//
// Exit code ZERO when there is nothing unsettled, the same contract `list-parked` states:
// "nothing to do" is not a failure. Non-zero is reserved for a store failure, so a wrapper
// can tell an empty queue from a broken one.
func listWedgedExchanges(args []string) error {
	if len(args) != 0 {
		return errors.New("usage: commerce list-wedged-exchanges (no arguments)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), operatorDBTimeout)
	defer cancel()
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = db.Close() }()

	wedged, err := store.ListWedgedExchanges(ctx, db)
	if err != nil {
		return err
	}
	if len(wedged) == 0 {
		fmt.Println("no unsettled exchanges")
		return nil
	}
	for _, w := range wedged {
		money := "impossible (no basis recorded)"
		if w.BasisRecorded {
			switch {
			case w.DeltaAmount > 0:
				money = fmt.Sprintf("possible: upgrade, delta +%d %s", w.DeltaAmount, w.Currency)
			case w.DeltaAmount < 0:
				money = fmt.Sprintf("possible: downgrade, delta %d %s", w.DeltaAmount, w.Currency)
			default:
				money = "impossible (even exchange, no provider call)"
			}
		}
		settling := "no"
		if w.Settling {
			settling = "YES since " + w.SettlingAt.Format(time.RFC3339)
		}
		fmt.Printf("organizer=%s exchange=%s source_order=%s age=%s basis=%t target_hold=%s money=%q settling=%q actor=%s\n",
			w.OrganizerID, w.ID, w.SourceOrderID,
			time.Since(w.CreatedAt).Truncate(time.Second), w.BasisRecorded,
			nullableUUID(w.TargetHoldID), money, settling, w.Actor)
	}
	// The caveats belong on stderr, next to the count, because they change what the list
	// MEANS and an operator who reads only the rows will act on a misreading.
	fmt.Fprintf(os.Stderr, "\n%d unsettled exchange(s). This is a list of CANDIDATES, not of confirmed "+
		"wedges. Commerce does not hold inventory's claim state, so it cannot tell a genuinely "+
		"terminal target claim from an exchange that is simply in flight right now — read the age "+
		"column, and confirm the claim is terminal in inventory BEFORE unwinding. `money=possible` "+
		"means only that a provider call could have been made; `unwind-exchange` asks payments and "+
		"refuses if money moved. `settling=YES` means the exchange passed finalize and may be moving "+
		"money right now — it CANNOT be unwound for a few minutes after the last attempt. An older marker does not show "+
		"that the settlement stopped: it can have failed, its charge can have been refused, or a slow request can still be active.\n", len(wedged))
	return nil
}

// nullableUUID renders an absent hold distinguishably from a zero one, the same distinction
// `nullableField` draws for the recovery listing.
func nullableUUID(v uuid.UUID) string {
	if v == uuid.Nil {
		return "<none>"
	}
	return v.String()
}

// unwindRunbook ends each text that sends the operator to the runbook.
const unwindRunbook = "See \"Wedged exchange operator unwind\" in the order recovery runbook.\n"

// unwindRefusal is the instruction for an unwind that did not finish, or "" for an error that has none.
//
// The refusals are reported distinguishably because they send an operator to different places. The causes of a target hold
// that Commerce could not release come before the general case, which they also match. No text says how much capacity is
// free, because the command does not read it.
func unwindRefusal(exchangeID uuid.UUID, w store.WedgedExchange, err error) string {
	switch {
	case errors.Is(err, exchangeunwind.ErrTargetKept):
		return fmt.Sprintf("KEPT: exchange %s is unwound. Its target hold %s belongs to another reservation, so it was not "+
			"released. Do not run this command again, and do not release the hold or return its capacity by hand. Stop and "+
			"give the case to the platform owner. "+unwindRunbook, exchangeID, w.TargetHoldID)
	case errors.Is(err, exchangeunwind.ErrTargetOwnerUnread):
		return fmt.Sprintf("INCOMPLETE: exchange %s is unwound. Commerce could not read which reservation owns its target "+
			"hold %s, so this command did not ask inventory to release it. Fix the database read and run the same command "+
			"again: it reads the owner first. Do not return the capacity by hand. "+unwindRunbook, exchangeID, w.TargetHoldID)
	case errors.Is(err, exchangeunwind.ErrReleaseRefused):
		return fmt.Sprintf("INCOMPLETE: exchange %s is unwound. Inventory refused (409) to release its target hold %s, and "+
			"this command did not change capacity. A repeat gets the same answer. Do not return the capacity by hand. Stop "+
			"and give the case to the platform owner. "+unwindRunbook, exchangeID, w.TargetHoldID)
	case errors.Is(err, exchangeunwind.ErrTargetNotReleased):
		return fmt.Sprintf("INCOMPLETE: exchange %s is unwound. Inventory did not confirm the release of its target hold %s, "+
			"so this command does not know if that capacity is free. Fix the reason and run the same command again: it reads "+
			"the owner first, and a repeated release is safe. Do not return the capacity by hand. If the error stays, give "+
			"the case to the platform owner. "+unwindRunbook, exchangeID, w.TargetHoldID)
	case errors.Is(err, store.ErrExchangeMoneyMoved):
		movement := "a completed refund for the downgrade"
		if w.DeltaAmount > 0 {
			movement = "a capture for the upgrade charge"
		}
		return fmt.Sprintf("REFUSED: payments has %s of exchange %s (recorded difference %+d %s). This command did not unwind "+
			"the exchange and compensates nobody. "+unwindRunbook, movement, exchangeID, w.DeltaAmount, w.Currency)
	case errors.Is(err, store.ErrExchangeSettling):
		return fmt.Sprintf("REFUSED: a settlement for exchange %s is IN FLIGHT — it has "+
			"passed inventory's finalize and may be moving money right now. Nothing was "+
			"changed. Wait and re-run five minutes after the last attempt. If this stays "+
			"longer, another attempt has marked the exchange; a retry of the buyer's request can "+
			"still complete it, so investigate before forcing anything.\n", exchangeID)
	case errors.Is(err, exchangeunwind.ErrMoneyIndeterminate):
		return fmt.Sprintf("REFUSED: payments could not give a clean answer for exchange %s, "+
			"so whether money moved is UNKNOWN. Nothing was changed. Fix the reason payments "+
			"could not answer and run this again — do not treat an unanswered question as a no.\n",
			exchangeID)
	}
	return ""
}

// unwindExchange removes a wedged exchange's binding, so that it no longer blocks the source order.
//
// Usage: commerce unwind-exchange <organizer-id> <exchange-id> <reason>
//
// The reason is required and recorded durably: it is the only part of the record a later
// reader cannot reconstruct, since everything else — what the exchange was, what it was
// worth, whether it had a basis — is captured automatically from the row before it is
// deleted.
//
// This does NOT compensate money. It refuses outright when payments' own records say a
// provider movement exists, and refuses equally when payments cannot be asked. A charged
// buyer with a terminal target claim is a state this command reports and declines to
// resolve, because choosing between refunding them and re-selling them a target is a
// product decision nobody has taken. See docs/development.md.
func unwindExchange(args []string) error {
	// Every argument case refused BEFORE sql.Open, which is the contract
	// recovery_operations_test.go states for an operator subcommand: the arg-validation
	// test must need no database.
	if len(args) != 3 {
		return errors.New("usage: commerce unwind-exchange <organizer-id> <exchange-id> <reason>")
	}
	org, err := uuid.Parse(args[0])
	if err != nil {
		return fmt.Errorf("organizer id: %w", err)
	}
	exchangeID, err := uuid.Parse(args[1])
	if err != nil {
		return fmt.Errorf("exchange id: %w", err)
	}
	if strings.TrimSpace(args[2]) == "" {
		return errors.New("a reason is required: it is the only part of the record a later reader cannot reconstruct")
	}
	// Every setting is checked before the database is opened, because the no-basis and zero-delta
	// branches change Commerce without a payments request, and the release of the target comes last.
	// The order is the one record-refund-outcome uses: URL, token, DSN.
	paymentsURL, err := serviceBaseURL("PAYMENTS_URL")
	if err != nil {
		return err
	}
	// The dedicated credential, never the shared one (TKT-595): payments refuses the shared token.
	token, err := runtimecfg.PaymentsTokenFromEnv()
	if err != nil {
		return err
	}
	inventoryURL, err := serviceBaseURL("INVENTORY_URL")
	if err != nil {
		return err
	}
	internalToken, err := runtimecfg.InternalTokenFromEnv()
	if err != nil {
		return err
	}
	dsn, err := requiredDatabaseURL()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), operatorDBTimeout)
	defer cancel()
	db, err := openOperatorDB(dsn)
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer func() { _ = db.Close() }()

	svc := exchangeunwind.New(db, exchangeunwind.NewHTTPPayments(paymentsURL, token, paymentsEvidenceTimeout),
		exchangeunwind.NewHTTPInventory(inventoryURL, internalToken, paymentsEvidenceTimeout))
	w, evidence, err := svc.Unwind(ctx, org, exchangeID, args[2])
	if err != nil {
		fmt.Fprint(os.Stderr, unwindRefusal(exchangeID, w, err))
		return err
	}
	if w.SourceOrderID == uuid.Nil {
		fmt.Fprintf(os.Stderr, "exchange %s was already unwound. Its target hold is released.\n", exchangeID)
		return nil
	}
	fmt.Fprintf(os.Stderr, "exchange %s unwound (money evidence: %s). The binding is gone: it no longer "+
		"blocks a refund of the source order %s, or another exchange with a NEW idempotency key. The target hold "+
		"is released, and the source line's capacity was never released, so nothing is oversold.\n",
		exchangeID, evidence, w.SourceOrderID)
	return nil
}
