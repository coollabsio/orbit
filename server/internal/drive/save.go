package drive

// POST /drive/save: puts a file Orbit already holds (a task or comment attachment, a page file, a chat file, a file
// sent as a mail link, or one part of a mail message) into a drive.
//
// The source is authorized by the check its own download route uses, never by a rule of Drive: a caller who may
// not open the source gets 404. The target follows item create: the editor role on the drive or folder, a live
// folder, MaxDepth, and a name that is made unique among the siblings.
//
// A file that is a blob already (everything but a mail part) becomes a drive item that shares the blob: no bytes
// move and the storage quota does not change. A mail part is cut out of the decrypted raw message before the write
// transaction, stored as a new blob (the quota applies) and referenced by the item in one transaction.

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	instancesettings "github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/pagefiles"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
	"github.com/coollabsio/orbit/server/internal/session"
)

const saveNameLimit = 255

// SourceKind is where a saved file comes from (schema DriveSourceKind).
type SourceKind string

const (
	// An attachment of a task or a task comment; id is the attachment id.
	SourceTaskAttachment SourceKind = "task_attachment"
	// A file of a page; id is the file id.
	SourcePageFile SourceKind = "page_file"
	// A file of a chat message (or one the caller uploaded and has not sent); id is the file id.
	SourceChatFile SourceKind = "chat_file"
	// A file the caller sent as a link in a mail message; id is the file link id.
	SourceMailFile SourceKind = "mail_file"
	// A part of a mail message the caller reads; id is the message id and part_id the attachment id.
	SourceMailPart SourceKind = "mail_part"
)

// UnmarshalText refuses a kind the API does not have.
func (k *SourceKind) UnmarshalText(text []byte) error {
	switch kind := SourceKind(text); kind {
	case SourceTaskAttachment, SourcePageFile, SourceChatFile, SourceMailFile, SourceMailPart:
		*k = kind
		return nil
	}
	return errors.New("unknown source kind")
}

// SaveSource is the file to save (schema DriveSaveSource).
type SaveSource struct {
	Kind SourceKind `json:"kind"`
	ID   id.ID      `json:"id"`
	// For mail_part only: the id of the attachment inside the message id.
	PartID *id.ID `json:"part_id,omitempty"`
}

type saveBody struct {
	Source  SaveSource `json:"source"`
	DriveID id.ID      `json:"drive_id"`
	// null: the drive root.
	ParentID *id.ID `json:"parent_id"`
}

// Saver is "Save to Drive": the stores whose download checks Drive reuses.
type Saver struct {
	uploads     *Uploads
	attachments *attachments.Store
	pages       *pagefiles.Store
	chat        *chat.Store
	mail        *mailstore.Store
}

// NewSaver is Save to Drive into uploads' store. mail may be nil (no mail on this server): a mail source is then
// 404.
func NewSaver(uploads *Uploads, mail *mailstore.Store) *Saver {
	return &Saver{uploads: uploads, attachments: attachments.NewStore(uploads.db, uploads.files),
		pages: pagefiles.NewStore(uploads.db, uploads.files), chat: chat.NewStore(uploads.db), mail: mail}
}

// resolved is what the source gives: a blob to share (blobID), or bytes to store.
type resolved struct {
	name      string
	mediaType string
	blobID    *id.ID
	byteSize  int64
	bytes     []byte
}

// newFile is what the item is made of, once its bytes are in the blob store.
type newFile struct {
	driveID   id.ID
	parentID  *id.ID
	name      string
	blobID    id.ID
	mediaType string
	byteSize  int64
	source    SourceKind
}

// Save saves source into the drive (or folder) as a new ready file and returns it.
func (s *Saver) Save(ctx context.Context, workspaceID id.ID, caller *session.Session, actor *policy.Actor,
	source SaveSource, driveID id.ID, parentID *id.ID, requestID string) (Item, error) {
	database := s.uploads.db
	// The target first: a viewer, or a drive the caller cannot see, learns nothing about the source and costs no
	// work on it.
	if _, err := TargetRole(ctx, database.Pool(), workspaceID, actor, driveID, parentID); err != nil {
		return Item{}, err
	}
	found, err := s.resolve(ctx, workspaceID, caller, source)
	if err != nil {
		return Item{}, err
	}
	name, err := saveFileName(found.name)
	if err != nil {
		return Item{}, err
	}
	file := newFile{driveID: driveID, parentID: parentID, name: name, mediaType: NormalizeMediaType(found.mediaType),
		byteSize: found.byteSize, source: source.Kind}
	if found.blobID == nil {
		return s.saveBytes(ctx, workspaceID, actor, file, found.bytes, requestID)
	}
	file.blobID = *found.blobID
	tx, err := database.WorkspaceTransaction(ctx, workspaceID.String())
	if err != nil {
		return Item{}, err
	}
	defer tx.Rollback()
	// The blob can be gone since the source was read.
	var alive string
	err = tx.QueryRowContext(ctx, "SELECT id FROM attachment_blobs WHERE id = $1 AND workspace_id = $2 "+
		"AND deleted_at IS NULL", file.blobID, workspaceID).Scan(&alive)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err != nil {
		return Item{}, err
	}
	item, recipients, err := insertFile(ctx, tx, workspaceID, actor, file, requestID)
	if err != nil {
		return Item{}, err
	}
	if err := tx.Commit(); err != nil {
		return Item{}, err
	}
	s.uploads.store.PublishItemChanged(ctx, workspaceID, recipients, driveID, item.ID)
	return item, nil
}

// saveBytes stores data as a new blob (within the storage quota, outside the write transaction) and references it
// from a new item. A blob that no item took is given up again.
func (s *Saver) saveBytes(ctx context.Context, workspaceID id.ID, actor *policy.Actor, file newFile, data []byte,
	requestID string) (Item, error) {
	limit, err := s.uploads.MaxFileBytes(ctx)
	if err != nil {
		return Item{}, err
	}
	if uint64(len(data)) > limit {
		return Item{}, ErrTooLarge
	}
	file.byteSize = int64(len(data))
	finalization, err := s.uploads.files.BeginFinalization(ctx)
	if err != nil {
		return Item{}, storageFailure(err)
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareBytes(ctx, workspaceID, data)
	if err != nil {
		if isQuotaError(err) {
			return Item{}, ErrQuotaExceeded
		}
		return Item{}, storageFailure(err)
	}
	item, recipients, err := func() (Item, []id.ID, error) {
		tx, err := s.uploads.db.ImmediateTransaction(ctx)
		if err != nil {
			return Item{}, nil, err
		}
		defer tx.Rollback()
		blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
		if err != nil {
			return Item{}, nil, storageFailure(err)
		}
		file.blobID = blob.ID
		item, recipients, err := insertFile(ctx, tx, workspaceID, actor, file, requestID)
		if err != nil {
			return Item{}, nil, err
		}
		return item, recipients, tx.Commit()
	}()
	if err != nil {
		// Nothing references the blob this run added: it stops counting toward the quota now.
		finalization.Abandon(context.WithoutCancel(ctx), prepared)
		return Item{}, err
	}
	s.uploads.store.PublishItemChanged(ctx, workspaceID, recipients, file.driveID, item.ID)
	return item, nil
}

// resolve authorizes the source with the check of its download, then reads what Drive needs from it.
func (s *Saver) resolve(ctx context.Context, workspaceID id.ID, caller *session.Session, source SaveSource) (
	resolved, error) {
	userID := caller.User.ID
	var authorized files.AuthorizedAttachment
	var err error
	switch source.Kind {
	case SourceTaskAttachment:
		authorized, err = s.attachments.AuthorizeDownload(ctx, attachments.SessionCaller(caller), workspaceID,
			source.ID)
		if errors.Is(err, attachments.ErrNotFound) || errors.Is(err, attachments.ErrInvalidRecord) ||
			errors.Is(err, attachments.ErrForbidden) {
			err = ErrNotFound
		}
	case SourcePageFile:
		authorized, err = s.pages.AuthorizeDownload(ctx, workspaceID, source.ID, userID)
		// Locked refuses an upload to a page, never a read.
		if errors.Is(err, pagefiles.ErrNotFound) || errors.Is(err, pagefiles.ErrLocked) {
			err = ErrNotFound
		}
	case SourceChatFile:
		authorized, err = s.chat.AuthorizeFile(ctx, workspaceID, userID, source.ID)
		if errors.Is(err, chat.ErrNotFound) {
			err = ErrNotFound
		}
	case SourceMailFile:
		if err := s.mailEnabled(ctx); err != nil {
			return resolved{}, err
		}
		authorized, err = s.mail.AuthorizeLinkFile(ctx, workspaceID, userID, source.ID)
		if err != nil {
			return resolved{}, mailError(err)
		}
		// A link has no stored type: it comes from the bytes, else from the name.
		authorized.MediaType = s.sniff(ctx, authorized)
	case SourceMailPart:
		return s.mailPart(ctx, workspaceID, userID, source)
	default:
		return resolved{}, invalid("source")
	}
	if err != nil {
		return resolved{}, err
	}
	return s.blobOf(ctx, workspaceID, authorized)
}

// sniff is the type of a file whose source keeps none: sniffed from its first bytes, else guessed from the
// extension. A blob that cannot be read gives application/octet-stream; the save then fails or not as the blob
// does.
func (s *Saver) sniff(ctx context.Context, authorized files.AuthorizedAttachment) string {
	sniffed := "application/octet-stream"
	if reader, err := s.uploads.files.OpenBlobRange(ctx, authorized.StorageKey, 0, 511); err == nil {
		head, err := io.ReadAll(io.LimitReader(reader, 512))
		reader.Close()
		if err == nil {
			sniffed = files.DetectMediaType(head)
		}
	}
	if sniffed != "application/octet-stream" {
		return sniffed
	}
	extension := ""
	if dot := strings.LastIndexByte(authorized.DisplayName, '.'); dot >= 0 {
		extension = strings.ToLower(authorized.DisplayName[dot+1:])
	}
	switch extension {
	case "txt", "log":
		return "text/plain"
	case "csv":
		return "text/csv"
	case "json":
		return "application/json"
	case "md":
		return "text/markdown"
	case "zip":
		return "application/zip"
	}
	return "application/octet-stream"
}

// blobOf is the blob that holds the bytes an authorized download would serve.
func (s *Saver) blobOf(ctx context.Context, workspaceID id.ID, authorized files.AuthorizedAttachment) (resolved,
	error) {
	if authorized.Deleted {
		return resolved{}, ErrNotFound
	}
	var blobID id.ID
	var size int64
	err := s.uploads.db.Pool().QueryRowContext(ctx, "SELECT id, byte_size FROM attachment_blobs "+
		"WHERE storage_key = $1 AND workspace_id = $2 AND deleted_at IS NULL", authorized.StorageKey, workspaceID).
		Scan(&blobID, &size)
	if errors.Is(err, sql.ErrNoRows) {
		return resolved{}, ErrNotFound
	}
	if err != nil {
		return resolved{}, err
	}
	return resolved{name: authorized.DisplayName, mediaType: authorized.MediaType, blobID: &blobID,
		byteSize: size}, nil
}

// mailPart is a part of a message: the decrypted raw message is read and cut here, before any write transaction.
func (s *Saver) mailPart(ctx context.Context, workspaceID, userID id.ID, source SaveSource) (resolved, error) {
	if err := s.mailEnabled(ctx); err != nil {
		return resolved{}, err
	}
	if source.PartID == nil {
		return resolved{}, invalid("part_id")
	}
	messageID := source.ID
	content, err := s.mail.AttachmentContent(ctx, workspaceID, userID, *source.PartID, &messageID)
	if err != nil {
		return resolved{}, mailError(err)
	}
	name := "attachment"
	if content.Part.Filename != nil {
		name = *content.Part.Filename
	}
	return resolved{name: name, mediaType: content.Part.SniffedType, bytes: content.Bytes}, nil
}

// mailEnabled: mail answers nothing without a mail store, or while the instance has it turned off, as its routes
// do.
func (s *Saver) mailEnabled(ctx context.Context) error {
	if s.mail == nil {
		return ErrNotFound
	}
	enabled, err := instancesettings.NewStore(s.uploads.db).MailEnabled(ctx)
	if err != nil {
		return err
	}
	if !enabled {
		return ErrNotFound
	}
	return nil
}

func mailError(err error) error {
	if errors.Is(err, mailstore.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

// insertFile inserts the ready file item in tx: the target check again, the depth, a free name, the row, its audit
// record and the people who see it. The item comes back with the caller's role.
func insertFile(ctx context.Context, tx *sql.Tx, workspaceID id.ID, actor *policy.Actor, file newFile,
	requestID string) (Item, []id.ID, error) {
	role, err := TargetRole(ctx, tx, workspaceID, actor, file.driveID, file.parentID)
	if err != nil {
		return Item{}, nil, err
	}
	if file.parentID != nil {
		_, depth, err := chainStats(ctx, tx, *file.parentID, *file.parentID)
		if err != nil {
			return Item{}, nil, err
		}
		if depth+1 > MaxDepth {
			return Item{}, nil, unprocessable("too_deep")
		}
	}
	name, err := UniqueName(ctx, tx, file.driveID, file.parentID, file.name, true)
	if err != nil {
		return Item{}, nil, err
	}
	itemID, now := id.New(), timestamp.Now()
	if _, err := tx.ExecContext(ctx, "INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, "+
		"name_key, blob_id, media_type, byte_size, status, created_by, updated_by, created_at, updated_at, version) "+
		"VALUES ($1, $2, $3, $4, 'file', $5, $6, $7, $8, $9, 'ready', $10, $10, $11, $11, 0)",
		itemID, workspaceID, file.driveID, file.parentID, name, NameKey(name), file.blobID, file.mediaType,
		file.byteSize, actor.UserID, now); err != nil {
		return Item{}, nil, err
	}
	if err := RecordItem(ctx, tx, workspaceID, actor, "drive.file_saved", itemID, requestID,
		map[string]any{"drive_id": file.driveID, "parent_id": file.parentID, "byte_size": file.byteSize,
			"source": string(file.source)}, now); err != nil {
		return Item{}, nil, err
	}
	recipients, err := Audience(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, nil, err
	}
	item, err := itemRow(ctx, tx, workspaceID, itemID)
	if err != nil {
		return Item{}, nil, err
	}
	if item == nil {
		return Item{}, nil, ErrNotFound
	}
	item.Role = role
	return *item, recipients, nil
}

// saveFileName is the name of the new item: the source's file name, trimmed, without "/" or control characters.
// A name that is nothing (empty, blank, "." or "..") is "attachment", as a mail part without one.
func saveFileName(name string) (string, error) {
	var cleaned strings.Builder
	count := 0
	for _, r := range name {
		if count == saveNameLimit {
			break
		}
		if r == '/' || unicode.IsControl(r) {
			r = '_'
		}
		cleaned.WriteRune(r)
		count++
	}
	if value, err := ItemName(cleaned.String()); err == nil {
		return value, nil
	}
	return ItemName("attachment")
}

// saveToDrive is POST /api/v1/workspaces/{workspace_id}/drive/save (session only).
func (h *Routes) saveToDrive(c *httpx.Ctx) error {
	var body saveBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, actor, caller, err := h.SessionScope(c)
	if err != nil {
		return h.Problem(c, err)
	}
	if h.saver == nil {
		return h.Problem(c, ErrNotFound)
	}
	item, err := h.saver.Save(c.Context(), workspaceID, caller, actor, body.Source, body.DriveID, body.ParentID,
		c.RequestID())
	return h.answer(c, 201, item, err)
}
