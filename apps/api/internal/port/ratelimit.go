package port

import (
	"context"
	"time"
)

// RateLimiter (P3-10) caps actions per account per platform per hour, enforced
// by the BE before a job is published (PRD F6.4: IG 30/hr/account, Threads
// 15/hr/account). The point is account safety: a burst that exceeds a
// platform's per-account tolerance is what gets a session flagged, so the
// scheduler refuses to publish rather than letting the worker discover the
// limit by being blocked.
type RateLimiter interface {
	// Allow consumes one unit from the account's hourly budget on the platform
	// if the window allows it. Returns allowed=true and a zero retryAfter when
	// the action may proceed; allowed=false with the time until the window
	// resets when the budget is spent.
	Allow(ctx context.Context, accountID, platform string, limit int, window time.Duration) (allowed bool, retryAfter time.Duration, err error)
}
