package hooks

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Hooks that the workspaces package (D2) calls.

// ErrInvitationChannelsGone is JoinInvitedChannels' error when every channel of a guest invitation was archived,
// made public or deleted after it was sent (a conflict: "The invitation has no open channel left.").
var ErrInvitationChannelsGone = errors.New("the invitation has no open channel left")

// ErrChatNotPorted is the default JoinInvitedChannels' error for an invitation that names channels.
var ErrChatNotPorted = errors.New("joining the channels of an invitation needs the chat package")

// JoinInvitedChannels puts a guest who accepted its invitation into the invitation's channels that are still
// private and open, inside tx, with a `join` row in each, as adding a member does.
// publish, when not nil, sends the chat events to the live sockets;
// the caller calls it after the commit, under the workspace's live write lock. Set by the chat package (D6).
//
// The default handles an invitation without open channels as the chat package does (a guest invitation is then
// ErrInvitationChannelsGone) and refuses one with channels (ErrChatNotPorted).
var JoinInvitedChannels = func(ctx context.Context, tx *sql.Tx, workspaceID, invitationID, userID id.ID,
	now timestamp.Millis) (publish func(ctx context.Context), err error) {
	var channels int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workspace_invitation_conversations i "+
		"JOIN chat_conversations c ON c.id = i.conversation_id "+
		"WHERE i.invitation_id = $1 AND c.kind = 'private' AND c.archived_at IS NULL", invitationID).Scan(&channels); err != nil {
		return nil, err
	}
	if channels != 0 {
		return nil, ErrChatNotPorted
	}
	var guest db.Flag
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM workspace_invitations WHERE id = $1 AND role = 'guest')",
		invitationID).Scan(&guest); err != nil {
		return nil, err
	}
	if guest {
		return nil, ErrInvitationChannelsGone
	}
	return nil, nil
}

// PurgeTaskInTx deletes a task forever inside tx: its attachment references, the duplicates that pointed at it
// get their status back, and its blobs that nothing else references are queued for deletion. It returns how many
// references and blobs went. The workspace retention purge calls it. Set by the tasks
// package (D3); the default fails, so retention stops before it deletes tasks wrongly.
var PurgeTaskInTx = func(ctx context.Context, tx *sql.Tx, taskID id.ID, now timestamp.Millis) (references, blobs uint64, err error) {
	return 0, 0, errors.New("hooks.PurgeTaskInTx is not set (tasks package)")
}

// CancelSubscriptionOnDelete queues, inside the transaction that moves a workspace to the trash, the
// cancellation of its Stripe subscription unless it has ended. Free
// without billing. Set by the billing package (D1).
var CancelSubscriptionOnDelete = func(ctx context.Context, tx *sql.Tx, workspaceID id.ID, now timestamp.Millis) error {
	return nil
}
