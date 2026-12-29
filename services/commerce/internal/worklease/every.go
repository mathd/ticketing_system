package worklease

import (
	"context"
	"time"
)

// Every calls pass at once and then at each interval until ctx ends. The first call does not wait, because the work that
// a stopped process left is overdue at a restart.
func Every(ctx context.Context, interval time.Duration, pass func(context.Context)) {
	pass(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass(ctx)
		}
	}
}
