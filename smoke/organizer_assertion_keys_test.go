//go:build smoke

package smoke_test

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestCommerceHoldsOnlyTheOrganizerAssertionPublicKey is TKT-287 COS5.
//
// The asymmetric assertion is only a boundary while commerce cannot MINT one: a
// commerce compromise must be able to verify catalog's organizer assertions and
// forge none. That holds exactly as long as catalog's signing seed never reaches
// commerce's environment, so this reads the environment the RUNNING commerce
// container actually received (docker inspect), not compose.yaml's text — an
// override file or a shared anchor that leaked the seed would show here and
// nowhere else.
//
// Mutation that is evidence: add CATALOG_ORGANIZER_ASSERTION_SIGNING_KEY to
// commerce's environment in compose.yaml (or to the shared &go-env anchor) and
// this fails on both the name and the value.
func TestCommerceHoldsOnlyTheOrganizerAssertionPublicKey(t *testing.T) {
	seed := os.Getenv("SMOKE_CATALOG_ORGANIZER_ASSERTION_SEED")
	if seed == "" {
		t.Fatal("SMOKE_CATALOG_ORGANIZER_ASSERTION_SEED is not set: scripts/stack-env.sh exports it")
	}
	env := containerEnv(t, "commerce")
	if !strings.HasPrefix(env["COMMERCE_ORGANIZER_ASSERTION_PUBLIC_KEYS"], "catalog-org/") {
		t.Fatalf("commerce has no organizer-assertion public keyring; it cannot verify the staff operations")
	}
	for name, value := range env {
		// Names only in messages: the seed is a secret even in a throwaway stack.
		if name == "CATALOG_ORGANIZER_ASSERTION_SIGNING_KEY" || name == "CATALOG_ORGANIZER_ASSERTION_KEY" {
			t.Errorf("commerce's environment carries %s — it could mint assertions for any organizer", name)
		}
		if strings.Contains(value, seed) {
			t.Errorf("commerce's environment variable %s contains catalog's organizer-assertion signing seed", name)
		}
	}
}

// Payments opens its surface with its own credential. The shared token opens the internal surfaces of the other
// services, so a compromised Payments must not hold it, under any name.
func TestPaymentsDoesNotHoldTheSharedInternalToken(t *testing.T) {
	shared := os.Getenv("INTERNAL_SERVICE_TOKEN")
	if shared == "" {
		t.Fatal("INTERNAL_SERVICE_TOKEN is not set: scripts/stack-env.sh exports it")
	}
	if containerEnv(t, "commerce")["INTERNAL_SERVICE_TOKEN"] != shared {
		t.Fatal("commerce does not hold the shared token of this stack, so its absence from payments proves nothing")
	}
	for name, value := range containerEnv(t, "payments") {
		if name == "INTERNAL_SERVICE_TOKEN" || strings.Contains(value, shared) {
			t.Errorf("payments' environment variable %s holds the shared internal token", name)
		}
	}
}

// containerEnv is the environment that the running container of a service received.
func containerEnv(t *testing.T, service string) map[string]string {
	t.Helper()
	var list []string
	if err := json.Unmarshal([]byte(inspect(t, fmt.Sprintf("%s-%s-1", project, service), "{{json .Config.Env}}")), &list); err != nil {
		t.Fatalf("decode %s container env: %v", service, err)
	}
	env := map[string]string{}
	for _, kv := range list {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	return env
}
