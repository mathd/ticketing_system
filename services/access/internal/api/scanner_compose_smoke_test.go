//go:build smoke

package api

import (
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"ticketing/shared/runtimecfg"
)

// TKT-557 (COS-4): what Compose actually gives Access and the gateway. The
// base file and the smoke file set are rendered with dummy values and an
// EMPTY env file, so no developer .env or shell value leaks in. Each rendered
// value then goes through the same configuration check the processes run.

var composeFileSets = map[string][]string{
	"base":  {"compose.yaml"},
	"smoke": {"compose.yaml", "compose.direct-ports.yaml", "compose.onsale-load.yaml", "compose.smoke-cadence.yaml", "compose.smoke.yaml"},
}

var requiredComposeVar = regexp.MustCompile(`\$\{([A-Z][A-Z0-9_]*):?\?`)

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "compose.yaml")); err != nil {
		t.Fatalf("repository root not found from the test directory: %v", err)
	}
	return root
}

type renderedService struct {
	Environment map[string]*string `json:"environment"`
}

// renderCompose renders files with an empty env file. shellEnv holds the only
// operator values the render sees, as if exported in the shell.
func renderCompose(t *testing.T, root string, files []string, shellEnv map[string]string) map[string]renderedService {
	t.Helper()
	required := map[string]bool{}
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range requiredComposeVar.FindAllStringSubmatch(string(raw), -1) {
			required[m[1]] = true
		}
	}
	envFile := filepath.Join(t.TempDir(), "empty.env")
	if err := os.WriteFile(envFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"compose", "-p", "tkt557-render-check", "--env-file", envFile}
	for _, f := range files {
		args = append(args, "-f", filepath.Join(root, f))
	}
	args = append(args, "config", "--format", "json")
	cmd := exec.Command("docker", args...)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	for _, name := range []string{"DOCKER_HOST", "DOCKER_CONFIG", "DOCKER_CONTEXT"} {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	names := make([]string, 0, len(required))
	for name := range required {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cmd.Env = append(cmd.Env, name+"=dummy-"+strings.ToLower(name))
	}
	for name, value := range shellEnv {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if exitErr, ok := err.(*exec.ExitError); ok { //nolint:errorlint // exec reports stderr by this concrete type
			stderr = string(exitErr.Stderr)
		}
		t.Fatalf("docker compose config %v: %v\n%s", files, err, stderr)
	}
	var rendered struct {
		Services map[string]renderedService `json:"services"`
	}
	if err := json.Unmarshal(out, &rendered); err != nil {
		t.Fatalf("decode rendered config: %v", err)
	}
	return rendered.Services
}

func envValue(t *testing.T, services map[string]renderedService, service, name string) string {
	t.Helper()
	s, ok := services[service]
	if !ok {
		t.Fatalf("service %s is not in the rendered config", service)
	}
	v, ok := s.Environment[name]
	if !ok || v == nil {
		t.Fatalf("%s has no %s", service, name)
	}
	return *v
}

// gatewayStartupCheck runs the gateway's startup configuration checks in the
// order buildGateway runs them (TKT-336, A2): its own HTTP resolver, the
// TKT-557 write floor, then the proxy budget.
func gatewayStartupCheck(t *testing.T, writeTimeout, proxyTimeout string) error {
	t.Helper()
	t.Setenv("HTTP_WRITE_TIMEOUT", writeTimeout)
	t.Setenv("GATEWAY_PROXY_TIMEOUT", proxyTimeout)
	config, err := runtimecfg.GatewayHTTPFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := config.RequireWriteTimeoutAtLeast(30 * time.Second); err != nil {
		return err
	}
	_, err = runtimecfg.GatewayProxyTimeoutFromEnv(config.WriteTimeout)
	return err
}

// TKT-557 and TKT-336 (D9, A2): Access keeps the shared 30s write default and
// the gateway gets 35s write and a 30s proxy budget. A shared override reaches
// both processes. Each rendered value goes through the checks the process
// runs at startup: 29s is refused by both, and 30s is accepted by Access and
// refused by the gateway because its default proxy budget is not below it.
func TestComposeGivesAccessAndTheGatewayTheirTimeouts(t *testing.T) {
	root := repoRoot(t)
	for setName, files := range composeFileSets {
		for _, tc := range []struct {
			name                       string
			shellEnv                   map[string]string
			accessWrite                string
			accessRefused              bool
			gatewayWrite, gatewayProxy string
			gatewayRefusal             string
		}{
			{name: "defaults", accessWrite: "30s", gatewayWrite: "35s", gatewayProxy: "30s"},
			{name: "shared write 29s", shellEnv: map[string]string{"HTTP_WRITE_TIMEOUT": "29s"},
				accessWrite: "29s", accessRefused: true, gatewayWrite: "29s", gatewayProxy: "30s",
				gatewayRefusal: "HTTP_WRITE_TIMEOUT must be at least 30s"},
			{name: "shared write 30s", shellEnv: map[string]string{"HTTP_WRITE_TIMEOUT": "30s"},
				accessWrite: "30s", gatewayWrite: "30s", gatewayProxy: "30s",
				gatewayRefusal: "GATEWAY_PROXY_TIMEOUT (30s) must be less than HTTP_WRITE_TIMEOUT (30s)"},
			{name: "write 45s proxy 40s", shellEnv: map[string]string{"HTTP_WRITE_TIMEOUT": "45s", "GATEWAY_PROXY_TIMEOUT": "40s"},
				accessWrite: "45s", gatewayWrite: "45s", gatewayProxy: "40s"},
		} {
			t.Run(setName+" "+tc.name, func(t *testing.T) {
				services := renderCompose(t, root, files, tc.shellEnv)

				accessWrite := envValue(t, services, "access", "HTTP_WRITE_TIMEOUT")
				if accessWrite != tc.accessWrite {
					t.Fatalf("access HTTP_WRITE_TIMEOUT = %q, want %q", accessWrite, tc.accessWrite)
				}
				t.Setenv("HTTP_WRITE_TIMEOUT", accessWrite)
				config, err := runtimecfg.HTTPFromEnv()
				if err != nil {
					t.Fatal(err)
				}
				err = config.RequireWriteTimeoutAtLeast(30 * time.Second)
				if tc.accessRefused != (err != nil) {
					t.Fatalf("access %s: refused=%v, want %v (%v)", accessWrite, err != nil, tc.accessRefused, err)
				}

				gatewayWrite := envValue(t, services, "gateway", "HTTP_WRITE_TIMEOUT")
				gatewayProxy := envValue(t, services, "gateway", "GATEWAY_PROXY_TIMEOUT")
				if gatewayWrite != tc.gatewayWrite || gatewayProxy != tc.gatewayProxy {
					t.Fatalf("gateway HTTP_WRITE_TIMEOUT=%q GATEWAY_PROXY_TIMEOUT=%q, want %q and %q",
						gatewayWrite, gatewayProxy, tc.gatewayWrite, tc.gatewayProxy)
				}
				err = gatewayStartupCheck(t, gatewayWrite, gatewayProxy)
				switch {
				case tc.gatewayRefusal == "" && err != nil:
					t.Fatalf("gateway write %s proxy %s refused: %v", gatewayWrite, gatewayProxy, err)
				case tc.gatewayRefusal != "" && (err == nil || !strings.Contains(err.Error(), tc.gatewayRefusal)):
					t.Fatalf("gateway write %s proxy %s: err = %v, want %q", gatewayWrite, gatewayProxy, err, tc.gatewayRefusal)
				}
			})
		}
	}
}

// All three Access database URLs render with an explicit, final
// sslmode=disable and no effective TLS. The exact rendered form is also the
// "compose form" case of the Access command's own DSN test.
func TestComposeAccessDatabaseURLsAreExplicitDisable(t *testing.T) {
	root := repoRoot(t)
	for setName, files := range composeFileSets {
		t.Run(setName, func(t *testing.T) {
			services := renderCompose(t, root, files, nil)
			want := "postgres://access:dummy-access_db_password@postgres:5432/access?sslmode=disable"
			for _, service := range []string{"access-migrate", "access-lifecycle-backfill", "access"} {
				dsn := envValue(t, services, service, "DATABASE_URL")
				if dsn != want {
					t.Fatalf("%s DATABASE_URL = %q, want %q", service, dsn, want)
				}
				u, err := url.Parse(dsn)
				if err != nil {
					t.Fatal(err)
				}
				modes := u.Query()["sslmode"]
				if len(modes) == 0 || modes[len(modes)-1] != "disable" {
					t.Fatalf("%s: final explicit sslmode = %v, want disable", service, modes)
				}
				t.Setenv("PGSSLMODE", "require")
				cfg, err := pgx.ParseConfig(dsn)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.TLSConfig != nil || len(cfg.Fallbacks) != 0 {
					t.Fatalf("%s: the rendered URL enables TLS or a fallback", service)
				}
			}
		})
	}
}
