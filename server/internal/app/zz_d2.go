package app

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// A guest who accepts an invitation joins its private channels (D2 calls, D6 implements).
func init() {
	register(func(m *Mount) error {
		store := chat.NewStore(m.DB)
		hooks.JoinInvitedChannels = func(ctx context.Context, tx *sql.Tx, workspaceID, invitationID, userID id.ID,
			now timestamp.Millis) (func(ctx context.Context), error) {
			emitted, err := store.JoinInvitedChannels(ctx, tx, workspaceID, invitationID, userID, now)
			var conflict *chat.ConflictError
			if errors.As(err, &conflict) {
				return nil, hooks.ErrInvitationChannelsGone
			}
			if err != nil || len(emitted) == 0 {
				return nil, err
			}
			// Publishing the chat events: a failure only costs the sockets a resync.
			return func(ctx context.Context) {
				events := make([]live.NewEvent, len(emitted))
				for i, event := range emitted {
					events[i] = event.Live()
				}
				if _, err := live.Of(m.DB).Publish(ctx, workspaceID, events); err != nil {
					slog.Warn("chat events of an accepted invitation", "error", err.Error())
				}
			}, nil
		}
		return nil
	})
}
