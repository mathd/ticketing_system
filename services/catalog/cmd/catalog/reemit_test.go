package main

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"ticketing/services/catalog/internal/store"
)

func TestCommandRegistryInvokesEveryCatalogCallback(t *testing.T) {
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
		reemitPolicies: withArgs("reemit-policies"), reemitOrphanPrevention: withArgs("reemit-orphan-prevention"),
		reemitBestAvailableOrdering: withArgs("reemit-best-available-ordering"),
		provisionStaff:              withArgs("provision-staff"), validateRules: withArgs("validate-rules"),
	}
	registry := commandRegistry(callbacks)
	names := []string{
		"migrate", "healthcheck", "reemit-policies", "reemit-orphan-prevention", "reemit-best-available-ordering",
		"provision-staff", "validate-rules",
	}
	withArgsCommands := map[string]bool{
		"reemit-policies": true, "reemit-orphan-prevention": true, "reemit-best-available-ordering": true,
		"provision-staff": true, "validate-rules": true,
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

func perfRow(mode string) store.Performance {
	pubAt := time.Date(2026, 9, 1, 20, 0, 0, 0, time.UTC)
	return store.Performance{
		ID: uuid.New(), EventID: uuid.New(), OrganizerID: uuid.New(),
		Kind: store.KindPerformance, Capacity: 250, PublishedAt: &pubAt,
		ReEntry: store.ReEntryPolicy{Mode: mode},
	}
}

// policyRow is the policies command's candidate row. The re-entry mode
// changes with i, so a runner that rebuilds or drops the policy fails the
// published-row check.
func policyRow(i int) store.Performance {
	modes := []string{"multi", "count_limited", "single"}
	return perfRow(modes[i%len(modes)])
}

// TKT-617: the policy runner's list query, publisher, cursor, stop, count,
// output, error wrapping and cancellation, through the runner the CLI calls.
func TestReemitPoliciesRunner(t *testing.T) { testReemitRunner(t, policiesCommand) }
