package main

import (
	"bytes"
	"database/sql"
	"strings"
	"testing"

	"github.com/google/uuid"

	store "ticketing/services/commerce/internal/store"
)

func TestRequeueReportsEachEventAndItsCause(t *testing.T) {
	event := store.RequeuedEvent{EventID: uuid.New(), OrderID: uuid.New(), Subject: "platform.commerce.order.completed",
		LastError: sql.NullString{String: "nats: timeout", Valid: true}}
	var out, info bytes.Buffer
	printRequeued(&out, &info, []store.RequeuedEvent{event})
	if want := "event=" + event.EventID.String() + " order=" + event.OrderID.String() + " subject=platform.commerce.order.completed last_error=nats: timeout\n"; out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
	if !strings.Contains(info.String(), "1 event(s)") {
		t.Errorf("summary = %q, want the count", info.String())
	}

	out.Reset()
	info.Reset()
	printRequeued(&out, &info, nil)
	if out.String() != "no dead-lettered events\n" || info.Len() != 0 {
		t.Errorf("empty output = %q and %q", out.String(), info.String())
	}
}

// pgx reads an empty connection string as the PG* defaults of the shell, which can name another database.
func TestRequeueRequiresADatabase(t *testing.T) {
	t.Setenv("DATABASE_URL", " ")
	if err := requeueDeadLetteredEvents(); err == nil || !strings.Contains(err.Error(), "DATABASE_URL is required") {
		t.Errorf("error = %v, want a refusal of the empty DATABASE_URL", err)
	}
}
