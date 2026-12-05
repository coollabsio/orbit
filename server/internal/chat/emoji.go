package chat

// emoji.go: custom emoji, the small named images of a workspace, written :name: in
// a message and as a reaction. The image is an attachment blob, so it goes to S3 with other files; emoji from
// before 0046 keep their bytes in the database until the background mover moves them.

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// EmojiMaxBytes is the largest accepted emoji image.
	EmojiMaxBytes      = 256 * 1024
	maxEmoji           = 200
	emojiNameMinChars  = 2
	emojiNameMaxChars  = 32
	emojiManagerDetail = "Only workspace owners and admins can add and delete emoji."
)

type CustomEmojiRecord struct {
	ID id.ID `json:"id"`
	// 2 to 32 characters of a-z 0-9 _; written :name:.
	Name string `json:"name"`
	// A GIF.
	Animated bool `json:"animated"`
	// Same-origin image path. The image of an id never changes.
	URL       string           `json:"url"`
	CreatedBy id.ID            `json:"created_by"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// storedImage is the stored image of an emoji or a sticker.
type storedImage struct {
	MimeType string
	Bytes    []byte
}

func emojiImageURL(workspaceID, emojiID id.ID) string {
	return "/api/v1/workspaces/" + workspaceID.String() + "/chat/emoji/" + emojiID.String() + "/image"
}

// cleanEmojiName: lower case, then 2 to 32 characters of a-z 0-9 _.
func cleanEmojiName(name string) (string, error) {
	name = asciiLower(name)
	valid := len(name) >= emojiNameMinChars && len(name) <= emojiNameMaxChars
	for i := 0; valid && i < len(name); i++ {
		c := name[i]
		valid = c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_'
	}
	if !valid {
		return "", invalid("name")
	}
	return name, nil
}

// asciiLower lowercases ASCII letters only.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

// requireEmojiSlot: the workspace has room for one more emoji and none is named name.
func requireEmojiSlot(ctx context.Context, q db.Querier, workspaceID id.ID, name string) error {
	var (
		count int64
		taken db.Flag
	)
	if err := q.QueryRowContext(ctx,
		"SELECT COUNT(*), COALESCE(MAX(CASE WHEN name = $1 THEN 1 ELSE 0 END), 0) "+
			"FROM custom_emoji WHERE workspace_id = $2", name, workspaceID).Scan(&count, &taken); err != nil {
		return err
	}
	if taken {
		return ErrEmojiNameTaken
	}
	if count >= maxEmoji {
		return ErrEmojiLimit
	}
	return nil
}

// requireChatManage returns nil when the actor can manage chat, else a forbidden error with detail.
func requireChatManage(actor *policy.Actor, detail string) error {
	if actor.Can(policy.ChatManage) {
		return nil
	}
	return forbidden(detail)
}

func (s *Store) managerOf(ctx context.Context, q db.Querier, workspaceID, actorID id.ID, detail string) error {
	actor, err := loadActor(ctx, q, workspaceID, actorID)
	if err != nil {
		return err
	}
	return requireChatManage(actor, detail)
}

// ListEmoji is the emoji of the workspace by name, for every member.
func (s *Store) ListEmoji(ctx context.Context, workspaceID, actorID id.ID) ([]CustomEmojiRecord, error) {
	if _, err := loadActor(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return nil, err
	}
	rows, err := s.db.Pool().QueryContext(ctx,
		"SELECT id, name, mime_type, created_by, created_at FROM custom_emoji "+
			"WHERE workspace_id = $1 ORDER BY name", workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []CustomEmojiRecord{}
	for rows.Next() {
		var (
			record    CustomEmojiRecord
			mimeType  string
			createdAt int64
		)
		if err := rows.Scan(&record.ID, &record.Name, &mimeType, &record.CreatedBy, &createdAt); err != nil {
			return nil, err
		}
		record.Animated = mimeType == "image/gif"
		record.URL = emojiImageURL(workspaceID, record.ID)
		record.CreatedAt = timestamp.FromMillis(createdAt)
		list = append(list, record)
	}
	return list, rows.Err()
}

// AuthorizeEmoji succeeds for a chat manager of the live workspace. Run before reading an upload body;
// CreateEmoji checks again in its transaction.
func (s *Store) AuthorizeEmoji(ctx context.Context, workspaceID, actorID id.ID) error {
	return s.managerOf(ctx, s.db.Pool(), workspaceID, actorID, emojiManagerDetail)
}

// CreateEmoji adds an emoji. mimeType is what the caller read from the bytes.
func (s *Store) CreateEmoji(ctx context.Context, workspaceID, actorID id.ID, name, mimeType string,
	image []byte) (*Written[CustomEmojiRecord], error) {
	finalization, err := s.uploads.BeginFinalization(ctx)
	if err != nil {
		return nil, err
	}
	defer finalization.Close()
	// The checks run before the bytes are stored, so a refused request stores nothing, and again in the
	// transaction, which decides.
	if err := s.AuthorizeEmoji(ctx, workspaceID, actorID); err != nil {
		return nil, err
	}
	name, err = cleanEmojiName(name)
	if err != nil {
		return nil, err
	}
	if len(image) == 0 || len(image) > EmojiMaxBytes {
		return nil, invalid("file")
	}
	if err := requireEmojiSlot(ctx, s.db.Pool(), workspaceID, name); err != nil {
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
	if err := s.managerOf(ctx, tx, workspaceID, actorID, emojiManagerDetail); err != nil {
		return nil, err
	}
	if err := requireEmojiSlot(ctx, tx, workspaceID, name); err != nil {
		return nil, err
	}
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return nil, err
	}
	emojiID := id.New()
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO custom_emoji (id, workspace_id, name, mime_type, blob_id, created_by, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7)",
		emojiID, workspaceID, name, mimeType, blob.ID, actorID, now); err != nil {
		return nil, err
	}
	e := &events{}
	e.workspace(EmojiChanged{})
	return finish(ctx, tx, e, CustomEmojiRecord{
		ID:        emojiID,
		Name:      name,
		Animated:  mimeType == "image/gif",
		URL:       emojiImageURL(workspaceID, emojiID),
		CreatedBy: actorID,
		CreatedAt: now,
	})
}

// DeleteEmoji deletes an emoji. Messages and reactions that name it keep their :name: text.
func (s *Store) DeleteEmoji(ctx context.Context, workspaceID, actorID, emojiID id.ID) (*Written[struct{}], error) {
	tx, err := s.db.ImmediateTransaction(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.managerOf(ctx, tx, workspaceID, actorID, emojiManagerDetail); err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM custom_emoji WHERE id = $1 AND workspace_id = $2",
		emojiID, workspaceID)
	if err != nil {
		return nil, err
	}
	if deleted, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if deleted == 0 {
		return nil, ErrNotFound
	}
	e := &events{}
	e.workspace(EmojiChanged{})
	return finish(ctx, tx, e, struct{}{})
}

// EmojiImage is the image of an emoji, for every member of its workspace.
func (s *Store) EmojiImage(ctx context.Context, workspaceID, actorID, emojiID id.ID) (*storedImage, error) {
	return s.image(ctx, "custom_emoji", workspaceID, actorID, emojiID)
}

// image reads the image of an emoji or a sticker (table): from the row before 0046, else from the blob store.
func (s *Store) image(ctx context.Context, table string, workspaceID, actorID, imageID id.ID) (*storedImage, error) {
	if _, err := loadActor(ctx, s.db.Pool(), workspaceID, actorID); err != nil {
		return nil, err
	}
	var (
		image      storedImage
		storageKey *string
	)
	err := s.db.Pool().QueryRowContext(ctx,
		"SELECT i.mime_type, i.bytes, b.storage_key FROM "+table+" i "+
			"LEFT JOIN attachment_blobs b ON b.id = i.blob_id WHERE i.id = $1 AND i.workspace_id = $2",
		imageID, workspaceID).Scan(&image.MimeType, &image.Bytes, &storageKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if image.Bytes == nil {
		// A missing blob row is a decode error (500).
		if storageKey == nil {
			return nil, corrupt("image blob")
		}
		if image.Bytes, err = s.uploads.ReadBlob(ctx, *storageKey); err != nil {
			return nil, err
		}
	}
	return &image, nil
}
