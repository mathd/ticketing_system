package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ticketing/shared/cmdline"
)

func TestReportNamesTheServiceAndTheCommand(t *testing.T) {
	failed := errors.New("no database")
	for want, result := range map[string]cmdline.Result{
		"":                               {Name: "migrate"},
		"catalog: no database\n":         {Err: failed, ExitCode: 1},
		"catalog migrate: no database\n": {Name: "migrate", Err: failed, ExitCode: 1},
	} {
		var out bytes.Buffer
		if report(&out, "catalog", result); out.String() != want {
			t.Errorf("%+v printed %q, want %q", result, out.String(), want)
		}
	}
}

func TestHealthcheckProbesItsPathOnThePort(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PORT", address.Port())
	if got := Addr(); got != ":"+address.Port() {
		t.Errorf("Addr = %q, want the PORT", got)
	}
	if ready, live := Healthcheck("/readyz")(), Healthcheck("/healthz")(); ready != 0 || live != 1 {
		t.Errorf("healthcheck = %d for a 200 and %d for a 503, want 0 and 1", ready, live)
	}
	server.Close()
	if got := Healthcheck("/readyz")(); got != 1 {
		t.Errorf("healthcheck of a stopped service = %d, want 1", got)
	}
	t.Setenv("PORT", "")
	if got := Addr(); got != ":8080" {
		t.Errorf("Addr without a PORT = %q, want :8080", got)
	}
}

func TestMigrateSaysWhichStepFailed(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://the-database")
	broken := errors.New("broken")
	open := func(dsn string) (*sql.DB, error) {
		if dsn != "postgres://the-database" {
			t.Errorf("opened %q", dsn)
		}
		return sql.OpenDB(nil), nil
	}
	for _, tc := range []struct {
		name    string
		open    func(string) (*sql.DB, error)
		migrate error
		want    string
	}{
		{"open", func(string) (*sql.DB, error) { return nil, broken }, nil, "open db: broken"},
		{"migrate", open, broken, "migrate: broken"},
		{"none", open, nil, ""},
	} {
		err := Migrate(tc.open, func(ctx context.Context, db *sql.DB) error {
			if _, limited := ctx.Deadline(); !limited || db == nil {
				t.Errorf("%s: a migration needs a deadline and a database", tc.name)
			}
			return tc.migrate
		})()
		if got := text(err); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func text(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestConfigFromEnvNamesWhatIsInvalid(t *testing.T) {
	if _, err := ConfigFromEnv(); err != nil {
		t.Fatalf("the defaults = %v", err)
	}
	for variable, want := range map[string]string{
		"HTTP_READ_TIMEOUT":                   "http configuration: ",
		"OPENAPI_RESPONSE_VALIDATION_ENABLED": "response validation configuration: ",
		"DB_MAX_OPEN_CONNS":                   "database configuration: ",
	} {
		t.Run(variable, func(t *testing.T) {
			t.Setenv(variable, "nonsense")
			if _, err := ConfigFromEnv(); err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("%s=nonsense gives %v, want %q", variable, err, want)
			}
		})
	}
}

func TestTheHealthChecksAskTheirDependency(t *testing.T) {
	down := errors.New("down")
	if err := DBCheck(pinger{down}).Probe(); !errors.Is(err, down) {
		t.Errorf("db check = %v", err)
	}
	if err := DBCheck(pinger{nil}).Probe(); err != nil {
		t.Errorf("db check = %v", err)
	}
	for connected, fails := range map[bool]bool{true: false, false: true} {
		if err := NATSCheck(func() bool { return connected }).Probe(); (err != nil) != fails {
			t.Errorf("nats check with connected=%t = %v", connected, err)
		}
	}
}

type pinger struct{ err error }

func (p pinger) PingContext(ctx context.Context) error {
	if _, limited := ctx.Deadline(); !limited {
		return errors.New("a ping needs a deadline")
	}
	return p.err
}
