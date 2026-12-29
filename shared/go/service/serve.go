package service

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"
)

// Consumers runs each consumer until it ends and gives their results. The channel has a slot for each one, so no result
// waits for a reader.
//
// It also logs each real failure at once. Serve looks at the results only until the process stops, so without this line
// an error that arrives later would leave no trace (TKT-122).
func Consumers(ctx context.Context, log *slog.Logger, runs ...func(context.Context) error) <-chan error {
	results := make(chan error, len(runs))
	for _, run := range runs {
		go func() {
			err := run(ctx)
			if !causedByStop(ctx, err) {
				log.ErrorContext(ctx, "consumer stopped with an error", "err", err)
			}
			results <- err
		}()
	}
	return results
}

// Serve listens until the server fails, a consumer fails or ctx ends, and returns the error that the process must exit
// with. When ctx ends, the requests in flight get 10 seconds. A service without consumers gives nil.
func Serve(ctx context.Context, log *slog.Logger, server *http.Server, consumers <-chan error) error {
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	log.InfoContext(ctx, "listening", "addr", server.Addr)
	return await(ctx, failed, consumers, server.Shutdown)
}

// await is separate from Serve, because a test needs two branches that are ready at the same time.
func await(ctx context.Context, server, consumers <-chan error, shutdown func(context.Context) error) error {
	select {
	case err := <-server:
		return err
	case err := <-consumers:
		// At a stop, this branch and ctx.Done are ready together, and select takes one at random. A consumer that ended
		// because we asked for it is no failure: without this check, half of the clean stops exited non-zero (TKT-98).
		if !causedByStop(ctx, err) {
			return err
		}
	case <-ctx.Done():
	}
	// Both branches come here at a stop, and either can leave a real failure in the channel, for example a deleted durable
	// (ADR-017). It must still decide the exit status, so take everything that has arrived.
	//
	// This does not wait for a consumer that is still running. A stop must not depend on a consumer that hangs, and the
	// status of a stop that an operator asked for feeds nothing (ADR-034, "The shutdown drain stays a snapshot").
	for arrived := true; arrived; {
		select {
		case err := <-consumers:
			if !causedByStop(ctx, err) {
				return err
			}
		default:
			arrived = false
		}
	}
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return shutdown(stop)
}

// causedByStop reports whether a consumer ended because the process stops.
//
// ctx must have ended: a cancellation while the process runs is a failure. The kind of the error decides, and not its
// text, because a cancellation can come from a catalog call or from NATS during the start. A terminated consumer does not
// wrap context.Canceled (durableconsumer.Wait), so it is never hidden here. A consumer that ends without an error is no
// failure either, but it still stops the process.
func causedByStop(ctx context.Context, err error) bool {
	return err == nil || (ctx.Err() != nil && errors.Is(err, context.Canceled))
}
