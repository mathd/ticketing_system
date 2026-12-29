package pgtest

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

// recorder stops the goroutine as testing.T does, and keeps the message.
type recorder struct {
	testing.TB
	skipped, failed string
}

func (r *recorder) Helper() {}
func (r *recorder) Skipf(format string, args ...any) {
	r.skipped = fmt.Sprintf(format, args...)
	runtime.Goexit()
}
func (r *recorder) Fatalf(format string, args ...any) {
	r.failed = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func schemaWith(t *testing.T, value string) *recorder {
	t.Helper()
	t.Setenv("PGTEST_URL", value)
	r := &recorder{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Schema(r, "PGTEST_URL")
	}()
	<-done
	return r
}

func TestSchemaSkipsWithoutADatabase(t *testing.T) {
	if r := schemaWith(t, ""); r.skipped != "PGTEST_URL is not set" || r.failed != "" {
		t.Fatalf("skipped = %q, failed = %q", r.skipped, r.failed)
	}
}

func TestSchemaDoesNotPrintThePassword(t *testing.T) {
	r := schemaWith(t, "postgres://user:secret@host:notaport/db")
	if r.failed == "" || strings.Contains(r.failed, "secret") {
		t.Fatalf("failed = %q, want a message without the password", r.failed)
	}
}
