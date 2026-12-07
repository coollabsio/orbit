package pagefiles

// zz_d9a_notion.go (D9a Notion import): create a page file from bytes.

import (
	"bytes"
	"context"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// CreateFromBytes stores bytes the server already holds (a file the Notion import downloaded) as a file of the
// page, acting as actorID. It goes through the same path as an HTTP upload: the configured size limit, file-name
// validation, content sniffing (the stored mime_type is detected, never declared), blob dedup, and the page access
// check. Records page.file_added.
func (s *Store) CreateFromBytes(ctx context.Context, workspaceID, pageID, actorID id.ID, fileName string,
	data []byte, requestID string) (PageFile, error) {
	if err := s.AuthorizeUpload(ctx, workspaceID, pageID, actorID); err != nil {
		return PageFile{}, err
	}
	staged, err := s.uploads.Stage(ctx, workspaceID, actorID, fileName, bytes.NewReader(data))
	if err != nil {
		return PageFile{}, err
	}
	file, err := s.Finalize(ctx, workspaceID, pageID, actorID, staged, requestID)
	if err != nil {
		_ = s.uploads.Discard(ctx, staged)
	}
	return file, err
}
