package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"ticketing/services/commerce/internal/exchangeunwind"
	store "ticketing/services/commerce/internal/store"
)

// TKT-255. Argument and environment validation for the wedged-exchange commands, asserted
// without a database and without payments.
//
// WHAT THESE CAN AND CANNOT PROVE, written down because getting it wrong cost two rewrites.
// recovery_operations_test.go frames its equivalents as proving validation happens "before
// sql.Open is reached". That framing does not survive contact with the driver: `sql.Open`
// with pgx NEVER errors and never connects — it stores a DSN and returns a pool, resolving
// the connection on first use. So no arrangement of DATABASE_URL makes a check placed after
// it behave differently from one placed before, and a test claiming to pin that ordering
// cannot fail. Two attempts here did exactly that before the reason was found.
//
// What these tests DO prove is the contract that actually matters to an operator: every bad
// invocation is refused with an error naming the specific thing that was wrong, and no
// database or payments service is required to get that answer. That is what makes the
// commands usable during an incident, and it is falsifiable — delete a check and its case
// goes red.
//
// The ordering claims are asserted by observation rather than by error text.
// TestUnwindExchangeRefusesInvalidConfiguration counts TCP connections to a listener the test
// owns, and TestUnwindExchangeValidCommandReachesTheDatabase shows that the listener sees a valid
// command. For the configuration checks of unwind-exchange and record-refund-outcome, the tests
// also observe calls to openOperatorDB (countOpens, refuseOpens). That does see a check placed
// after the open, which the connection counter cannot (TKT-595).

func TestListWedgedExchangesRefusesArguments(t *testing.T) {
	err := listWedgedExchanges([]string{"unexpected"})
	if err == nil {
		t.Fatal("list-wedged-exchanges accepted an argument it takes none of")
	}
	if !strings.Contains(err.Error(), "usage:") {
		t.Fatalf("err = %v, want a usage error", err)
	}
}

func TestUnwindExchangeRefusesWrongArity(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"only-an-org"},
		{"org", "exchange"},
		{"org", "exchange", "reason", "extra"},
	} {
		err := unwindExchange(args)
		if err == nil {
			t.Fatalf("unwind-exchange accepted %d argument(s)", len(args))
		}
		if !strings.Contains(err.Error(), "usage:") {
			t.Fatalf("args %v: err = %v, want a usage error", args, err)
		}
	}
}

// The two ids are refused SEPARATELY and each error names which one was wrong.
//
// One case per id rather than one case for "a malformed id": an operator running this during
// an incident is copying two uuids off a listing, and "exchange id: invalid UUID" sends them
// to the right column while a generic message sends them to both.
func TestUnwindExchangeRefusesEachMalformedIDDistinguishably(t *testing.T) {
	good := uuid.New().String()

	err := unwindExchange([]string{"not-a-uuid", good, "a reason"})
	if err == nil {
		t.Fatal("unwind-exchange accepted a malformed organizer id")
	}
	if !strings.Contains(err.Error(), "organizer id") {
		t.Fatalf("err = %v, want the error to name the organizer id", err)
	}

	// The organizer id is VALID here, so the organizer check cannot be what refused — which
	// is what makes this a test of the exchange-id check rather than of the first one again.
	err = unwindExchange([]string{good, "not-a-uuid", "a reason"})
	if err == nil {
		t.Fatal("unwind-exchange accepted a malformed exchange id")
	}
	if !strings.Contains(err.Error(), "exchange id") {
		t.Fatalf("err = %v, want the error to name the exchange id", err)
	}
}

// A blank reason is refused before anything else is touched.
//
// Both ids are valid, so this is genuinely the reason check refusing and not an earlier one
// short-circuiting it.
func TestUnwindExchangeRefusesABlankReasonBeforeConnecting(t *testing.T) {
	org, exchangeID := uuid.New().String(), uuid.New().String()
	for _, reason := range []string{"", "   ", "\t\n"} {
		err := unwindExchange([]string{org, exchangeID, reason})
		if err == nil {
			t.Fatalf("unwind-exchange accepted a blank reason %q", reason)
		}
		if !strings.Contains(err.Error(), "reason is required") {
			t.Fatalf("reason %q: err = %v, want the reason error", reason, err)
		}
	}
}

// Payments configuration is required, and each unusable setting is named before the database.
//
// The unwind's whole purpose is to refuse unless payments' own records say no money moved, so a
// command with no way to ask payments cannot do its job. It must say which setting is wrong
// rather than fail later with something that reads like a payments outage. The credential is
// the dedicated one, validated as payments validates it (TKT-595): payments refuses the shared
// token, a short one and one equal to the shared one. The no-basis and zero-delta branches
// change Commerce without a payments request, so the check must come before the database.
//
// The dial counter is the ordering half: it observes what the command DID (whether it reached
// the database at all) rather than what it returned. Each row changes one setting of an
// otherwise valid configuration.
func TestUnwindExchangeRefusesInvalidConfiguration(t *testing.T) {
	const unusablePaymentsURLError = "PAYMENTS_URL must be an absolute http or https base URL with a host name, " +
		"a port in 1-65535 if any, and no query or fragment"
	dials := listenForDials(t)
	payments, calls := recordingDependency(t)
	args := []string{uuid.New().String(), uuid.New().String(), "a reason"}
	for _, tc := range []struct {
		name, env, value, want string
	}{
		{"PAYMENTS_INTERNAL_TOKEN unset with a valid shared token", "PAYMENTS_INTERNAL_TOKEN", "", missingPaymentsTokenError},
		{"PAYMENTS_INTERNAL_TOKEN of 31 bytes", "PAYMENTS_INTERNAL_TOKEN", strings.Repeat("p", 31), shortPaymentsTokenError},
		{"PAYMENTS_INTERNAL_TOKEN equal to the shared token", "PAYMENTS_INTERNAL_TOKEN", abandonInternalToken, equalPaymentsTokenError},
		{"PAYMENTS_URL empty", "PAYMENTS_URL", "", "PAYMENTS_URL is required"},
		{"PAYMENTS_URL with a query", "PAYMENTS_URL", "http://payments:8080?x=1", unusablePaymentsURLError},
		{"PAYMENTS_URL with a bare fragment delimiter", "PAYMENTS_URL", "http://payments:8080#", unusablePaymentsURLError},
		{"PAYMENTS_URL without a host name", "PAYMENTS_URL", "http://:8080", unusablePaymentsURLError},
		{"INVENTORY_URL empty", "INVENTORY_URL", "", "INVENTORY_URL is required"},
		{"INTERNAL_SERVICE_TOKEN unset", "INTERNAL_SERVICE_TOKEN", "", "INTERNAL_SERVICE_TOKEN required: no default is shipped, run `make up` once to generate a local credential"},
		{"DATABASE_URL empty", "DATABASE_URL", "", "DATABASE_URL is required: an empty value would select the shell's PostgreSQL defaults"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validOperatorSettings(t, payments)
			t.Setenv(tc.env, tc.value)
			refuseOpens(t)
			before, beforeCalls := settled(dials), calls()
			err := unwindExchange(args)
			if err == nil || err.Error() != tc.want {
				t.Errorf("with %s=%q: err = %v, want %q", tc.env, tc.value, err, tc.want)
			}
			if n := settled(dials) - before; n != 0 {
				t.Errorf("with %s=%q the command reached the database %d time(s): the configuration check ran "+
					"too late, and an operator learns about it only after the command has done real work", tc.env, tc.value, n)
			}
			if n := calls() - beforeCalls; n != 0 {
				t.Errorf("with %s=%q the command reached payments %d time(s)", tc.env, tc.value, n)
			}
		})
	}
}

// A valid invocation does reach the database: the refusals above are refusals of THOSE settings,
// and the counter can see a connection.
func TestUnwindExchangeValidCommandReachesTheDatabase(t *testing.T) {
	dials := listenForDials(t)
	opens := countOpens(t)
	payments, calls := recordingDependency(t)
	validOperatorSettings(t, payments)
	err := unwindExchange([]string{uuid.New().String(), uuid.New().String(), "a reason"})
	if err == nil {
		t.Fatal("the command succeeded against a listener that closes every connection")
	}
	if n := opens(); n != 1 {
		t.Fatalf("a valid command opened the database %d time(s), want 1 (err=%v)", n, err)
	}
	if n := settled(dials); n == 0 {
		t.Fatalf("a valid command never reached the database (err=%v)", err)
	}
	if n := calls(); n != 0 {
		t.Fatalf("the command called payments before it could read the exchange (%d requests)", n)
	}
}

// refuseOpens fails the test when the command opens the database. It opens nothing itself: with an
// empty DATABASE_URL the real opener would use the PostgreSQL defaults of the shell.
func refuseOpens(t *testing.T) {
	t.Helper()
	original := openOperatorDB
	t.Cleanup(func() { openOperatorDB = original })
	openOperatorDB = func(string) (*sql.DB, error) {
		t.Error("openOperatorDB was called before the configuration was refused")
		return nil, errors.New("this test opens no database")
	}
}

// listenForDials points DATABASE_URL at a socket this test owns and returns a function
// reporting how many times something connected to it.
//
// Connections are accepted and immediately closed. pgx then fails its startup handshake,
// which is fine: the count is the observable, not the outcome.
// countOpens counts the database opens of unwind-exchange and record-refund-outcome. pgx opens
// lazily, so the dial counter cannot see a check that runs after sql.Open and before the first
// query; this counter can (TKT-595 R1-1). The real opener still runs.
func countOpens(t *testing.T) func() int {
	t.Helper()
	original := openOperatorDB
	t.Cleanup(func() { openOperatorDB = original })
	var mu sync.Mutex
	var n int
	openOperatorDB = func(dsn string) (*sql.DB, error) {
		mu.Lock()
		n++
		mu.Unlock()
		return original(dsn)
	}
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

func listenForDials(t *testing.T) func() int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var n int
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			n++
			mu.Unlock()
			_ = c.Close()
		}
	}()

	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", "postgres://u:p@127.0.0.1:"+port+"/db?sslmode=disable&connect_timeout=2")
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// Every bad argument is refused with an error naming the thing that was wrong, and no
// database or payments service is needed to get that answer.
//
// The dial counter is asserted here too: with payments fully configured, a bad ARGUMENT must
// still stop the command before it reaches the store. That is the falsifiable part — move
// any of these four checks below the store call and the count goes to one.
func TestUnwindExchangeRefusesEveryBadArgumentWithoutReachingTheDatabase(t *testing.T) {
	dials := listenForDials(t)
	t.Setenv("PAYMENTS_URL", "http://payments.invalid")
	t.Setenv("INTERNAL_SERVICE_TOKEN", abandonInternalToken)
	t.Setenv("PAYMENTS_INTERNAL_TOKEN", abandonPaymentsToken)

	good := uuid.New().String()
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"arity", []string{"one"}, "usage:"},
		{"organizer id", []string{"nope", good, "a reason"}, "organizer id"},
		{"exchange id", []string{good, "nope", "a reason"}, "exchange id"},
		{"blank reason", []string{good, good, "   "}, "reason is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := unwindExchange(tc.args)
			if err == nil {
				t.Fatalf("args %v were accepted", tc.args)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}

	if err := listWedgedExchanges([]string{"unexpected"}); err == nil ||
		!strings.Contains(err.Error(), "usage:") {
		t.Errorf("list-wedged-exchanges err = %v, want a usage error", err)
	}
	if n := dials(); n != 0 {
		t.Errorf("a bad argument reached the database %d time(s). Argument validation has to "+
			"refuse before the store is called, or an operator who mistyped a uuid during an "+
			"incident waits on a connection to find out", n)
	}
}

// An absent hold renders distinguishably from a zero one in the listing.
//
// The same distinction `nullableField` draws for the recovery listing, and it carries real
// meaning here: `target_hold=<none>` says the exchange never recorded a basis and therefore
// never reached payments, while a zero uuid would read as a hold that exists and is empty.
func TestNullableUUIDDistinguishesAbsentFromZero(t *testing.T) {
	if got := nullableUUID(uuid.Nil); got != "<none>" {
		t.Fatalf("the zero uuid rendered as %q, want <none>", got)
	}
	id := uuid.New()
	if got := nullableUUID(id); got != id.String() {
		t.Fatalf("a real hold rendered as %q, want %s", got, id)
	}
}

func TestCommandRegistryInvokesEveryCommerceCallback(t *testing.T) {
	var invoked string
	var capturedArgs []string
	withoutArgs := func(name string) func() error {
		return func() error { invoked = name; return nil }
	}
	withArgs := func(name string) func([]string) error {
		return func(args []string) error {
			invoked = name
			capturedArgs = append([]string(nil), args...)
			return nil
		}
	}
	callbacks := commandCallbacks{
		migrate: withoutArgs("migrate"), healthcheck: func() int { invoked = "healthcheck"; return 7 },
		enrolReseller: withArgs("enrol-reseller"), revokeReseller: withArgs("revoke-reseller"),
		listResellers: withArgs("list-resellers"), listParked: withArgs("list-parked"),
		unparkOrder: withArgs("unpark-order"), listWedgedExchanges: withArgs("list-wedged-exchanges"),
		unwindExchange: withArgs("unwind-exchange"), recordRefundOutcome: withArgs("record-refund-outcome"),
		listSettledUnswitchedExchanges: withArgs("list-settled-unswitched-exchanges"),
		abandonExchange:                withArgs("abandon-exchange"),
		requeueDeadLetteredEvents:      withoutArgs("requeue-dead-lettered-events"),
	}
	registry := commandRegistry(callbacks)
	names := []string{
		"migrate", "healthcheck", "enrol-reseller", "revoke-reseller", "list-resellers",
		"list-parked", "unpark-order", "list-wedged-exchanges", "unwind-exchange", "record-refund-outcome",
		"list-settled-unswitched-exchanges", "abandon-exchange", "requeue-dead-lettered-events",
	}
	withArgsCommands := map[string]bool{
		"enrol-reseller": true, "revoke-reseller": true, "list-resellers": true,
		"list-parked": true, "unpark-order": true, "list-wedged-exchanges": true,
		"unwind-exchange": true, "record-refund-outcome": true,
		"list-settled-unswitched-exchanges": true, "abandon-exchange": true,
	}
	if len(registry) != len(names) {
		t.Fatalf("registry has %d commands, test names %d", len(registry), len(names))
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			invoked = ""
			capturedArgs = nil
			var args []string
			if withArgsCommands[name] {
				args = []string{name, "tail-arg-1", "tail-arg-2"}
			} else {
				args = []string{name}
			}
			got := execute(args, callbacks, func() error {
				t.Fatal("server ran after a command was selected")
				return nil
			})
			wantExit := 0
			if name == "healthcheck" {
				wantExit = 7
			}
			if got.Name != name || got.Err != nil || got.ExitCode != wantExit {
				t.Fatalf("dispatch result = %+v, want %s with exit %d", got, name, wantExit)
			}
			if invoked != name {
				t.Fatalf("invoked %q, want %q", invoked, name)
			}
			if withArgsCommands[name] {
				if len(capturedArgs) != 2 || capturedArgs[0] != "tail-arg-1" || capturedArgs[1] != "tail-arg-2" {
					t.Fatalf("captured args = %v, want [tail-arg-1 tail-arg-2]", capturedArgs)
				}
			}
		})
	}
}

// Each refusal of unwind-exchange sends the operator to another place, so each one has its own text (TKT-255, TKT-699). The
// rows have the full text: no text may say how much capacity is free, or tell an operator to return it by hand.
func TestEachUnwindRefusalHasItsMessage(t *testing.T) {
	const runbook = "See \"Wedged exchange operator unwind\" in the order recovery runbook.\n"
	id := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	hold := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	notReleased := func(cause error) error {
		return fmt.Errorf("%w (hold %s): %w", exchangeunwind.ErrTargetNotReleased, hold, cause)
	}
	for _, tc := range []struct {
		name  string
		delta int64
		err   error
		want  string
	}{
		{"kept", 1000, fmt.Errorf("%w (hold %s)", exchangeunwind.ErrTargetKept, hold),
			"KEPT: exchange 11111111-1111-1111-1111-111111111111 is unwound. Its target hold 22222222-2222-2222-2222-222222222222 " +
				"belongs to another reservation, so it was not released. Do not run this command again, and do not release the hold " +
				"or return its capacity by hand. Stop and give the case to the platform owner. " + runbook},
		{"incomplete_owner_unread", 1000, notReleased(fmt.Errorf("%w: %w", exchangeunwind.ErrTargetOwnerUnread, errors.New("connection reset"))),
			"INCOMPLETE: exchange 11111111-1111-1111-1111-111111111111 is unwound. Commerce could not read which reservation owns its " +
				"target hold 22222222-2222-2222-2222-222222222222, so this command did not ask inventory to release it. Fix the " +
				"database read and run the same command again: it reads the owner first. Do not return the capacity by hand. " + runbook},
		{"incomplete_refused", 1000, notReleased(fmt.Errorf("%w of hold %s", exchangeunwind.ErrReleaseRefused, hold)),
			"INCOMPLETE: exchange 11111111-1111-1111-1111-111111111111 is unwound. Inventory refused (409) to release its target hold " +
				"22222222-2222-2222-2222-222222222222, and this command did not change capacity. A repeat gets the same answer. Do " +
				"not return the capacity by hand. Stop and give the case to the platform owner. " + runbook},
		{"incomplete_unconfirmed", 1000, notReleased(errors.New("connection refused")),
			"INCOMPLETE: exchange 11111111-1111-1111-1111-111111111111 is unwound. Inventory did not confirm the release of its target " +
				"hold 22222222-2222-2222-2222-222222222222, so this command does not know if that capacity is free. Fix the reason " +
				"and run the same command again: it reads the owner first, and a repeated release is safe. Do not return the " +
				"capacity by hand. If the error stays, give the case to the platform owner. " + runbook},
		{"money_moved_upgrade", 1000, fmt.Errorf("%w: %s", store.ErrExchangeMoneyMoved, id),
			"REFUSED: payments has a capture for the upgrade charge of exchange 11111111-1111-1111-1111-111111111111 (recorded " +
				"difference +1000 EUR). This command did not unwind the exchange and compensates nobody. " + runbook},
		{"money_moved_downgrade", -800, fmt.Errorf("%w: %s", store.ErrExchangeMoneyMoved, id),
			"REFUSED: payments has a completed refund for the downgrade of exchange 11111111-1111-1111-1111-111111111111 (recorded " +
				"difference -800 EUR). This command did not unwind the exchange and compensates nobody. " + runbook},
		{"in_flight", 1000, fmt.Errorf("%w: %s", store.ErrExchangeSettling, id),
			"REFUSED: a settlement for exchange 11111111-1111-1111-1111-111111111111 is IN FLIGHT — it has passed inventory's finalize " +
				"and may be moving money right now. Nothing was changed. Wait and re-run five minutes after the last " +
				"attempt. If this stays longer, another attempt has marked the exchange; a retry of the buyer's request can still " +
				"complete it, so investigate before forcing anything.\n"},
		{"indeterminate", 1000, fmt.Errorf("%w for %s", exchangeunwind.ErrMoneyIndeterminate, id),
			"REFUSED: payments could not give a clean answer for exchange 11111111-1111-1111-1111-111111111111, so whether money moved " +
				"is UNKNOWN. Nothing was changed. Fix the reason payments could not answer and run this again — do not treat an " +
				"unanswered question as a no.\n"},
		{"anything_else", 1000, store.ErrExchangeSettled, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := store.WedgedExchange{ID: id, TargetHoldID: hold, DeltaAmount: tc.delta, Currency: "EUR"}
			if got := unwindRefusal(id, w, tc.err); got != tc.want {
				t.Errorf("text = %q\nwant   %q", got, tc.want)
			}
		})
	}
}
