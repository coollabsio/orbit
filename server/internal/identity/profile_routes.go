package identity

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/instance"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func trimSpace(s string) string { return strings.TrimSpace(s) }

func chars(s string) int { return utf8.RuneCountInString(s) }

func (h *routes) registrationOpenIn(ctx context.Context, tx *sql.Tx) (bool, error) {
	return instance.RegistrationOpenIn(ctx, h.store.db, tx)
}

const (
	maxPhoneChars    = 32
	maxTitleChars    = 80
	maxPronounsChars = 40
	maxTimezoneChars = 64
	maxBioChars      = 500
)

// profilePart is the change a request asks for one part: none when absent, removal when empty.
func profilePart(sent *string, maxChars int, shaped func(string) bool) (ProfileChange, bool) {
	if sent == nil {
		return ProfileChange{}, true
	}
	value := trimSpace(*sent)
	if value == "" {
		return ProfileChange{Set: true}, true
	}
	if chars(value) > maxChars || !shaped(value) {
		return ProfileChange{}, false
	}
	return ProfileChange{Set: true, Value: &value}, true
}

func phoneShaped(phone string) bool {
	digit := false
	for _, c := range phone {
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case strings.ContainsRune(" +-().", c):
		default:
			return false
		}
	}
	return digit
}

func timezoneShaped(name string) bool {
	for _, c := range name {
		if !(c < 128 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') || strings.ContainsRune("/_+-", c)) {
			return false
		}
	}
	return true
}

func (h *routes) updateMe(c *httpx.Ctx) error {
	var body struct {
		DisplayName string  `json:"display_name"`
		Title       *string `json:"title"`
		Pronouns    *string `json:"pronouns"`
		Timezone    *string `json:"timezone"`
		Bio         *string `json:"bio"`
		Phone       *string `json:"phone"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	displayName := trimSpace(body.DisplayName)
	if displayName == "" {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_display_name", "Invalid display name",
			"Display name cannot be empty.")
	}
	anything := func(string) bool { return true }
	var changes ProfileChanges
	ok := true
	for _, part := range []struct {
		dst    *ProfileChange
		sent   *string
		max    int
		shaped func(string) bool
	}{
		{&changes.Title, body.Title, maxTitleChars, anything},
		{&changes.Pronouns, body.Pronouns, maxPronounsChars, anything},
		{&changes.Timezone, body.Timezone, maxTimezoneChars, timezoneShaped},
		{&changes.Bio, body.Bio, maxBioChars, anything},
		{&changes.Phone, body.Phone, maxPhoneChars, phoneShaped},
	} {
		if !ok {
			break
		}
		*part.dst, ok = profilePart(part.sent, part.max, part.shaped)
	}
	if !ok {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_profile", "Invalid profile",
			"The title may have 80 characters, the pronouns 40, the time zone 64, the bio 500 and the phone number 32 (digits, spaces and + - ( ) . only).")
	}
	if err := h.store.UpdateProfileAudited(c.Context(), s.User.ID, displayName, changes, c.RequestID(),
		timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	user := userOf(s)
	user.DisplayName = displayName
	response, err := h.userResponse(c.Context(), user)
	if err != nil {
		return err
	}
	return c.OK(response)
}

const (
	maxStatusEmojiChars = 32
	maxStatusTextChars  = 100
)

// checkedStatus trims the custom status and drops its empty parts; false when a part is too long or the status
// ends in the past.
func checkedStatus(status UserStatus, now timestamp.Millis) (UserStatus, bool) {
	part := func(value *string, maxChars int) (*string, bool) {
		if value == nil {
			return nil, true
		}
		trimmed := trimSpace(*value)
		if chars(trimmed) > maxChars {
			return nil, false
		}
		if trimmed == "" {
			return nil, true
		}
		return &trimmed, true
	}
	emoji, ok := part(status.Emoji, maxStatusEmojiChars)
	if !ok {
		return UserStatus{}, false
	}
	text, ok := part(status.Text, maxStatusTextChars)
	if !ok {
		return UserStatus{}, false
	}
	custom := emoji != nil || text != nil
	if custom && status.ExpiresAt != nil && *status.ExpiresAt <= now {
		return UserStatus{}, false
	}
	checked := UserStatus{Presence: status.Presence, Emoji: emoji, Text: text}
	if custom {
		checked.ExpiresAt = status.ExpiresAt
	}
	return checked, true
}

func (h *routes) putStatus(c *httpx.Ctx) error {
	var body struct {
		Presence  Presence          `json:"presence"`
		Emoji     *string           `json:"emoji"`
		Text      *string           `json:"text"`
		ExpiresAt *timestamp.Millis `json:"expires_at"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	now := timestamp.Now()
	status, ok := checkedStatus(UserStatus{Presence: body.Presence, Emoji: body.Emoji, Text: body.Text,
		ExpiresAt: body.ExpiresAt}, now)
	if !ok {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_status", "Invalid status",
			"The emoji may have 32 characters and the text 100; the end time must be in the future.")
	}
	if err := h.store.SetStatus(c.Context(), s.User.ID, status, now); err != nil {
		return httpx.Internal(err)
	}
	live.Of(h.store.db).SetStatus(s.User.ID, live.UserStatus{Presence: live.Presence(status.Presence),
		Emoji: status.Emoji, Text: status.Text, ExpiresAt: status.ExpiresAt})
	response, err := h.userResponse(c.Context(), userOf(s))
	if err != nil {
		return err
	}
	return c.OK(response)
}

const (
	maxShortcutBindings  = 200
	maxShortcutIDChars   = 64
	maxShortcutKeysChars = 32
)

// shortcuts is a map of names to optional strings: Go encodes map keys sorted, as the stored JSON has them.
type shortcuts struct {
	Bindings map[string]*string `json:"bindings"`
}

func (h *routes) getShortcuts(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	stored, err := h.store.ShortcutBindings(c.Context(), s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	bindings := map[string]*string{}
	// A stored map that no longer parses reads as "no overrides".
	if stored != nil {
		var parsed map[string]*string
		if json.Unmarshal([]byte(*stored), &parsed) == nil && parsed != nil {
			bindings = parsed
		}
	}
	return c.OK(shortcuts{Bindings: bindings})
}

func (h *routes) putShortcuts(c *httpx.Ctx) error {
	var body shortcuts
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	within := func(text string, maxChars int) bool { n := chars(text); return n >= 1 && n <= maxChars }
	valid := len(body.Bindings) <= maxShortcutBindings
	for commandID, keys := range body.Bindings {
		if !within(commandID, maxShortcutIDChars) || (keys != nil && !within(*keys, maxShortcutKeysChars)) {
			valid = false
		}
	}
	if !valid {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_shortcuts", "Invalid shortcuts",
			"Send at most 200 shortcuts, with command ids of 1 to 64 characters and keys of 1 to 32 characters.")
	}
	if body.Bindings == nil {
		body.Bindings = map[string]*string{}
	}
	encoded, err := jsonx.Marshal(body.Bindings)
	if err != nil {
		return httpx.Internal(err)
	}
	if err := h.store.SetShortcutBindings(c.Context(), s.User.ID, string(encoded), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return c.OK(body)
}

// ---- profile pictures --------------------------------------------------------------------------------------

const maxAvatarBytes = 512 * 1024

// AvatarMimeType is the image type by its magic bytes; anything else (SVG included) is refused.
func AvatarMimeType(b []byte) string {
	switch {
	case bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(b, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case len(b) >= 12 && bytes.HasPrefix(b, []byte("RIFF")) && string(b[8:12]) == "WEBP":
		return "image/webp"
	}
	return ""
}

func (h *routes) uploadAvatar(c *httpx.Ctx) error {
	// A request is rejected without a multipart/form-data boundary before the handler (and
	// its sign-in check) runs, with a text 400.
	mediaType, params, mediaErr := mime.ParseMediaType(c.R.Header.Get("Content-Type"))
	if mediaErr != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		c.W.Header().Set("Content-Type", "text/plain; charset=utf-8")
		c.W.WriteHeader(http.StatusBadRequest)
		_, _ = c.W.Write([]byte("Invalid `boundary` for `multipart/form-data` request"))
		return nil
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	image, mimeType, err := ReadAvatarUpload(c, params["boundary"])
	if err != nil {
		return err
	}
	if h.Uploads == nil {
		return httpx.Internal(errors.New("upload storage not configured"))
	}
	if err := h.setAvatarAudited(c.Context(), s.User.ID, mimeType, image, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	response, err := h.userResponse(c.Context(), userOf(s))
	if err != nil {
		return err
	}
	return c.OK(response)
}

// setAvatarAudited replaces the picture: an attachment blob grouped under the user id.
func (h *routes) setAvatarAudited(ctx context.Context, userID id.ID, mimeType string, image []byte, requestID string,
	now timestamp.Millis) error {
	return SetAvatar(ctx, h.store.db, h.Uploads, userID, mimeType, image, now, func(tx *sql.Tx) error {
		return recordProfileUpdate(ctx, tx, userID, "avatar", requestID, now)
	})
}

// SetAvatar replaces a user's picture: an attachment blob grouped under the user id. inTx runs in the same write
// transaction (for the audit).
func SetAvatar(ctx context.Context, database *db.Database, uploads *files.UploadService, userID id.ID,
	mimeType string, image []byte, now timestamp.Millis, inTx func(*sql.Tx) error) error {
	finalization, err := uploads.BeginFinalization(ctx)
	if err != nil {
		return err
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareUnmeteredBytes(ctx, userID, image)
	if err != nil {
		return err
	}
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		finalization.Abandon(ctx, prepared)
		return err
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO user_avatars (user_id, mime_type, blob_id, updated_at) "+
		"VALUES ($1, $2, $3, $4) ON CONFLICT (user_id) DO UPDATE SET mime_type = excluded.mime_type, bytes = NULL, "+
		"blob_id = excluded.blob_id, updated_at = excluded.updated_at", userID, mimeType, blob.ID, now); err != nil {
		return err
	}
	if err := inTx(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ReadAvatarUpload reads a profile picture from the multipart field "file": a PNG, JPEG or WebP image of at most
// 512 KiB. Its errors are responses.
func ReadAvatarUpload(c *httpx.Ctx, boundary string) ([]byte, string, error) {
	invalidMultipart := httpx.NewError(http.StatusBadRequest, "invalid_multipart", "Invalid multipart upload",
		`Send the image as the multipart field "file".`)
	tooLarge := httpx.NewError(http.StatusRequestEntityTooLarge, "avatar_too_large", "Image too large",
		"The image must be at most 512 KiB.")
	// The image plus the multipart framing.
	reader := multipart.NewReader(http.MaxBytesReader(c.W, c.R.Body, maxAvatarBytes+16*1024), boundary)
	var image []byte
	found := false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var maxBytes *http.MaxBytesError
			if errors.As(err, &maxBytes) {
				return nil, "", tooLarge
			}
			return nil, "", invalidMultipart
		}
		data, err := io.ReadAll(part)
		if err != nil {
			var maxBytes *http.MaxBytesError
			if errors.As(err, &maxBytes) {
				return nil, "", tooLarge
			}
			return nil, "", invalidMultipart
		}
		if part.FormName() == "file" {
			image, found = data, true
		}
	}
	if !found {
		return nil, "", invalidMultipart
	}
	if len(image) > maxAvatarBytes {
		return nil, "", tooLarge
	}
	mimeType := AvatarMimeType(image)
	if mimeType == "" {
		return nil, "", httpx.NewError(http.StatusUnprocessableEntity, "invalid_avatar", "Invalid image",
			"Upload a PNG, JPEG or WebP image.")
	}
	return image, mimeType, nil
}

func (h *routes) removeAvatar(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	ctx, now := c.Context(), timestamp.Now()
	tx, err := h.store.db.ImmediateTransaction(ctx)
	if err != nil {
		return httpx.Internal(err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM user_avatars WHERE user_id = $1", s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	if n, _ := result.RowsAffected(); n > 0 {
		if err := recordProfileUpdate(ctx, tx, s.User.ID, "avatar", c.RequestID(), now); err != nil {
			return httpx.Internal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		return httpx.Internal(err)
	}
	response, err := h.userResponse(ctx, userOf(s))
	if err != nil {
		return err
	}
	return c.OK(response)
}

func (h *routes) userAvatar(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		// The handler names the route template as the problem's instance, also in its sign-in error.
		var problem *httpx.Error
		if errors.As(err, &problem) {
			templated := *problem
			return templated.WithInstance("/api/v1/users/{user_id}/avatar")
		}
		return err
	}
	// A user without a picture and a user the caller shares no workspace with look the same.
	notFound := httpx.NewError(http.StatusNotFound, "avatar_not_found", "Avatar not found",
		"This user has no profile picture.").WithInstance("/api/v1/users/{user_id}/avatar")
	userID, err := httpx.ParseID(c.Path("user_id"), notFound)
	if err != nil {
		return err
	}
	if h.Uploads == nil {
		return httpx.Internal(errors.New("upload storage not configured"))
	}
	mimeType, image, err := h.avatar(c.Context(), s.User.ID, userID)
	if err != nil {
		return httpx.Internal(err)
	}
	if image == nil {
		return notFound
	}
	header := c.W.Header()
	header.Set("Content-Type", mimeType)
	header.Set("X-Content-Type-Options", "nosniff")
	// The URL carries the upload time, so a new picture is a new URL.
	header.Set("Cache-Control", "private, max-age=31536000, immutable")
	c.W.WriteHeader(http.StatusOK)
	_, _ = c.W.Write(image)
	return nil
}

// avatar is the user's picture for viewer: the user, or people who share a workspace with them (a guest only
// sees people it shares a conversation with). A picture whose file is gone is removed.
func (h *routes) avatar(ctx context.Context, viewerID, userID id.ID) (string, []byte, error) {
	var (
		mimeType           string
		data               []byte
		blobID, storageKey sql.NullString
	)
	err := h.store.pool().QueryRowContext(ctx, "SELECT a.mime_type, a.bytes, a.blob_id, b.storage_key FROM user_avatars a "+
		"LEFT JOIN attachment_blobs b ON b.id = a.blob_id "+
		"WHERE a.user_id = $1 AND ($1 = $2 OR EXISTS ( "+
		"SELECT 1 FROM memberships AS theirs JOIN memberships AS mine "+
		"ON mine.workspace_id = theirs.workspace_id "+
		"WHERE theirs.user_id = $1 AND mine.user_id = $2 AND (mine.role <> 'guest' OR EXISTS ( "+
		"SELECT 1 FROM chat_members AS shared JOIN chat_members AS own "+
		"ON own.conversation_id = shared.conversation_id "+
		"WHERE shared.user_id = $1 AND own.user_id = $2 AND own.workspace_id = mine.workspace_id))))",
		userID, viewerID).Scan(&mimeType, &data, &blobID, &storageKey)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if data != nil {
		return mimeType, data, nil
	}
	if storageKey.Valid {
		read, err := h.Uploads.ReadBlob(ctx, storageKey.String)
		if err == nil {
			return mimeType, read, nil
		}
		// A bucket that is down is not a missing file: keep the picture.
		if !isNotFound(err) {
			return "", nil, err
		}
	}
	slog.Warn("profile picture file is missing; removing the picture", "user_id", userID.String())
	if _, err := h.store.pool().ExecContext(ctx,
		"DELETE FROM user_avatars WHERE user_id = $1 AND blob_id IS NOT DISTINCT FROM $2", userID, blobID); err != nil {
		return "", nil, err
	}
	return "", nil, nil
}
