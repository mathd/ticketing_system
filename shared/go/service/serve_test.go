package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// races is the iteration count for the both-branches-ready cases. The defect
// TKT-98 fixes is probabilistic — Go picks uniformly among ready select cases —
// so a single iteration passes half the time by luck. 200 makes an unfixed
// select passing the whole loop a 2^-200 event, which is the difference between
// a test that observes the bug and a test that flakes around it.
const races = 200

// The state a SIGTERM actually produces: the signal context is canceled and a
// consumer's Run tail has already unwound into consumerErr with its
// context.Canceled-wrapped error, so two branches are ready at once. Before
// TKT-98 this exited non-zero on roughly half of clean shutdowns.
func TestAwaitIgnoresCancellationRace(t *testing.T) {
	for i := 0; i < races; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		consumerErr := make(chan error, 1)
		consumerErr <- fmt.Errorf("consumer stopped: %w", context.Canceled)
		var shutdownRan bool
		shutdown := func(context.Context) error { shutdownRan = true; return nil }

		if err := await(ctx, make(chan error, 1), consumerErr, shutdown); err != nil {
			t.Fatalf("await returned %q, want nil (iteration %d)", err, i)
		}
		if !shutdownRan {
			t.Fatalf("clean shutdown never reached srv.Shutdown (iteration %d)", i)
		}
	}
}

// The other half of the contract: filtering cancellation must not become
// swallowing. A consumer that died of something real still takes the process
// down, and so does a context.Canceled that did not come from our own signal.
func TestAwaitReturnsRealConsumerFailure(t *testing.T) {
	// The shape durableconsumer.WaitWithCause returns when a durable disappears:
	// failure that most needs to survive this filter.
	durableGone := errors.New("access-ticket-issuer: consume context closed (durable deleted)")

	tests := []struct {
		name     string
		canceled bool
		err      error
	}{
		// Both branches ready, so this one is the reason the signal branch
		// drains consumerErr instead of shutting down on whichever won.
		{"real failure landing during shutdown", true, durableGone},
		{"real failure while running", false, durableGone},
		{"cancellation not caused by our shutdown", false, fmt.Errorf("consumer stopped: %w", context.Canceled)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < races; i++ {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				if tc.canceled {
					cancel()
				}

				consumerErr := make(chan error, 1)
				consumerErr <- tc.err
				shutdown := func(context.Context) error {
					t.Errorf("shut down cleanly on a consumer failure (iteration %d)", i)
					return nil
				}

				if err := await(ctx, make(chan error, 1), consumerErr, shutdown); !errors.Is(err, tc.err) {
					t.Fatalf("await returned %v, want %v (iteration %d)", err, tc.err, i)
				}
			}
		})
	}
}

// The topology of Access: two consumers sharing one channel. When one
// unwinds on cancellation and the other dies of something real, the real one
// must decide the exit code — whichever order they land in, and whichever
// branch select happens to take. This is why Consumers makes a slot per
// producer: at capacity 1 the second failure blocks on the send and nothing can
// observe it (ai-review R1).
func TestAwaitPrefersRealFailureOverCancellation(t *testing.T) {
	durableGone := errors.New("access-slot-policy: consume context closed (durable deleted)")
	canceled := fmt.Errorf("consumer stopped: %w", context.Canceled)

	orders := map[string][]error{
		"cancellation queued first": {canceled, durableGone},
		"real failure queued first": {durableGone, canceled},
	}

	for name, queued := range orders {
		t.Run(name, func(t *testing.T) {
			for i := 0; i < races; i++ {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()

				// Capacity 2 — one slot per producer, as Consumers makes it.
				consumerErr := make(chan error, len(queued))
				for _, err := range queued {
					consumerErr <- err
				}
				shutdown := func(context.Context) error {
					t.Errorf("exited clean while a consumer had really failed (iteration %d)", i)
					return nil
				}

				if err := await(ctx, make(chan error, 1), consumerErr, shutdown); !errors.Is(err, durableGone) {
					t.Fatalf("await returned %v, want %v (iteration %d)", err, durableGone, i)
				}
			}
		})
	}
}

// Pins the branch the fix does not touch, so the split from Serve is
// shown to be behavior-preserving rather than assumed to be.
func TestAwaitReturnsServerError(t *testing.T) {
	bindFailed := errors.New("listen tcp :8080: bind: address already in use")

	srvErr := make(chan error, 1)
	srvErr <- bindFailed
	shutdown := func(context.Context) error {
		t.Error("shut down cleanly on a server failure")
		return nil
	}

	err := await(context.Background(), srvErr, make(chan error, 1), shutdown)
	if !errors.Is(err, bindFailed) {
		t.Fatalf("await returned %v, want %v", err, bindFailed)
	}
}

// A service without consumers gives a nil channel, which never delivers.
func TestAwaitWithoutConsumersStopsCleanly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	stopped := false
	if err := await(ctx, make(chan error, 1), nil, func(ctx context.Context) error {
		stopped = ctx.Err() == nil // the stop needs its own time: the signal context has ended
		return nil
	}); err != nil || !stopped {
		t.Errorf("await = %v, stopped with a live context = %t", err, stopped)
	}
}

func TestConsumersKeepsEachResultAndLogsOnlyRealFailures(t *testing.T) {
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, nil))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	results := Consumers(ctx, log,
		func(context.Context) error { return errors.New("durable deleted") },
		func(ctx context.Context) error { return fmt.Errorf("consumer stopped: %w", ctx.Err()) })
	// Nobody reads until both have ended, so a missing slot would block one of them.
	for deadline := time.Now().Add(5 * time.Second); len(results) < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d result(s) arrived, want 2", len(results))
		}
	}
	if got := logged.String(); strings.Count(got, "level=ERROR") != 1 || !strings.Contains(got, "durable deleted") {
		t.Errorf("log = %q, want only the deleted durable", got)
	}
}

// The request in flight gets its answer, and the process then ends without an error.
func TestServeFinishesTheRequestInFlight(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	arrived := make(chan struct{})
	ctx, stop := context.WithCancel(context.Background())
	server := &http.Server{Addr: addr, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(arrived)
			<-ctx.Done()
			time.Sleep(50 * time.Millisecond)
		}
		_, _ = w.Write([]byte("done"))
	})}
	ended := make(chan error, 1)
	go func() { ended <- Serve(ctx, slog.New(slog.DiscardHandler), server, nil) }()
	get := func(path string) (string, error) {
		resp, err := http.Get("http://" + addr + path)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		return string(body), err
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := get("/"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	type answer struct {
		body string
		err  error
	}
	slow := make(chan answer, 1)
	go func() { body, err := get("/slow"); slow <- answer{body, err} }()
	<-arrived
	stop()
	if got := <-slow; got.err != nil || got.body != "done" {
		t.Errorf("request in flight = %q err=%v", got.body, got.err)
	}
	if err := <-ended; err != nil {
		t.Errorf("Serve = %v, want nil", err)
	}
}
