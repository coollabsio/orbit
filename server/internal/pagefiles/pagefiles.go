// Package pagefiles is the files attached to docs pages:
// editor images and files, and uploaded covers. The bytes go through the shared upload service (size limits,
// content sniffing, per-workspace dedup, quarantine); a page_files row is the page's reference to a blob. Access
// follows the page: a teamspace page's files are readable by every member, a private page's only by its owner,
// and a trashed page's by nobody.
package pagefiles

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// PageFile is a file attached to a page (schema PageFile).
type PageFile struct {
	ID     id.ID `json:"id"`
	PageID id.ID `json:"page_id"`
	// Same-origin download path; usable as an image src, a file link, or the page's cover_url.
	URL      string `json:"url"`
	FileName string `json:"file_name"`
	// Detected from the file's bytes, not taken from the client.
	MimeType  string           `json:"mime_type"`
	SizeBytes uint64           `json:"size_bytes"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

var (
	// ErrNotFound: the page or file is missing, trashed, or not visible to the caller.
	ErrNotFound = errors.New("page file target was not found")
	// ErrLocked: the page is locked; no file can be added until it is unlocked.
	ErrLocked = errors.New("page is locked")
)

// URL is page_file_url: the same-origin download path of a page file.
func URL(workspaceID, pageID, fileID id.ID) string {
	return fmt.Sprintf("/api/v1/workspaces/%s/pages/%s/files/%s", workspaceID, pageID, fileID)
}

// ParseURL is parse_page_file_url: a canonical page file path back into its ids. Anything that is not exactly
// what URL produces (query, fragment, other casing, extra segments) is rejected.
func ParseURL(url string) (workspaceID, pageID, fileID id.ID, ok bool) {
	rest, found := strings.CutPrefix(url, "/api/v1/workspaces/")
	if !found {
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 5 || parts[1] != "pages" || parts[3] != "files" {
		return
	}
	var err error
	if workspaceID, err = id.Parse(parts[0]); err != nil {
		return
	}
	if pageID, err = id.Parse(parts[2]); err != nil {
		return
	}
	if fileID, err = id.Parse(parts[4]); err != nil {
		return
	}
	if URL(workspaceID, pageID, fileID) != url {
		return id.ID{}, id.ID{}, id.ID{}, false
	}
	return workspaceID, pageID, fileID, true
}

// HasFile is page_has_file: whether the page has a file with this id (it validates uploaded covers).
func HasFile(ctx context.Context, q db.Querier, workspaceID, pageID, fileID id.ID) (bool, error) {
	var found db.Flag
	err := q.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM page_files WHERE id = $1 AND page_id = $2 AND "+
		"workspace_id = $3)", fileID, pageID, workspaceID).Scan(&found)
	return bool(found), err
}

// visible: teamspace pages plus the caller's private pages; binds the caller at param.
func visible(param int) string {
	return fmt.Sprintf("(pages.teamspace_id IS NOT NULL OR pages.owner_id = $%d)", param)
}

// Store is PageFileRepository.
type Store struct {
	db      *db.Database
	uploads *files.UploadService
}

func NewStore(database *db.Database, uploads *files.UploadService) *Store {
	return &Store{db: database, uploads: uploads}
}

func (s *Store) Uploads() *files.UploadService { return s.uploads }

// AuthorizeUpload succeeds when actorID may attach files to the page: a member of the live workspace, and the
// page is live and visible to them. Run it before reading an upload body.
func (s *Store) AuthorizeUpload(ctx context.Context, workspaceID, pageID, actorID id.ID) error {
	return requireLivePage(ctx, s.db.Pool(), workspaceID, pageID, actorID)
}

// Finalize turns a staged upload into a file of the page (access is checked again in the same transaction) and
// records page.file_added. The caller discards the staged upload when it fails.
func (s *Store) Finalize(ctx context.Context, workspaceID, pageID, actorID id.ID, upload *files.StagedUpload,
	requestID string) (PageFile, error) {
	if upload.WorkspaceID != workspaceID || upload.OwnerID != actorID {
		return PageFile{}, ErrNotFound
	}
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return PageFile{}, err
	}
	defer finalization.Close()
	if err := s.AuthorizeUpload(ctx, workspaceID, pageID, actorID); err != nil {
		return PageFile{}, err
	}
	prepared, err := finalization.Prepare(ctx, upload)
	if err != nil {
		return PageFile{}, err
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return PageFile{}, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return PageFile{}, err
	}
	defer tx.Rollback()
	if err := requireLivePage(ctx, tx, workspaceID, pageID, actorID); err != nil {
		return PageFile{}, err
	}
	blob, err := finalization.FinalizeBlobInTransaction(ctx, tx, prepared, now)
	if err != nil {
		return PageFile{}, err
	}
	fileID := id.New()
	if upload.SizeBytes > 1<<63-1 {
		return PageFile{}, errors.New("upload size overflows")
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO page_files (id, workspace_id, page_id, blob_id, file_name, "+
		"mime_type, size_bytes, uploaded_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
		fileID, workspaceID, pageID, blob.ID, upload.DisplayName, upload.DetectedMediaType, int64(upload.SizeBytes),
		actorID, now); err != nil {
		return PageFile{}, err
	}
	if err := audit.Record(ctx, tx, workspaceID, audit.Entry{ActorID: &actorID, Action: "page.file_added",
		Outcome: audit.Success, ResourceType: "page", ResourceID: &pageID, RequestID: requestID,
		Metadata: map[string]any{"file_id": fileID}, Now: now}); err != nil {
		return PageFile{}, err
	}
	if err := tx.Commit(); err != nil {
		return PageFile{}, err
	}
	return PageFile{ID: fileID, PageID: pageID, URL: URL(workspaceID, pageID, fileID), FileName: upload.DisplayName,
		MimeType: upload.DetectedMediaType, SizeBytes: upload.SizeBytes, CreatedAt: now}, nil
}

// Download opens a page file for actorID with the shared download safety metadata.
func (s *Store) Download(ctx context.Context, workspaceID, pageID, fileID, actorID id.ID) (*files.BlobDownload, error) {
	download, err := s.uploads.Download(ctx, func(ctx context.Context) (files.AuthorizedAttachment, error) {
		attachment, err := s.authorizedFile(ctx, workspaceID, pageID, fileID, actorID)
		switch {
		case err == nil:
			return attachment, nil
		case errors.Is(err, ErrNotFound):
			return attachment, files.ErrUnauthorized
		}
		return attachment, &files.DatabaseError{Err: err}
	})
	if errors.Is(err, files.ErrUnauthorized) {
		return nil, ErrNotFound
	}
	return download, err
}

func requireLivePage(ctx context.Context, q db.Querier, workspaceID, pageID, actorID id.ID) error {
	var locked db.Flag
	err := q.QueryRowContext(ctx, "SELECT CASE WHEN pages.locked_at IS NULL THEN 0 ELSE 1 END FROM pages "+
		"JOIN workspaces ON workspaces.id = pages.workspace_id "+
		"JOIN memberships ON memberships.workspace_id = pages.workspace_id AND memberships.user_id = $1 "+
		"AND memberships.role <> 'guest' "+
		"WHERE pages.id = $2 AND pages.workspace_id = $3 AND pages.deleted_at IS NULL "+
		"AND workspaces.deleted_at IS NULL AND "+visible(4), actorID, pageID, workspaceID, actorID).Scan(&locked)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return err
	case bool(locked):
		return ErrLocked
	}
	return nil
}

func (s *Store) authorizedFile(ctx context.Context, workspaceID, pageID, fileID, actorID id.ID) (files.AuthorizedAttachment, error) {
	var attachment files.AuthorizedAttachment
	var deletedAt sql.NullInt64
	err := s.db.Pool().QueryRowContext(ctx, "SELECT attachment_blobs.storage_key, attachment_blobs.deleted_at, "+
		"page_files.mime_type, page_files.file_name FROM page_files "+
		"JOIN attachment_blobs ON attachment_blobs.id = page_files.blob_id "+
		"AND attachment_blobs.workspace_id = page_files.workspace_id "+
		"JOIN pages ON pages.id = page_files.page_id AND pages.workspace_id = page_files.workspace_id "+
		"JOIN workspaces ON workspaces.id = page_files.workspace_id "+
		"JOIN memberships ON memberships.workspace_id = page_files.workspace_id AND memberships.user_id = $1 "+
		"AND memberships.role <> 'guest' "+
		"WHERE page_files.id = $2 AND page_files.page_id = $3 AND page_files.workspace_id = $4 "+
		"AND pages.deleted_at IS NULL AND workspaces.deleted_at IS NULL AND "+visible(5),
		actorID, fileID, pageID, workspaceID, actorID).
		Scan(&attachment.StorageKey, &deletedAt, &attachment.MediaType, &attachment.DisplayName)
	if errors.Is(err, sql.ErrNoRows) {
		return attachment, ErrNotFound
	}
	attachment.Deleted = deletedAt.Valid
	return attachment, err
}

// databaseNow is the database clock, so every server agrees on quarantines.
func databaseNow(ctx context.Context, database *db.Database) (timestamp.Millis, error) {
	query := "SELECT CAST(strftime('%s', 'now') AS INTEGER) * 1000 + CAST(substr(strftime('%f', 'now'), 4, 3) AS INTEGER)"
	if database.Backend() == db.Postgres {
		query = "SELECT (EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	}
	var millis int64
	err := database.Pool().QueryRowContext(ctx, query).Scan(&millis)
	return timestamp.Millis(millis), err
}
