package port

import (
	"context"
	"time"
)

// CooldownGate spaces actions for a distributed (account, target) pair.
type CooldownGate interface {
	// Acquire stores the attempt owner until the window ends. False means
	// a prior acquisition still holds the gate.
	Acquire(ctx context.Context, accountID, targetKey, owner string, window time.Duration) (bool, error)
	// Release removes the gate only if owner matches its current holder.
	Release(ctx context.Context, accountID, targetKey, owner string) error
}
