package chat

// stickers.go: custom stickers, the named images of a workspace, sent as a
// message of their own. The image is an attachment blob, as the emoji are; stickers from before 0046 keep their
// bytes in the database until the background mover moves them.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// StickerMaxBytes is the largest accepted sticker image.
	StickerMaxBytes      = 512 * 1024
	maxStickers          = 100
	stickerNameMinChars  = 2
	stickerNameMaxChars  = 30
	stickerManagerDetail = "Only workspace owners and admins can add and delete stickers."
)

type CustomStickerRecord struct {
	ID id.ID `json:"id"`
	// 2 to 30 characters, as its author typed it. Unique in the workspace whatever the case.
	Name string `json:"name"`
	// A GIF.
	Animated bool `json:"animated"`
	// Same-origin image path. The image of an id never changes.
	URL       string           `json:"url"`
	CreatedBy id.ID            `json:"created_by"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// cleanStickerName: trimmed, then 2 to 30 characters, none of them a control character.
func cleanStickerName(name string) (string, error) {
	name = strings.TrimFunc(name, unicode.IsSpace)
	count := utf8.RuneCountInString(name)
	if count < stickerNameMinChars || count > stickerNameMaxChars || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", invalid("name")
	}
	return name, nil
}

// requireStickerSlot: the workspace has room for one more sticker and none has this name. The comparison ignores
// the case (lower()).
func requireStickerSlot(ctx context.Context, q db.Querier, workspaceID id.ID, name string) error {
	var (
		count int64
		taken db.Flag
	)
	if err := q.QueryRowContext(ctx,
		"SELECT COUNT(*), COALESCE(MAX(CASE WHEN lower(name) = lower($1) THEN 1 ELSE 0 END), 0) "+
			"FROM custom_stickers WHERE workspace_id = $2", name, workspaceID).Scan(&count, &taken); err != nil {
		return err
	}
	if taken {
		return ErrStickerNameTaken
	}
	if count >= maxStickers {
		return ErrStickerLimit
	}
	return nil
}

// loadSticker is the sticker of a new message: it must be one of the workspace.
func loadSticker(ctx context.Context, q db.Querier, workspaceID, stickerID id.ID) (*StickerRecord, error) {
	var name string
	err := q.QueryRowContext(ctx, "SELECT name FROM custom_stickers WHERE id = $1 AND workspace_id = $2",
		stickerID, workspaceID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &StickerRecord{ID: stickerID, Name: name, URL: stickerImageURL(workspaceID, stickerID)}, nil
}

// ListStickers is the stickers of the workspace by name, for every member.
func (s *Store) ListStickers(ctx context.Context, workspaceID, actorID id.ID) ([]CustomStickerRecord, error) {
	if _, err := loadActor(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT id, name, mime_type, created_by, created_at FROM custom_stickers "+
			"WHERE workspace_id = $1 ORDER BY lower(name)", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []CustomStickerRecord{}
	for rows.Next() {
		var (
			record    CustomStickerRecord
			mimeType  string
			createdAt int64
		)
		if err := rows.Scan(&record.ID, &record.Name, &mimeType, &record.CreatedBy, &createdAt); err != nil {
			return nil, err
		}
		record.Animated = mimeType == "image/gif"
		record.URL = stickerImageURL(workspaceID, record.ID)
		record.CreatedAt = timestamp.FromMillis(createdAt)
		list = append(list, record)
	}
	return list, rows.Err()
}

// AuthorizeSticker succeeds for a chat manager of the live workspace. Run before reading an upload body;
// CreateSticker checks again in its transaction.
func (s *Store) AuthorizeSticker(ctx context.Context, workspaceID, actorID id.ID) error {
	return s.managerOf(ctx, s.db.Pool(), workspaceID, actorID, stickerManagerDetail)
}

// CreateSticker adds a sticker. mimeType is what the caller read from the bytes.
func (s *Store) CreateSticker(ctx context.Context, workspaceID, actorID id.ID, name, mimeType string,
	image []byte) (*Written[CustomStickerRecord], error) {
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return nil, err
	}
	defer finalization.Close()
	// The checks run before the bytes are stored, so a refused request stores nothing, and again in the
	// transaction, which decides.
	if err := s.AuthorizeSticker(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	name, err = cleanStickerName(name)
	if err != nil {
		return nil, err
	}
	if len(image) == 0 || len(image) > StickerMaxBytes {
		return nil, invalid("file")
	}
	if err := requireStickerSlot(ctx, s.db.Pool(), workspaceID, name); err != nil {
		return nil, err
	}
	prepared, err := finalization.PrepareBytes(ctx, workspaceID, image)
	if err != nil {
		return nil, err
	}
	now, err := databaseNow(ctx, s.db)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.managerOf(ctx, tx, workspaceID, actorID, stickerManagerDetail); err != nil {
		return nil, err
	}
	if err := requireStickerSlot(ctx, tx, workspaceID, name); err != nil {
		return nil, err
	}
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return nil, err
	}
	stickerID := id.New()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO custom_stickers (id, workspace_id, name, mime_type, blob_id, created_by, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7)",
		stickerID, workspaceID, name, mimeType, blob.ID, actorID, now); err != nil {
		return nil, err
	}
	e := &events{}
	e.workspace(StickersChanged{})
	return finish(ctx, tx, e, CustomStickerRecord{
		ID:        stickerID,
		Name:      name,
		Animated:  mimeType == "image/gif",
		URL:       stickerImageURL(workspaceID, stickerID),
		CreatedBy: actorID,
		CreatedAt: now,
	})
}

// DeleteSticker deletes a sticker. Messages that were sent with it keep its id.
func (s *Store) DeleteSticker(ctx context.Context, workspaceID, actorID, stickerID id.ID) (*Written[struct{}], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.managerOf(ctx, tx, workspaceID, actorID, stickerManagerDetail); err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM custom_stickers WHERE id = $1 AND workspace_id = $2",
		stickerID, workspaceID)
	if err != nil {
		return nil, err
	}
	if deleted, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if deleted == 0 {
		return nil, ErrNotFound
	}
	e := &events{}
	e.workspace(StickersChanged{})
	return finish(ctx, tx, e, struct{}{})
}

// StickerImage is the image of a sticker, for every member of its workspace.
func (s *Store) StickerImage(ctx context.Context, workspaceID, actorID, stickerID id.ID) (*storedImage, error) {
	return s.image(ctx, "custom_stickers", workspaceID, actorID, stickerID)
}
