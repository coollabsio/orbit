package drive

// The tus routes (and the other file routes: downloads, ZIPs, Save to Drive). Every tus response carries
// Tus-Resumable; a request (other than OPTIONS) for another protocol version gets 412.

import (
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

// RegisterFiles adds the routes that move bytes: resumable uploads (tus), downloads, folder ZIPs, and Save to Drive
// (session only). uploads must be set; saver may be nil (Save to Drive answers 404).
func (h *Routes) RegisterFiles(r *httpx.Router, uploads *Uploads, saver *Saver) {
	h.uploads, h.saver = uploads, saver
	for _, prefix := range []string{sessionPrefix, publicPrefix} {
		r.Handle("OPTIONS "+prefix+"/uploads", tus(h.uploadOptions))
		r.Handle("POST "+prefix+"/uploads", tus(h.createUpload))
		r.Handle("HEAD "+prefix+"/uploads/{upload_id}", tus(h.headUpload))
		r.Handle("PATCH "+prefix+"/uploads/{upload_id}", tus(h.patchUpload))
		r.Handle("DELETE "+prefix+"/uploads/{upload_id}", tus(h.deleteUpload))
		r.Handle("GET "+prefix+"/items/{item_id}/download", h.downloadItem)
		r.Handle("GET "+prefix+"/items/{item_id}/zip", h.zipFolder)
	}
	r.Handle("POST "+sessionPrefix+"/save", h.saveToDrive)
}

// tus answers a request for another protocol version 412 and puts Tus-Resumable on every response.
func tus(next httpx.Handler) httpx.Handler {
	return func(c *httpx.Ctx) error {
		c.W.Header().Set("Tus-Resumable", TusVersion)
		if c.R.Method != http.MethodOptions {
			if values := c.R.Header.Values("Tus-Resumable"); len(values) == 0 || values[0] != TusVersion {
				c.W.Header().Set("Tus-Version", TusVersion)
				return c.Status(http.StatusPreconditionFailed)
			}
		}
		return next(c)
	}
}

// tusProblem is the problem of err with the request's own path as its instance (on the public API too).
func (h *Routes) tusProblem(c *httpx.Ctx, err error) error {
	problem := httpx.AsError(h.Problem(c, err))
	return problem.WithInstance(c.Instance())
}

// tusScope is who is calling, as a member of the workspace: the session, or on the public API a token with
// drive:write (every tus request writes, even a HEAD). Guests and outsiders get 404: Drive does not exist for them.
func (h *Routes) tusScope(c *httpx.Ctx) (id.ID, *policy.Actor, error) {
	who, err := h.identify(c, true)
	if err != nil {
		return id.ID{}, nil, err
	}
	workspaceID, err := parseID(c.Path("workspace_id"))
	if err != nil {
		return id.ID{}, nil, err
	}
	actor, err := h.store.Actor(c.Context(), workspaceID, who.userID)
	if errors.Is(err, ErrForbidden) {
		return id.ID{}, nil, ErrNotFound
	}
	if err != nil {
		return id.ID{}, nil, err
	}
	if h.uploads == nil {
		return id.ID{}, nil, ErrNotFound
	}
	return workspaceID, actor, nil
}

// numberHeader is a header that holds a whole number of bytes (nil when it is missing).
func numberHeader(header http.Header, name string) (*uint64, error) {
	values := header.Values(name)
	if len(values) == 0 {
		return nil, nil
	}
	value := values[0]
	if value == "" {
		return nil, tusBadRequest("invalid_header")
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return nil, tusBadRequest("invalid_header")
		}
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return nil, tusBadRequest("invalid_header")
	}
	return &parsed, nil
}

// visibleASCII: a header value that is a valid string (visible ASCII, space and tab).
func visibleASCII(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; (b < 0x20 && b != '\t') || b >= 0x7f {
			return false
		}
	}
	return true
}

// parseMetadata reads Upload-Metadata: "key base64,key2 base64". A key without a value is empty.
func parseMetadata(value string) (map[string]string, error) {
	pairs := map[string]string{}
	for _, pair := range strings.Split(value, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		key, encoded, _ := strings.Cut(pair, " ")
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		if err != nil || !utf8.Valid(decoded) {
			return nil, tusBadRequest("invalid_upload_metadata")
		}
		pairs[key] = string(decoded)
	}
	return pairs, nil
}

func httpDate(millis int64) string { return timestamp.Millis(millis).Time().Format(http.TimeFormat) }

// uploadOptions is the tus discovery answer. It needs no authentication.
func (h *Routes) uploadOptions(c *httpx.Ctx) error {
	header := c.W.Header()
	header.Set("Tus-Version", TusVersion)
	header.Set("Tus-Extension", tusExtensions)
	if h.uploads != nil {
		if limit, err := h.uploads.MaxFileBytes(c.Context()); err != nil {
			slog.Warn("could not read the Drive file size limit", "error", err.Error())
		} else {
			header.Set("Tus-Max-Size", strconv.FormatUint(limit, 10))
		}
	}
	return c.NoContent()
}

func (h *Routes) createUpload(c *httpx.Ctx) error {
	workspaceID, actor, err := h.tusScope(c)
	if err != nil {
		return h.tusProblem(c, err)
	}
	created, err := h.newUpload(c, workspaceID, actor)
	if err != nil {
		return h.tusProblem(c, err)
	}
	header := c.W.Header()
	header.Set("Location", c.Instance()+"/"+created.ID.String())
	header.Set("Upload-Expires", httpDate(created.ExpiresAt))
	if created.Item != nil {
		header.Set("Upload-Offset", "0")
		header.Set(itemHeader, created.Item.String())
	}
	return c.Status(http.StatusCreated)
}

func (h *Routes) newUpload(c *httpx.Ctx, workspaceID id.ID, actor *policy.Actor) (CreatedUpload, error) {
	header := c.R.Header
	if len(header.Values("Upload-Defer-Length")) > 0 {
		return CreatedUpload{}, tusBadRequest("upload_defer_length_unsupported")
	}
	size, err := numberHeader(header, "Upload-Length")
	if err != nil {
		return CreatedUpload{}, err
	}
	if size == nil {
		return CreatedUpload{}, tusBadRequest("upload_length_required")
	}
	metadata := map[string]string{}
	if values := header.Values("Upload-Metadata"); len(values) > 0 {
		if !visibleASCII(values[0]) {
			return CreatedUpload{}, tusBadRequest("invalid_upload_metadata")
		}
		if metadata, err = parseMetadata(values[0]); err != nil {
			return CreatedUpload{}, err
		}
	}
	idOf := func(key string) (*id.ID, error) {
		value, ok := metadata[key]
		if !ok || value == "" {
			return nil, nil
		}
		parsed, err := id.Parse(value)
		if err != nil {
			return nil, ErrNotFound
		}
		return &parsed, nil
	}
	driveID, err := idOf("drive_id")
	if err != nil {
		return CreatedUpload{}, err
	}
	if driveID == nil {
		return CreatedUpload{}, invalid("drive_id")
	}
	parentID, err := idOf("parent_id")
	if err != nil {
		return CreatedUpload{}, err
	}
	name, ok := metadata["name"]
	if !ok {
		return CreatedUpload{}, invalid("name")
	}
	var mediaType *string
	if value, ok := metadata["type"]; ok {
		value = strings.TrimSpace(value)
		switch {
		case value == "":
		case len(value) <= 255:
			normalized := NormalizeMediaType(value)
			mediaType = &normalized
		default:
			return CreatedUpload{}, invalid("type")
		}
	}
	return h.uploads.Create(c.Context(), workspaceID, actor, NewUpload{DriveID: *driveID, ParentID: parentID,
		Name: name, MediaType: mediaType, Size: *size}, c.RequestID())
}

func (h *Routes) headUpload(c *httpx.Ctx) error {
	workspaceID, actor, err := h.tusScope(c)
	if err != nil {
		return h.tusProblem(c, err)
	}
	uploadID, err := parseID(c.Path("upload_id"))
	if err != nil {
		return h.tusProblem(c, err)
	}
	status, err := h.uploads.Status(c.Context(), workspaceID, actor, uploadID, c.RequestID())
	if err != nil {
		return h.tusProblem(c, err)
	}
	header := c.W.Header()
	header.Set("Upload-Offset", strconv.FormatUint(status.Offset, 10))
	header.Set("Upload-Length", strconv.FormatUint(status.Length, 10))
	header.Set("Upload-Expires", httpDate(status.ExpiresAt))
	header.Set("Cache-Control", "no-store")
	if status.Item != nil {
		header.Set(itemHeader, status.Item.String())
	}
	return c.Status(http.StatusOK)
}

func (h *Routes) patchUpload(c *httpx.Ctx) error {
	workspaceID, actor, err := h.tusScope(c)
	if err != nil {
		return h.tusProblem(c, err)
	}
	written, err := h.writeUpload(c, workspaceID, actor)
	if err != nil {
		return h.tusProblem(c, err)
	}
	header := c.W.Header()
	header.Set("Upload-Offset", strconv.FormatUint(written.Offset, 10))
	header.Set("Upload-Expires", httpDate(written.ExpiresAt))
	if written.Item != nil {
		header.Set(itemHeader, written.Item.String())
	}
	return c.NoContent()
}

func (h *Routes) writeUpload(c *httpx.Ctx, workspaceID id.ID, actor *policy.Actor) (WrittenUpload, error) {
	uploadID, err := parseID(c.Path("upload_id"))
	if err != nil {
		return WrittenUpload{}, err
	}
	contentType := c.R.Header.Values("Content-Type")
	if len(contentType) == 0 || !visibleASCII(contentType[0]) || !strings.HasPrefix(
		strings.ToLower(strings.TrimSpace(contentType[0])), "application/offset+octet-stream") {
		return WrittenUpload{}, tusUnsupportedType()
	}
	offset, err := numberHeader(c.R.Header, "Upload-Offset")
	if err != nil {
		return WrittenUpload{}, err
	}
	if offset == nil {
		return WrittenUpload{}, tusBadRequest("upload_offset_required")
	}
	declared, err := numberHeader(c.R.Header, "Content-Length")
	if err != nil {
		return WrittenUpload{}, err
	}
	if declared == nil && c.R.ContentLength >= 0 && len(c.R.TransferEncoding) == 0 {
		// net/http keeps the length in a field (and a test request may only have that).
		length := uint64(c.R.ContentLength)
		declared = &length
	}
	return h.uploads.Write(c.Context(), workspaceID, actor, uploadID, *offset, declared, c.R.Body, c.RequestID())
}

func (h *Routes) deleteUpload(c *httpx.Ctx) error {
	workspaceID, actor, err := h.tusScope(c)
	if err != nil {
		return h.tusProblem(c, err)
	}
	uploadID, err := parseID(c.Path("upload_id"))
	if err != nil {
		return h.tusProblem(c, err)
	}
	if err := h.uploads.Terminate(c.Context(), workspaceID, actor, uploadID); err != nil {
		return h.tusProblem(c, err)
	}
	return c.NoContent()
}
