package drive

// Downloads: a file with Range and If-Range, and a folder as a streamed ZIP.
//
// Access goes through access.go (no access answers 404). Neither route holds a database transaction while it
// streams.
//
// Decisions:
//   - A trashed item downloads like it reads (Store.Get): any role that sees it can.
//   - An empty file with a Range header answers 416, as RFC 9110 says no range of zero bytes is satisfiable.
//   - The ZIP stores entries without compression, except text, JSON and XML (deflated): media files are already
//     compressed, and a 5 GB deflate would only burn CPU.

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/coollabsio/orbit/server/internal/attachments"
	"github.com/coollabsio/orbit/server/internal/export"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/policy"
)

const (
	// A folder with more entries than this is not zipped.
	maxZipEntries = 10_000
	// ZIP streams that one server builds at once.
	maxZipStreams = 8
	// The same policy on every Drive download: an HTML or SVG file that a browser opens cannot run script or reach
	// the app.
	downloadCSP = "default-src 'none'; img-src 'self'; media-src 'self'; sandbox; frame-ancestors 'none'"
)

var zipStreams = make(chan struct{}, maxZipStreams)

// rangeKind is what a Range header asks for, against a file of a known size.
type rangeKind int

const (
	// No range, or one to ignore: serve the whole file with 200.
	rangeFull rangeKind = iota
	// Serve bytes start..=end with 206.
	rangePartial
	// Answer 416.
	rangeUnsatisfiable
)

type byteRange struct {
	kind       rangeKind
	start, end uint64
}

func rangeDigits(value string) (uint64, bool) {
	if value == "" {
		return 0, false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	return parsed, err == nil
}

// evaluateRange reads bytes=a-b, a- and -n against size. More than one range, another unit and a malformed value
// are ignored (the whole file is served); a first byte past the end, a > b and -0 are unsatisfiable.
func evaluateRange(header *string, size uint64) byteRange {
	full := byteRange{kind: rangeFull}
	if header == nil {
		return full
	}
	value := strings.TrimSpace(*header)
	if len(value) < 6 || !strings.EqualFold(value[:6], "bytes=") {
		return full
	}
	spec := strings.TrimSpace(value[6:])
	if strings.Contains(spec, ",") {
		return full
	}
	first, last, ok := strings.Cut(spec, "-")
	if !ok {
		return full
	}
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)
	switch {
	case first == "":
		length, ok := rangeDigits(last)
		if !ok {
			return full
		}
		if length == 0 || size == 0 {
			return byteRange{kind: rangeUnsatisfiable}
		}
		start := uint64(0)
		if length < size {
			start = size - length
		}
		return byteRange{kind: rangePartial, start: start, end: size - 1}
	case last == "":
		start, ok := rangeDigits(first)
		if !ok {
			return full
		}
		if start >= size {
			return byteRange{kind: rangeUnsatisfiable}
		}
		return byteRange{kind: rangePartial, start: start, end: size - 1}
	default:
		start, okStart := rangeDigits(first)
		end, okEnd := rangeDigits(last)
		if !okStart || !okEnd {
			return full
		}
		if start > end || start >= size {
			return byteRange{kind: rangeUnsatisfiable}
		}
		return byteRange{kind: rangePartial, start: start, end: min(end, size-1)}
	}
}

// disposition is attachment (or inline) with the plain and the RFC 5987 file name.
func disposition(kind, name string) string {
	return fmt.Sprintf("%s; filename=\"%s\"; filename*=%s", kind, export.ASCIIFileName(name), export.RFC5987(name))
}

// downloadable is the item behind a download or a ZIP after the access check: ErrNotFound without a role.
func (h *Routes) downloadable(ctx context.Context, workspaceID id.ID, actor *policy.Actor, itemID id.ID) (*Item,
	error) {
	q := h.store.db.Pool()
	role, err := RoleOnItem(ctx, q, workspaceID, actor, itemID)
	if err != nil {
		return nil, err
	}
	if role == RoleNone {
		return nil, ErrNotFound
	}
	item, err := itemRow(ctx, q, workspaceID, itemID)
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrNotFound
	}
	return item, nil
}

// downloadItem is GET (and HEAD) …/drive/items/{item_id}/download: the bytes of a ready file, with Range and
// If-Range. ?inline=1 asks for an inline disposition, which only safe types get.
func (h *Routes) downloadItem(c *httpx.Ctx) error {
	workspaceID, actor, itemID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	if h.uploads == nil {
		return h.Problem(c, ErrNotFound)
	}
	ctx := c.Context()
	item, err := h.downloadable(ctx, workspaceID, actor, itemID)
	if err != nil {
		return h.Problem(c, err)
	}
	if item.Kind == "folder" {
		return h.Problem(c, unprocessable("item_is_folder"))
	}
	var storageKey, sha256 string
	ready := false
	if item.Status == "ready" {
		err := h.store.db.Pool().QueryRowContext(ctx, "SELECT blob.storage_key, blob.sha256 FROM drive_items AS item "+
			"JOIN attachment_blobs AS blob ON blob.id = item.blob_id WHERE item.id = $1", itemID).
			Scan(&storageKey, &sha256)
		switch {
		case err == nil:
			ready = true
		case !errors.Is(err, sql.ErrNoRows):
			return h.Problem(c, err)
		}
	}
	if !ready {
		return h.Problem(c, conflict("item_not_ready"))
	}

	size := uint64(max(item.ByteSize, 0))
	etag := `"` + sha256 + `"`
	var rangeHeader *string
	if values := c.R.Header.Values("Range"); len(values) > 0 {
		rangeHeader = &values[0]
	}
	outcome := evaluateRange(rangeHeader, size)
	if outcome.kind != rangeFull {
		if values := c.R.Header.Values("If-Range"); len(values) > 0 && values[0] != etag {
			outcome = byteRange{kind: rangeFull}
		}
	}

	header := c.W.Header()
	header.Set("Accept-Ranges", "bytes")
	header.Set("ETag", etag)
	if outcome.kind == rangeUnsatisfiable {
		header.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
		return c.Status(http.StatusRequestedRangeNotSatisfiable)
	}

	stored := "application/octet-stream"
	if item.MediaType != nil {
		stored = *item.MediaType
	}
	metadata := files.DownloadMetadataFor(NormalizeMediaType(stored), item.Name)
	inline := c.R.URL.Query().Get("inline") == "1" && metadata.Disposition == files.DispositionInline
	content, ok := attachments.ContentHeaders(metadata)
	if !ok {
		return h.Problem(c, errors.New("invalid stored file headers"))
	}
	kind := "attachment"
	if inline {
		kind = "inline"
	}
	content.Set("Content-Disposition", disposition(kind, item.Name))
	content.Set("Content-Security-Policy", downloadCSP)
	content.Set("Cache-Control", "private, no-cache")
	content.Set("Last-Modified", item.UpdatedAt.Time().Format(http.TimeFormat))
	for name, values := range content {
		header[name] = values
	}

	status, length := http.StatusOK, size
	if outcome.kind == rangePartial {
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", outcome.start, outcome.end, size))
		status, length = http.StatusPartialContent, outcome.end-outcome.start+1
	}
	if c.R.Method == http.MethodHead {
		// Headers only: no blob is opened and no view is recorded.
		header.Set("Content-Length", strconv.FormatUint(length, 10))
		return c.Status(status)
	}

	var reader io.ReadCloser
	if outcome.kind == rangePartial {
		reader, err = h.uploads.files.OpenBlobRange(ctx, storageKey, outcome.start, outcome.end)
	} else {
		reader, err = h.uploads.files.OpenBlob(ctx, storageKey)
	}
	if err != nil {
		for _, name := range []string{"Accept-Ranges", "ETag", "Content-Range", "Content-Disposition",
			"Content-Security-Policy", "Cache-Control", "Last-Modified", "X-Content-Type-Options"} {
			header.Del(name)
		}
		return h.Problem(c, err)
	}
	defer reader.Close()
	header.Set("Content-Length", strconv.FormatUint(length, 10))

	// Recent: only for a read from the start, never for each chunk of a seeking player.
	if rangeHeader == nil || strings.EqualFold(strings.TrimSpace(*rangeHeader), "bytes=0-") {
		if err := h.store.RecordView(ctx, workspaceID, actor, itemID); err != nil {
			slog.Warn("could not record a Drive view", "error", err.Error())
		}
	}

	c.W.WriteHeader(status)
	if _, err := io.Copy(c.W, reader); err != nil {
		// The status went out: the connection ends without the rest, so the client sees a cut download.
		slog.Warn("a Drive download stopped", "error", err.Error(), "item_id", itemID.String())
		panic(http.ErrAbortHandler)
	}
	return nil
}

// entryName is a name that is one safe path segment of a ZIP entry.
func entryName(name string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, name)
	switch strings.TrimSpace(cleaned) {
	case "", ".", "..":
		return "_"
	}
	return cleaned
}

// deflates: text, JSON and XML (by essence) shrink well; everything else, including Office files, is stored.
func deflates(mediaType string) bool {
	return strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" ||
		mediaType == "application/xml" || strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
}

type zipEntry struct {
	folder     bool
	path       string
	modified   timestamp.Millis
	storageKey string
	deflate    bool
}

// zipEntries is the entries of a ZIP of folderID, parents before children, the total size of the files, and
// whether the folder has more entries than maxZipEntries. Everything the user sees, from one query on
// visibleItemsCTE.
func (h *Routes) zipEntries(ctx context.Context, workspaceID id.ID, actor *policy.Actor, folderID id.ID) (
	[]zipEntry, int64, bool, error) {
	rows, err := h.store.db.Pool().QueryContext(ctx, visibleItemsCTE("$1")+", tree(id, depth) AS ( "+
		"SELECT id, CAST(1 AS BIGINT) FROM drive_items "+
		"WHERE parent_id = $3 AND workspace_id = $2 AND trashed_at IS NULL "+
		"UNION ALL "+
		"SELECT child.id, tree.depth + 1 FROM drive_items AS child JOIN tree ON child.parent_id = tree.id "+
		"WHERE child.trashed_at IS NULL AND child.workspace_id = $2 AND tree.depth < 1000) "+
		"SELECT i.id, i.parent_id, i.name, i.kind, i.status, i.byte_size, i.media_type, i.updated_at, "+
		"b.storage_key FROM tree JOIN drive_items AS i ON i.id = tree.id "+
		"LEFT JOIN attachment_blobs AS b ON b.id = i.blob_id "+
		"WHERE EXISTS (SELECT 1 FROM visible WHERE visible.item_id = i.id) "+
		"ORDER BY tree.depth, i.name_key, i.id LIMIT $4",
		actor.UserID, workspaceID, folderID, int64(maxZipEntries+1))
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	folders := map[id.ID]string{}
	used := map[string]bool{}
	var entries []zipEntry
	var total int64
	count := 0
	for rows.Next() {
		count++
		var itemID id.ID
		var parentID *id.ID
		var name, kind, status string
		var size int64
		var mediaType, storageKey *string
		var modified timestamp.Millis
		if err := rows.Scan(&itemID, &parentID, &name, &kind, &status, &size, &mediaType, &modified,
			&storageKey); err != nil {
			return nil, 0, false, err
		}
		if parentID == nil {
			continue
		}
		prefix := ""
		if *parentID != folderID {
			path, ok := folders[*parentID]
			if !ok {
				// A parent that is not in the ZIP (not visible) takes its children with it.
				continue
			}
			prefix = path
		}
		isFolder := kind == "folder"
		base := prefix + entryName(name)
		unique := base
		for copy := 1; used[strings.ToLower(unique)]; copy++ {
			// a (1).txt: the suffix goes before the extension of the last segment.
			segment := strings.LastIndexByte(base, '/') + 1
			dot := strings.LastIndexByte(base[segment:], '.')
			if dot > 0 && !isFolder {
				dot += segment
				unique = fmt.Sprintf("%s (%d)%s", base[:dot], copy, base[dot:])
			} else {
				unique = fmt.Sprintf("%s (%d)", base, copy)
			}
		}
		used[strings.ToLower(unique)] = true
		if isFolder {
			path := unique + "/"
			folders[itemID] = path
			entries = append(entries, zipEntry{folder: true, path: path, modified: modified})
			continue
		}
		if status != "ready" || storageKey == nil {
			continue
		}
		stored := ""
		if mediaType != nil {
			stored = *mediaType
		}
		if size > 0 && total > (1<<63-1)-size {
			total = 1<<63 - 1
		} else {
			total += size
		}
		entries = append(entries, zipEntry{path: unique, modified: modified, storageKey: *storageKey,
			deflate: deflates(NormalizeMediaType(stored))})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	// More rows than the cap: the query stopped, so the ZIP would miss files.
	return entries, total, count > maxZipEntries, nil
}

// zipFolder is GET …/drive/items/{item_id}/zip: the folder's visible tree as a streamed ZIP.
func (h *Routes) zipFolder(c *httpx.Ctx) error {
	workspaceID, actor, folderID, err := h.pathScope(c, "item_id")
	if err != nil {
		return h.Problem(c, err)
	}
	if h.uploads == nil {
		return h.Problem(c, ErrNotFound)
	}
	ctx := c.Context()
	folder, err := h.downloadable(ctx, workspaceID, actor, folderID)
	if err != nil {
		return h.Problem(c, err)
	}
	if folder.Kind != "folder" {
		return h.Problem(c, unprocessable("item_not_folder"))
	}
	entries, total, over, err := h.zipEntries(ctx, workspaceID, actor, folderID)
	if err != nil {
		return h.Problem(c, err)
	}
	limit, err := h.uploads.MaxFileBytes(ctx)
	if err != nil {
		return h.Problem(c, err)
	}
	if over || uint64(max(total, 0)) > limit {
		return h.Problem(c, httpx.NewError(http.StatusRequestEntityTooLarge, "zip_too_large", "Folder too large",
			"The folder has too many files or is larger than the file limit of this Orbit. Download a smaller folder."))
	}
	select {
	case zipStreams <- struct{}{}:
		defer func() { <-zipStreams }()
	default:
		c.W.Header().Set("Retry-After", "5")
		return h.Problem(c, httpx.NewError(http.StatusServiceUnavailable, "zip_busy", "Too many downloads",
			"This server is building other folder downloads. Try again shortly."))
	}

	header := c.W.Header()
	header.Set("Content-Type", "application/zip")
	header.Set("Content-Disposition", disposition("attachment", entryName(folder.Name)+".zip"))
	header.Set("Cache-Control", "no-store")
	header.Set("Content-Security-Policy", downloadCSP)
	header.Set("X-Content-Type-Options", "nosniff")
	c.W.WriteHeader(http.StatusOK)
	if err := h.writeZip(ctx, c.W, entries); err != nil {
		// A read that fails ends the response with an error, so the client sees a download that did not finish
		// rather than a valid but short archive.
		slog.Error("a Drive ZIP stopped: a file could not be read", "error", err.Error())
		panic(http.ErrAbortHandler)
	}
	return nil
}

// writeZip writes the archive of entries to w. An error leaves the archive unfinished.
func (h *Routes) writeZip(ctx context.Context, w io.Writer, entries []zipEntry) error {
	archive := zip.NewWriter(w)
	for _, entry := range entries {
		file := &zip.FileHeader{Name: entry.path, Method: zip.Store, Modified: export.ZipTime(entry.modified)}
		if entry.folder {
			if _, err := archive.CreateHeader(file); err != nil {
				return err
			}
			continue
		}
		reader, err := h.uploads.files.OpenBlob(ctx, entry.storageKey)
		if err != nil {
			return fmt.Errorf("%s: %w", entry.path, err)
		}
		if entry.deflate {
			file.Method = zip.Deflate
		}
		out, err := archive.CreateHeader(file)
		if err == nil {
			_, err = io.Copy(out, reader)
		}
		reader.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", entry.path, err)
		}
	}
	return archive.Close()
}
