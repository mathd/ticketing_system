package events

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// failingStream gives one publish error. Every other method panics.
type failingStream struct {
	jetstream.JetStream
	err error
}

func (s failingStream) PublishMsg(context.Context, *nats.Msg, ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	return nil, s.err
}

// Only a refusal of the message itself may lead to the quarantine of a paid order's event (ADR-016). An API
// error has the form that nats.go gives it: the server's error, wrapped.
func TestPublishRawMarksOnlyARejectedMessage(t *testing.T) {
	api := func(code jetstream.ErrorCode, text string) error {
		return fmt.Errorf("nats: %w", &jetstream.APIError{Code: 503, ErrorCode: code, Description: text})
	}
	for _, tc := range []struct {
		name     string
		err      error
		rejected bool
	}{
		{"payload above the server limit", nats.ErrMaxPayload, true},
		{"invalid subject", nats.ErrBadSubject, true},
		{"payload above the stream limit", api(jetstream.JSErrCodeStreamMessageExceedsMaximum, "message size exceeds maximum allowed"), true},

		{"no answer in time", context.DeadlineExceeded, false},
		{"client timeout", nats.ErrTimeout, false},
		{"connection closed", nats.ErrConnectionClosed, false},
		{"no servers", nats.ErrNoServers, false},
		{"no stream", jetstream.ErrNoStreamResponse, false},
		{"stream storage is full", api(10077, "maximum bytes exceeded"), false},
		{"no quorum", api(10008, "JetStream system temporarily unavailable"), false},
		{"publish not permitted", nats.ErrPermissionViolation, false},
		{"unknown cause", errors.New("something new"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (&JetStream{js: failingStream{err: tc.err}}).PublishRaw(context.Background(), SubjectOrderCompleted, uuid.New(), []byte(`{}`))
			if got := errors.Is(err, ErrMessageRejected); got != tc.rejected {
				t.Errorf("rejected = %t, want %t (%v)", got, tc.rejected, err)
			}
			// last_error is all that an operator sees of the cause.
			if !errors.Is(err, tc.err) || !strings.Contains(err.Error(), tc.err.Error()) || !strings.Contains(err.Error(), SubjectOrderCompleted) {
				t.Errorf("error = %v, want the cause and the subject", err)
			}
		})
	}
}
