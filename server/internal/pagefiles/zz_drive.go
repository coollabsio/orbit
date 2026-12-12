package pagefiles

// zz_drive.go (Drive): the page file check that "Save to Drive" uses.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// AuthorizeDownload is the check of a page file download, for a file Drive saves: ErrNotFound unless actorID may
// read the page that holds the file.
func (s *Store) AuthorizeDownload(ctx context.Context, workspaceID, fileID, actorID id.ID) (files.AuthorizedAttachment, error) {
	var page string
	err := s.db.Pool().QueryRowContext(ctx, "SELECT page_id FROM page_files WHERE id = $1 AND workspace_id = $2",
		fileID, workspaceID).Scan(&page)
	if errors.Is(err, sql.ErrNoRows) {
		return files.AuthorizedAttachment{}, ErrNotFound
	}
	if err != nil {
		return files.AuthorizedAttachment{}, err
	}
	pageID, err := id.Parse(page)
	if err != nil {
		return files.AuthorizedAttachment{}, ErrNotFound
	}
	return s.authorizedFile(ctx, workspaceID, pageID, fileID, actorID)
}
