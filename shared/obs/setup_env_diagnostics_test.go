package obs_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"ticketing/shared/obs"
)

// TKT-675 (GHSA-g3pw-h497-xqr9, TKT-668 ai-review finding A1): the OTLP
// exporters and sdk/log must not print a credential from a malformed
// environment value.
//
// Before the update, the exporters print a malformed OTEL_EXPORTER_OTLP_*_HEADERS
// entry, or the full value, in their diagnostics, and sdk/log prints a malformed
// OTEL_BLRP_MAX_QUEUE_SIZE value. This test runs the real obs.Setup in a child
// process with planted tokens in those variables, and reads the child's whole
// output (stdout and stderr together).
//
// A child process is necessary. The SDK internal logger writes through a
// log.New(os.Stderr, ...) that it creates at package init, and the error
// handler writes through log.Print. A capture in this process after init cannot
// see the first sink.
//
// The test has three predicates:
//   - P1: the child ran Setup and shutdown, exited 0, and printed the marker.
//     This stops a vacuous green when the child stops early.
//   - P2: the output names each planted variable. This proves that Setup parsed
//     it, and stops a vacuous green when Setup does not read the variables.
//   - P3: the output contains no planted token. This is the A1 guard.
//
// RESIDUAL (stated narrowly on purpose):
//   - The test covers the four header variables and OTEL_BLRP_MAX_QUEUE_SIZE
//     only. Other diagnostics were read in the pinned module sources and are
//     not executed here:
//       - A malformed endpoint URL or count limit prints only the variable
//         name, not the value.
//       - When the trace or metric exporter cannot read a TLS certificate or
//         key file, it prints the file path.
//       - A non-retryable export failure prints the request URL (scheme, host
//         and path) and the collector response body.
//   - The deployment values outside this repository are unknown. Do not assume
//     that an endpoint path or a collector response holds no secret.
//   - Rotation of a credential that an earlier malformed value exposed is an
//     operator action. This test does not do it.
//   - govulncheck does not know GHSA-g3pw-h497-xqr9, so a clean scan is not
//     evidence. This test is the only executed evidence for the fix.

const setupChildEnv = "TKT675_OBS_SETUP_CHILD"

const setupChildMarker = "TKT675_CHILD_SETUP_RETURNED"

// TestMain is the only TestMain of the obs test binary. When the child
// variable is set, the binary runs obs.Setup and exits; no test runs.
func TestMain(m *testing.M) {
	if os.Getenv(setupChildEnv) == "run" {
		os.Exit(runSetupChild())
	}
	os.Exit(m.Run())
}

func runSetupChild() int {
	_, shutdown, err := obs.Setup(context.Background(), "svc")
	if err != nil {
		fmt.Fprintf(os.Stderr, "child setup error: %v\n", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "child shutdown error: %v\n", err)
	}
	fmt.Fprintf(os.Stderr, "%s\n", setupChildMarker)
	return 0
}

// plantedVar is one environment variable with planted tokens. Each token has
// a distinct hex suffix and no '=', ',' or '%', and is not a substring of
// another token or of a variable name. So in a header value the first token
// stays a valid "k=<token>" pair and the second stays a malformed fragment.
type plantedVar struct {
	name   string
	value  string
	owner  string
	tokens []string
}

var plantedVars = []plantedVar{
	{
		name:   "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		value:  "k=VALIDTRA7c41e9,FRAGTRA3b82d0",
		owner:  "otlptracehttp",
		tokens: []string{"VALIDTRA7c41e9", "FRAGTRA3b82d0"},
	},
	{
		name:   "OTEL_EXPORTER_OTLP_METRICS_HEADERS",
		value:  "k=VALIDMET5e17a3,FRAGMET9d60c2",
		owner:  "otlpmetrichttp",
		tokens: []string{"VALIDMET5e17a3", "FRAGMET9d60c2"},
	},
	{
		name:   "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
		value:  "k=VALIDLOG2a98f4,FRAGLOG6c35b1",
		owner:  "otlploghttp",
		tokens: []string{"VALIDLOG2a98f4", "FRAGLOG6c35b1"},
	},
	{
		name:   "OTEL_EXPORTER_OTLP_HEADERS",
		value:  "k=VALIDGEN8f03d7,FRAGGEN1e74a9",
		owner:  "several exporters",
		tokens: []string{"VALIDGEN8f03d7", "FRAGGEN1e74a9"},
	},
	{
		name:   "OTEL_BLRP_MAX_QUEUE_SIZE",
		value:  "FRAGBLRP4d29e6",
		owner:  "sdk/log",
		tokens: []string{"FRAGBLRP4d29e6"},
	},
}

func TestSetupDiagnosticsPrintNoPlantedOTLPHeaderOrQueueValue(t *testing.T) {
	// A local collector, so shutdown does not dial the default localhost:4318.
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
	// A clean environment: a developer's OTEL_* or OTEL_SDK_DISABLED value
	// cannot reach the child.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		setupChildEnv + "=run",
		"OTEL_EXPORTER_OTLP_ENDPOINT=" + collector.URL,
		"OTEL_EXPORTER_OTLP_INSECURE=true",
	}
	for _, v := range plantedVars {
		cmd.Env = append(cmd.Env, v.name+"="+v.value)
	}
	output, err := cmd.CombinedOutput()
	out := string(output)

	// P1: the child ran and returned.
	if ctx.Err() != nil {
		t.Fatalf("child did not stop within 30s: %v\n%s", ctx.Err(), out)
	}
	if err != nil {
		t.Fatalf("child did not exit 0: %v\n%s", err, out)
	}
	if !strings.Contains(out, setupChildMarker) {
		t.Fatalf("child output does not contain the marker %s:\n%s", setupChildMarker, out)
	}

	// P2: liveness. Setup parsed each planted variable.
	for _, v := range plantedVars {
		if !strings.Contains(out, v.name) {
			t.Errorf("LIVENESS: child output does not name %s", v.name)
		}
	}

	// P3: no planted token in the output.
	for _, v := range plantedVars {
		for _, token := range v.tokens {
			if strings.Contains(out, token) {
				t.Errorf("PRINTED %s from %s (%s)", token, v.name, v.owner)
			}
		}
	}

	t.Logf("child output:\n%s", out)
}
