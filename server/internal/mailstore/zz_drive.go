package mailstore

// zz_drive.go (Drive): the file link check that "Save to Drive" uses.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// AuthorizeLinkFile is the check of a sent file for Drive: the file of link linkID, for a member who sent the
// message that carries it (the rule of RevokeLink); ErrNotFound for anyone else. The public link's download has
// no user, so this is the only per-user rule a file link has.
func (s *Store) AuthorizeLinkFile(ctx context.Context, workspaceID, userID, linkID id.ID) (files.AuthorizedAttachment, error) {
	membershipID, err := s.MailMembership(ctx, workspaceID, userID)
	if err != nil {
		return files.AuthorizedAttachment{}, err
	}
	attachment := files.AuthorizedAttachment{MediaType: "application/octet-stream"}
	var deletedAt sql.NullInt64
	err = s.database.Pool().QueryRowContext(ctx,
		"SELECT l.filename, b.storage_key, b.deleted_at FROM mail_file_links l "+
			"JOIN mail_outbound o ON o.id = l.outbound_id "+
			"JOIN attachment_blobs b ON b.id = l.blob_id "+
			"WHERE l.id = $1 AND l.workspace_id = $2 AND o.membership_id = $3",
		linkID.String(), workspaceID.String(), membershipID.String()).
		Scan(&attachment.DisplayName, &attachment.StorageKey, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return files.AuthorizedAttachment{}, ErrNotFound
	}
	if err != nil {
		return files.AuthorizedAttachment{}, err
	}
	attachment.Deleted = deletedAt.Valid
	return attachment, nil
}
