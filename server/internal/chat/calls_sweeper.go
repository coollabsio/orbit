package chat

// calls_sweeper.go: the call sweeper (run_call_sweeper). Every server runs it; each call is settled in its own
// transaction, so two servers that sweep together agree.

import (
	"context"
	"log/slog"
	"time"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// sweepEvery is how often the sweeper looks for rings that timed out and devices that dropped out.
const sweepEvery = 5 * time.Second

// RunCallSweeper ends rings after RingMillis, drops devices without a heartbeat for StaleMillis, and ends calls
// that nobody is in, every 5 s until ctx ends. A failed round (a lock timeout, the database away) is retried on
// the next one: it never stops the server.
func RunCallSweeper(ctx context.Context, database *db.Database) error {
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if err := SweepCalls(ctx, database); err != nil && ctx.Err() == nil {
			if db.IsTransientLockError(err) {
				slog.Info("call sweep waits for the next round", "error", err.Error())
			} else {
				slog.Warn("call sweep", "error", err.Error())
			}
		}
	}
}

// SweepCalls is one round of the sweeper. A call that fails is logged and left for the next round; the error is
// the one of finding the calls.
func SweepCalls(ctx context.Context, database *db.Database) error {
	h := &routes{store: NewStore(database), hub: live.Of(database)}
	now := timestamp.Now()
	if err := h.store.deleteOldCallSignals(ctx, now); err != nil {
		slog.Warn("old call signals", "error", err.Error())
	}
	found, err := h.store.callsToSweep(ctx, now)
	if err != nil {
		return err
	}
	for _, call := range found {
		workspaceID, callID := call[0], call[1]
		// No member did this; the sweep changes no unread counters, so the actor only fills the slot.
		written, _, err := publish(ctx, h, workspaceID, callID, func(ctx context.Context) (*Written[callSignals], error) {
			return h.store.sweepCall(ctx, workspaceID, callID, now)
		})
		if err != nil {
			slog.Warn("call sweep", "error", err.Error(), "call", callID.String())
			continue
		}
		h.sendCallSignals(workspaceID, written.Value, nil)
	}
	return nil
}
