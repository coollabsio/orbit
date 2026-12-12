package drive_test

// Resumable uploads (tus) and the drive.finalize and drive.uploads.expire jobs (drive_uploads.rs).

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	tusVersion = "1.0.0"
	offsetType = "application/offset+octet-stream"
	dayMillis  = int64(24 * 60 * 60 * 1000)
)

// reply is a response with its headers and raw body.
type reply struct {
	status int
	header http.Header
	raw    []byte
}

func (r reply) h(name string) string { return r.header.Get(name) }

func (r reply) body() js {
	var decoded any
	if err := json.Unmarshal(r.raw, &decoded); err != nil {
		return js{}
	}
	return js{decoded}
}

// send sends a request as u (no Authorization without u) with the header pairs and body.
func (f *fixture) send(method, path string, u *tuser, headers []string, body io.Reader) reply {
	f.t.Helper()
	request := httptest.NewRequest(method, path, body)
	if u != nil && u.auth != "" {
		request.Header.Set("Authorization", u.auth)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.Bytes()}
}

func (f *fixture) uploadsPath() string { return f.path("/uploads") }

// metadata is an Upload-Metadata value of key and value pairs.
func metadata(pairs ...string) string {
	var parts []string
	for i := 0; i+1 < len(pairs); i += 2 {
		parts = append(parts, pairs[i]+" "+base64.StdEncoding.EncodeToString([]byte(pairs[i+1])))
	}
	return strings.Join(parts, ",")
}

// create creates an upload of size bytes named name in driveID (under parent), declared as application/pdf.
func (f *fixture) create(u tuser, driveID id.ID, parent *id.ID, name string, size int) reply {
	f.t.Helper()
	pairs := []string{"drive_id", driveID.String(), "name", name, "type", "application/pdf"}
	if parent != nil {
		pairs = append(pairs, "parent_id", parent.String())
	}
	return f.send("POST", f.uploadsPath(), &u, []string{"Tus-Resumable", tusVersion,
		"Upload-Length", strconv.Itoa(size), "Upload-Metadata", metadata(pairs...)}, nil)
}

// location is the upload path and id of a create reply.
func (f *fixture) location(r reply) (string, id.ID) {
	f.t.Helper()
	if r.status != http.StatusCreated {
		f.t.Fatalf("create: %d %s", r.status, r.raw)
	}
	location := r.h("Location")
	uploadID, err := id.Parse(location[strings.LastIndexByte(location, '/')+1:])
	if err != nil {
		f.t.Fatalf("Location %q: %v", location, err)
	}
	return location, uploadID
}

func (f *fixture) patch(u tuser, path string, offset int, data []byte) reply {
	f.t.Helper()
	return f.send("PATCH", path, &u, []string{"Tus-Resumable", tusVersion, "Content-Type", offsetType,
		"Upload-Offset", strconv.Itoa(offset), "Content-Length", strconv.Itoa(len(data))}, bytes.NewReader(data))
}

func (f *fixture) head(u tuser, path string) reply {
	f.t.Helper()
	return f.send("HEAD", path, &u, []string{"Tus-Resumable", tusVersion}, nil)
}

func (f *fixture) deleteUpload(u tuser, path string) reply {
	f.t.Helper()
	return f.send("DELETE", path, &u, []string{"Tus-Resumable", tusVersion}, nil)
}

func (f *fixture) uploadOffset(uploadID id.ID) int64 {
	return f.count("SELECT upload_offset FROM drive_uploads WHERE id = $1", uploadID)
}

func (f *fixture) uploadsCount() int64 { return f.count("SELECT COUNT(*) FROM drive_uploads") }

func (f *fixture) setInstance(column string, value int64) {
	f.t.Helper()
	switch column {
	case "drive_max_file_bytes":
		f.exec("UPDATE instance_settings SET drive_max_file_bytes = $1", value)
	case "workspace_storage_quota_bytes":
		f.exec("UPDATE instance_settings SET workspace_storage_quota_bytes = $1", value)
	default:
		f.t.Fatalf("no update for %s", column)
	}
}

func (f *fixture) stagingPath(uploadID id.ID) string {
	f.t.Helper()
	path, err := f.uploads.TemporaryPathFor(uploadID)
	if err != nil {
		f.t.Fatal(err)
	}
	return path
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func (f *fixture) staged(uploadID id.ID) []byte {
	f.t.Helper()
	data, err := os.ReadFile(f.stagingPath(uploadID))
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

// temporaryNames is the files in the blob store's temporary directory.
func (f *fixture) temporaryNames() []string {
	entries, _ := os.ReadDir(filepath.Join(f.blobRoot, files.TemporaryDirectory))
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (f *fixture) temporaryFiles() int { return len(f.temporaryNames()) }

func (f *fixture) expire() int64 {
	f.t.Helper()
	removed, err := f.driveUploads.Expire(context.Background(), timestamp.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	return removed
}

func (f *fixture) leaseOf(uploadID id.ID) *int64 {
	f.t.Helper()
	var lease *int64
	if err := f.db.Pool().QueryRow("SELECT lease_until FROM drive_uploads WHERE id = $1", uploadID).
		Scan(&lease); err != nil {
		f.t.Fatal(err)
	}
	return lease
}

func (f *fixture) itemOf(uploadID id.ID) *string {
	return f.text("SELECT item_id FROM drive_uploads WHERE id = $1", uploadID)
}

func (f *fixture) setTrashed(itemID id.ID, trashed bool) {
	var at *int64
	if trashed {
		at = ptr(timestamp.Now().Int64())
	}
	f.exec("UPDATE drive_items SET trashed_at = $1 WHERE id = $2", at, itemID)
}

// useFakeS3 points new files at a fake S3 bucket.
func (f *fixture) useFakeS3() (*files.S3Bucket, *files.FakeS3Stats) {
	f.t.Helper()
	config, stats, stop := files.StartFakeS3WithStats()
	f.t.Cleanup(stop)
	bucket, err := files.NewS3Bucket(config)
	if err != nil {
		f.t.Fatal(err)
	}
	f.storage.Configure(files.ObjectStorageState{Bucket: bucket, Attachments: true})
	return bucket, stats
}

// uploadFile uploads data as name in one PATCH and returns the upload and its item.
func (f *fixture) uploadFile(u tuser, driveID id.ID, parent *id.ID, name string, data []byte) (id.ID, id.ID) {
	f.t.Helper()
	path, uploadID := f.location(f.create(u, driveID, parent, name, len(data)))
	r := f.patch(u, path, 0, data)
	if r.status != http.StatusNoContent {
		f.t.Fatalf("patch: %d %s", r.status, r.raw)
	}
	itemID, err := id.Parse(r.h("Orbit-Item-Id"))
	if err != nil {
		f.t.Fatalf("no item: %v", err)
	}
	return uploadID, itemID
}

func (f *fixture) finalize(uploadID id.ID) {
	f.t.Helper()
	if err := f.driveUploads.FinalizeUpload(context.Background(), uploadID); err != nil {
		f.t.Fatal(err)
	}
}

// readyFile uploads and finalizes data and returns the item.
func (f *fixture) readyFile(u tuser, driveID id.ID, parent *id.ID, name string, data []byte) id.ID {
	f.t.Helper()
	uploadID, itemID := f.uploadFile(u, driveID, parent, name, data)
	f.finalize(uploadID)
	return itemID
}

type itemState struct {
	status    string
	blob      *string
	mediaType *string
	size      int64
}

func deref(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

func (f *fixture) itemState(itemID id.ID) itemState {
	f.t.Helper()
	var state itemState
	if err := f.db.Pool().QueryRow("SELECT status, blob_id, media_type, byte_size FROM drive_items WHERE id = $1",
		itemID).Scan(&state.status, &state.blob, &state.mediaType, &state.size); err != nil {
		f.t.Fatal(err)
	}
	return state
}

func (f *fixture) blobKey(blobID string) string {
	return deref(f.text("SELECT storage_key FROM attachment_blobs WHERE id = $1", blobID))
}

func (f *fixture) blobBytes(blobID string) []byte {
	f.t.Helper()
	data, err := f.uploads.ReadBlob(context.Background(), f.blobKey(blobID))
	if err != nil {
		f.t.Fatal(err)
	}
	return data
}

func (f *fixture) blobCount() int64 { return f.count("SELECT COUNT(*) FROM attachment_blobs") }

func (f *fixture) storageUsed() int64 { return f.count(files.WorkspaceStorageUsed, f.ws.String()) }

// task inserts a task (with a status) in the fixture's project.
func (f *fixture) task() id.ID {
	f.t.Helper()
	statusID, taskID, now := id.New(), id.New(), timestamp.Now()
	f.exec("INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, "+
		"created_at, updated_at) VALUES ($1, $2, $3, 'Todo', '', '#000000', 'unstarted', 0, $4, $4)",
		statusID, f.ws, f.project, now)
	f.exec("INSERT INTO tasks (id, workspace_id, project_id, status_id, title, creator_id, created_at, updated_at) "+
		"VALUES ($1, $2, $3, $4, 'Numbers', $5, $6, $6)", taskID, f.ws, f.project, statusID, f.owner.id, now)
	return taskID
}

// taskAttachment is a task attachment of data: the attachment id and its blob id.
func (f *fixture) taskAttachment(name string, data []byte) (id.ID, string) {
	f.t.Helper()
	ctx := context.Background()
	taskID := f.task()
	staged, err := f.uploads.Stage(ctx, f.ws, f.owner.id, name, bytes.NewReader(data))
	if err != nil {
		f.t.Fatal(err)
	}
	reference := files.NewAttachmentReferenceFor(taskID, nil)
	blob, err := f.uploads.Finalize(ctx, staged, reference)
	if err != nil {
		f.t.Fatal(err)
	}
	return reference.ID, blob.ID.String()
}

func TestCreateHeadPatchCompleteCreatesProcessingItem(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		folder := f.item(driveID, nil, "Reports", true)
		f.item(driveID, &folder, "Report.pdf", false)
		f.setInstance("drive_max_file_bytes", 1_000_000)

		options := f.send("OPTIONS", f.uploadsPath(), &owner, nil, nil)
		expect(t, options.status, http.StatusNoContent, "OPTIONS")
		expect(t, options.h("Tus-Resumable"), tusVersion, "Tus-Resumable")
		expect(t, options.h("Tus-Version"), tusVersion, "Tus-Version")
		expect(t, options.h("Tus-Extension"), "creation,termination,expiration", "Tus-Extension")
		expect(t, options.h("Tus-Max-Size"), "1000000", "Tus-Max-Size")

		created := f.create(owner, driveID, &folder, "report.pdf", 11)
		expect(t, created.h("Tus-Resumable"), tusVersion, "created Tus-Resumable")
		expect(t, created.h("Upload-Expires") != "", true, "Upload-Expires")
		path, uploadID := f.location(created)
		expect(t, strings.HasSuffix(path, "/drive/uploads/"+uploadID.String()), true, "Location %s", path)

		state := f.head(owner, path)
		expect(t, state.status, http.StatusOK, "HEAD")
		expect(t, state.h("Upload-Offset"), "0", "offset")
		expect(t, state.h("Upload-Length"), "11", "length")
		expect(t, state.h("Cache-Control"), "no-store", "Cache-Control")
		expect(t, state.h("Tus-Resumable"), tusVersion, "HEAD Tus-Resumable")

		first := f.patch(owner, path, 0, []byte("hello "))
		expect(t, first.status, http.StatusNoContent, "first PATCH %s", first.raw)
		expect(t, first.h("Upload-Offset"), "6", "first offset")
		expect(t, first.h("Upload-Expires") != "", true, "first Upload-Expires")
		expect(t, first.h("Orbit-Item-Id"), "", "first item")
		expect(t, f.head(owner, path).h("Upload-Offset"), "6", "offset after the first PATCH")

		last := f.patch(owner, path, 6, []byte("world"))
		expect(t, last.status, http.StatusNoContent, "last PATCH %s", last.raw)
		expect(t, last.h("Upload-Offset"), "11", "last offset")
		itemID := id.MustParse(last.h("Orbit-Item-Id"))

		var name, kind, status string
		var blob, mediaType, parent *string
		var size int64
		if err := f.db.Pool().QueryRow("SELECT name, kind, status, blob_id, byte_size, media_type, parent_id "+
			"FROM drive_items WHERE id = $1", itemID).Scan(&name, &kind, &status, &blob, &size, &mediaType,
			&parent); err != nil {
			t.Fatal(err)
		}
		// A sibling holds the name (in another case), so the upload gets a suffix.
		expect(t, name, "report (1).pdf", "name")
		expect(t, kind, "file", "kind")
		expect(t, status, "processing", "status")
		expect(t, blob == nil, true, "blob")
		expect(t, size, int64(11), "size")
		expect(t, deref(mediaType), "application/pdf", "media type")
		expect(t, deref(parent), folder.String(), "parent")

		expect(t, deref(f.itemOf(uploadID)), itemID.String(), "linked item")
		expect(t, f.count("SELECT COUNT(*) FROM jobs WHERE kind = 'drive.finalize'"), int64(1), "finalize jobs")
		expect(t, string(f.staged(uploadID)), "hello world", "staged bytes")

		// HEAD of the finished upload names the item, for a client that lost the last reply.
		done := f.head(owner, path)
		expect(t, done.h("Upload-Offset"), "11", "done offset")
		expect(t, done.h("Orbit-Item-Id"), itemID.String(), "done item")
	})
}

func TestPatchAtWrongOffsetIs409(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 10))

		ahead := f.patch(owner, path, 4, []byte("abcd"))
		expect(t, ahead.status, http.StatusConflict, "ahead")
		expect(t, ahead.h("Tus-Resumable"), tusVersion, "Tus-Resumable")
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")

		expect(t, f.patch(owner, path, 0, []byte("abcd")).status, http.StatusNoContent, "first")
		// The same chunk again: the offset moved on.
		expect(t, f.patch(owner, path, 0, []byte("abcd")).status, http.StatusConflict, "again")
		expect(t, f.uploadOffset(uploadID), int64(4), "offset")

		// A body past the declared length is refused.
		expect(t, f.patch(owner, path, 4, []byte("0123456789")).status, http.StatusRequestEntityTooLarge, "long")
		expect(t, f.uploadOffset(uploadID), int64(4), "offset")

		// Without the offset content type: 415.
		wrongType := f.send("PATCH", path, &owner, []string{"Tus-Resumable", tusVersion,
			"Content-Type", "application/json", "Upload-Offset", "4"}, strings.NewReader("{}"))
		expect(t, wrongType.status, http.StatusUnsupportedMediaType, "wrong type")
	})
}

// failingReader gives its bytes, then an error: a connection that drops.
type failingReader struct{ data io.Reader }

func (r *failingReader) Read(p []byte) (int, error) {
	n, err := r.data.Read(p)
	if err == io.EOF {
		return n, errors.New("client went away")
	}
	return n, err
}

func TestCutPatchLeavesOffsetUnchanged(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 100))
		headers := []string{"Tus-Resumable", tusVersion, "Content-Type", offsetType, "Upload-Offset", "0",
			"Content-Length", "50"}

		// The connection drops after 10 of the 50 announced bytes.
		cut := f.send("PATCH", path, &owner, headers, &failingReader{strings.NewReader("0123456789")})
		expect(t, cut.status/100, 4, "cut: %d", cut.status)
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")

		// A body that ends early without an error is cut too.
		short := f.send("PATCH", path, &owner, headers, io.LimitReader(strings.NewReader("0123456789"), 10))
		expect(t, short.status/100, 4, "short: %d", short.status)
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")
		expect(t, len(f.staged(uploadID)), 0, "staged bytes")

		// The client resumes from 0.
		expect(t, f.patch(owner, path, 0, bytes.Repeat([]byte{7}, 50)).status, http.StatusNoContent, "resumed")
		expect(t, f.uploadOffset(uploadID), int64(50), "offset")
		// No request temp file is left behind: only the staging file.
		expect(t, strings.Join(f.temporaryNames(), ","), "upload-drive-"+uploadID.String(), "temporary files")
	})
}

func TestOverDriveLimitIs413(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		f.setInstance("drive_max_file_bytes", 10)
		r := f.create(f.owner, driveID, nil, "big.bin", 11)
		expect(t, r.status, http.StatusRequestEntityTooLarge, "status")
		expect(t, r.body().str("code"), "drive_file_too_large", "code")
		expect(t, r.h("Tus-Resumable"), tusVersion, "Tus-Resumable")
		expect(t, f.uploadsCount(), int64(0), "uploads")
		expect(t, f.create(f.owner, driveID, nil, "fits.bin", 10).status, http.StatusCreated, "fits")
	})
}

func TestOverQuotaIs413(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		f.setInstance("workspace_storage_quota_bytes", 10)
		r := f.create(f.owner, driveID, nil, "big.bin", 11)
		expect(t, r.status, http.StatusRequestEntityTooLarge, "status")
		expect(t, r.body().str("code"), "storage_quota_exceeded", "code")
		expect(t, f.uploadsCount(), int64(0), "uploads")
	})
}

func TestOpenUploadsCountTowardTheQuota(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		f.setInstance("workspace_storage_quota_bytes", 10)
		_, uploadID := f.location(f.create(f.owner, driveID, nil, "a.bin", 8))
		r := f.create(f.owner, driveID, nil, "b.bin", 3)
		expect(t, r.status, http.StatusRequestEntityTooLarge, "status")
		expect(t, r.body().str("code"), "storage_quota_exceeded", "code")
		// The refused upload leaves no staging file.
		expect(t, f.temporaryFiles(), 1, "temporary files")
		f.location(f.create(f.owner, driveID, nil, "c.bin", 2))
		// An expired one no longer counts.
		f.exec("UPDATE drive_uploads SET expires_at = 1 WHERE id = $1", uploadID)
		f.location(f.create(f.owner, driveID, nil, "b.bin", 3))
	})
}

func TestASlowUploadExpiresSevenDaysAfterItsCreation(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		path, uploadID := f.location(f.create(f.owner, driveID, nil, "a.bin", 8))
		hour := int64(60 * 60 * 1000)
		createdAt := timestamp.Now().Int64() - (7*24-1)*hour
		f.exec("UPDATE drive_uploads SET created_at = $1 WHERE id = $2", createdAt, uploadID)
		r := f.patch(f.owner, path, 0, []byte("abcd"))
		expect(t, r.status, http.StatusNoContent, "patch %s", r.raw)
		expect(t, f.count("SELECT expires_at FROM drive_uploads WHERE id = $1", uploadID), createdAt+7*24*hour,
			"expires_at")
	})
}

func TestALateHeadDoesNotBringBackADeletedFile(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		var paths []string
		var items []string
		for _, name := range []string{"forever.bin", "retention.bin"} {
			uploadID, itemID := f.uploadFile(owner, driveID, nil, name, []byte("bytes"))
			paths = append(paths, f.uploadsPath()+"/"+uploadID.String())
			items = append(items, itemID.String())
		}
		f.must(http.StatusOK, "POST", f.path("/items/trash"), owner, map[string]any{"item_ids": items})
		f.must(http.StatusNoContent, "DELETE", f.path("/items/"+items[0]), owner, nil)
		f.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", items[1])
		if err := f.store.PurgeExpiredAt(context.Background(), timestamp.Now()); err != nil {
			t.Fatal(err)
		}

		for _, path := range paths {
			expect(t, f.head(owner, path).status, http.StatusNotFound, "HEAD %s", path)
		}
		expect(t, f.count("SELECT COUNT(*) FROM drive_items"), int64(0), "items")
		expect(t, f.expire(), int64(2), "removed")
		expect(t, f.temporaryFiles(), 0, "temporary files")
	})
}

func TestOtherUserHeadIs404(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		other := f.member("Other", "member")
		guest := f.member("Guest", "guest")
		driveID := f.sharedDrive("Team", nil)
		f.driveMember(driveID, owner, "manager")
		f.driveMember(driveID, other, "editor")
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 4))

		// Even an editor of the same drive cannot see or touch someone else's upload.
		expect(t, f.head(other, path).status, http.StatusNotFound, "other HEAD")
		expect(t, f.patch(other, path, 0, []byte("abcd")).status, http.StatusNotFound, "other PATCH")
		expect(t, f.deleteUpload(other, path).status, http.StatusNotFound, "other DELETE")
		expect(t, f.head(guest, path).status, http.StatusNotFound, "guest HEAD")
		expect(t, f.create(guest, driveID, nil, "g.bin", 4).status, http.StatusNotFound, "guest create")
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")

		// The creator ends it (termination): the row and the staging file go.
		staging := f.stagingPath(uploadID)
		expect(t, exists(staging), true, "staging before")
		deleted := f.deleteUpload(owner, path)
		expect(t, deleted.status, http.StatusNoContent, "DELETE")
		expect(t, deleted.h("Tus-Resumable"), tusVersion, "Tus-Resumable")
		expect(t, f.uploadsCount(), int64(0), "uploads")
		expect(t, exists(staging), false, "staging after")
		expect(t, f.head(owner, path).status, http.StatusNotFound, "HEAD after")
	})
}

func TestExpiredUploadIsRemovedByJob(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 8))
		_, fresh := f.location(f.create(owner, driveID, nil, "b.bin", 8))
		expect(t, f.patch(owner, path, 0, []byte("abcd")).status, http.StatusNoContent, "patch")
		now := timestamp.Now().Int64()
		// A day from creation for the untouched upload; a day from its last chunk for the other.
		expect(t, f.count("SELECT expires_at - created_at FROM drive_uploads WHERE id = $1", fresh), dayMillis,
			"untouched")
		written := f.count("SELECT expires_at - created_at FROM drive_uploads WHERE id = $1", uploadID)
		expect(t, written >= dayMillis, true, "written %d", written)
		f.exec("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2", now-1, uploadID)
		// An expired upload answers 404 before the job runs.
		expect(t, f.head(owner, path).status, http.StatusNotFound, "HEAD")
		staging := f.stagingPath(uploadID)
		expect(t, exists(staging), true, "staging before")

		expect(t, f.expire(), int64(1), "removed")
		expect(t, exists(staging), false, "staging after")
		expect(t, deref(f.text("SELECT id FROM drive_uploads")), fresh.String(), "left")
		expect(t, f.uploadsCount(), int64(1), "uploads")
		// Running again is harmless.
		expect(t, f.expire(), int64(0), "again")
	})
}

func TestViewerCannotCreateUpload404Or403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		viewer := f.member("Viewer", "member")
		stranger := f.member("Stranger", "member")
		driveID := f.sharedDrive("Team", nil)
		f.driveMember(driveID, viewer, "viewer")
		folder := f.item(driveID, nil, "Docs", true)

		expect(t, f.create(viewer, driveID, nil, "a.bin", 4).status, http.StatusForbidden, "root")
		expect(t, f.create(viewer, driveID, &folder, "a.bin", 4).status, http.StatusForbidden, "inside")
		expect(t, f.create(stranger, driveID, &folder, "a.bin", 4).status, http.StatusNotFound, "hidden")
		expect(t, f.create(stranger, id.New(), nil, "a.bin", 4).status, http.StatusNotFound, "unknown")
		expect(t, f.uploadsCount(), int64(0), "uploads")

		// A share as editor on the folder is enough.
		f.share(folder, stranger, "editor")
		shared := f.create(stranger, driveID, &folder, "a.bin", 4)
		expect(t, shared.status, http.StatusCreated, "shared %s", shared.raw)

		// A bad name is a validation error.
		expect(t, f.create(stranger, driveID, &folder, "a/b", 4).status, http.StatusUnprocessableEntity, "bad")
	})
}

func TestConcurrentPatchOneWinsOther409(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 8))

		// Another server holds the upload while it writes the chunk at offset 0.
		f.exec("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2", timestamp.Now().Int64()+60_000, uploadID)
		busy := f.patch(owner, path, 0, []byte("abcd"))
		expect(t, busy.status, http.StatusConflict, "busy")
		expect(t, busy.body().str("code"), "upload_busy", "code")
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")
		expect(t, len(f.staged(uploadID)), 0, "staged")

		// A stale lease (its server died) does not block the upload.
		f.exec("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2", timestamp.Now().Int64()-1, uploadID)

		// Two PATCHes at the same offset at once: one writes, the other gets 409.
		var wait sync.WaitGroup
		statuses := make([]int, 2)
		for i, chunk := range []string{"abcd", "wxyz"} {
			wait.Add(1)
			go func() {
				defer wait.Done()
				request := httptest.NewRequest("PATCH", path, strings.NewReader(chunk))
				request.Header.Set("Authorization", owner.auth)
				request.Header.Set("Tus-Resumable", tusVersion)
				request.Header.Set("Content-Type", offsetType)
				request.Header.Set("Upload-Offset", "0")
				request.Header.Set("Content-Length", "4")
				recorder := httptest.NewRecorder()
				f.router.ServeHTTP(recorder, request)
				statuses[i] = recorder.Code
			}()
		}
		wait.Wait()
		slices.Sort(statuses)
		expect(t, statuses[0], http.StatusNoContent, "statuses %v", statuses)
		expect(t, statuses[1], http.StatusConflict, "statuses %v", statuses)
		expect(t, f.uploadOffset(uploadID), int64(4), "offset")
		expect(t, f.leaseOf(uploadID) == nil, true, "lease")
		staged := string(f.staged(uploadID))
		expect(t, staged == "abcd" || staged == "wxyz", true, "staged %q", staged)
	})
}

func TestOtherTusVersionIs412(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		r := f.send("POST", f.uploadsPath(), &f.owner, []string{"Tus-Resumable", "0.2.2", "Upload-Length", "4"},
			nil)
		expect(t, r.status, http.StatusPreconditionFailed, "status")
		expect(t, r.h("Tus-Version"), tusVersion, "Tus-Version")
		expect(t, r.h("Tus-Resumable"), tusVersion, "Tus-Resumable")
	})
}

func TestS3UploadPartsCompleteOnLastPatch(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		bucket, stats := f.useFakeS3()
		part := 5 * 1024 * 1024
		size := part + 3
		path, uploadID := f.location(f.create(owner, driveID, nil, "movie.mp4", size))
		expect(t, deref(f.text("SELECT storage FROM drive_uploads WHERE id = $1", uploadID)), "s3", "storage")
		key := deref(f.text("SELECT staging_key FROM drive_uploads WHERE id = $1", uploadID))
		expect(t, stats.UploadsInFlight(), 1, "in flight")

		// A part below S3's 5 MiB minimum that is not the last one is refused.
		small := f.patch(owner, path, 0, make([]byte, 1024))
		expect(t, small.status, http.StatusBadRequest, "small")
		expect(t, small.body().str("code"), "part_too_small", "code")
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")

		data := make([]byte, part)
		for i := range data {
			data[i] = byte(i % 251)
		}
		first := f.patch(owner, path, 0, data)
		expect(t, first.status, http.StatusNoContent, "first %s", first.raw)
		expect(t, stats.CompletedUploads(), 0, "completed")
		last := f.patch(owner, path, part, []byte("end"))
		expect(t, last.status, http.StatusNoContent, "last %s", last.raw)
		expect(t, last.h("Orbit-Item-Id") != "", true, "item")

		uploads := stats.PartUploads()
		expect(t, len(uploads), 2, "parts")
		expect(t, [2]int{int(uploads[0].Number), uploads[0].Bytes}, [2]int{1, part}, "first part")
		expect(t, [2]int{int(uploads[1].Number), uploads[1].Bytes}, [2]int{2, 3}, "second part")
		// The last PATCH joins the parts into the staging object.
		expect(t, stats.CompletedUploads(), 1, "completed")
		expect(t, stats.UploadsInFlight(), 0, "in flight")
		stored, found, err := bucket.GetBytes(context.Background(), key)
		if err != nil || !found {
			t.Fatalf("staging object: %v %v", found, err)
		}
		expect(t, bytes.Equal(stored, append(data, "end"...)), true, "joined bytes")
		var parts []any
		if err := json.Unmarshal([]byte(deref(f.text("SELECT parts FROM drive_uploads WHERE id = $1", uploadID))),
			&parts); err != nil {
			t.Fatal(err)
		}
		expect(t, len(parts), 2, "stored parts")
		// No request temp file is left on the disk.
		expect(t, f.temporaryFiles(), 0, "temporary files")

		// An expired S3 upload is aborted.
		_, other := f.location(f.create(owner, driveID, nil, "b.bin", size))
		expect(t, stats.UploadsInFlight(), 1, "in flight")
		f.exec("UPDATE drive_uploads SET expires_at = 0 WHERE id = $1", other)
		expect(t, f.expire(), int64(1), "removed")
		expect(t, stats.UploadsInFlight(), 0, "in flight")
	})
}

func TestInterruptedCompletionHealsOnHeadAndEmptyPatch(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		folder := f.item(driveID, nil, "Inbox", true)
		for _, heal := range []string{"HEAD", "PATCH"} {
			path, uploadID := f.location(f.create(owner, driveID, &folder, heal+".bin", 8))
			expect(t, f.patch(owner, path, 0, []byte("abcd")).status, http.StatusNoContent, "%s first", heal)
			// The folder goes to the trash before the last chunk: the bytes are kept, the completion fails.
			f.setTrashed(folder, true)
			last := f.patch(owner, path, 4, []byte("efgh"))
			expect(t, last.status, http.StatusNotFound, "%s last: %s", heal, last.raw)
			expect(t, f.uploadOffset(uploadID), int64(8), "%s offset", heal)
			expect(t, f.itemOf(uploadID) == nil, true, "%s item", heal)
			expect(t, f.leaseOf(uploadID) == nil, true, "%s lease", heal)
			// While the folder stays in the trash, HEAD answers the completion's error.
			expect(t, f.head(owner, path).status, http.StatusNotFound, "%s HEAD in the trash", heal)

			f.setTrashed(folder, false)
			var healed reply
			if heal == "HEAD" {
				healed = f.head(owner, path)
				expect(t, healed.status, http.StatusOK, "HEAD heal")
			} else {
				healed = f.patch(owner, path, 8, nil)
				expect(t, healed.status, http.StatusNoContent, "PATCH heal %s", healed.raw)
			}
			expect(t, healed.h("Upload-Offset"), "8", "%s offset", heal)
			itemID := healed.h("Orbit-Item-Id")
			expect(t, itemID != "", true, "%s item", heal)
			expect(t, deref(f.itemOf(uploadID)), itemID, "%s linked", heal)
			expect(t, deref(f.text("SELECT status FROM drive_items WHERE id = $1", itemID)), "processing", "status")
			expect(t, deref(f.text("SELECT parent_id FROM drive_items WHERE id = $1", itemID)), folder.String(),
				"parent")
			// Asking again returns the same item.
			expect(t, f.head(owner, path).h("Orbit-Item-Id"), itemID, "%s again", heal)
		}
		expect(t, f.count("SELECT COUNT(*) FROM jobs WHERE kind = 'drive.finalize'"), int64(2), "finalize jobs")
	})
}

func TestPatchMovesExpiryForward(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 8))
		// The upload has been idle for most of a day.
		f.exec("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2", timestamp.Now().Int64()+60_000, uploadID)
		before := timestamp.Now().Int64()
		r := f.patch(owner, path, 0, []byte("abcd"))
		expect(t, r.status, http.StatusNoContent, "patch")
		expect(t, r.h("Upload-Expires") != "", true, "Upload-Expires")
		expires := f.count("SELECT expires_at FROM drive_uploads WHERE id = $1", uploadID)
		expect(t, expires >= before+dayMillis, true, "expires %d", expires)
		// An expired upload cannot be revived by a PATCH.
		f.exec("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2", before-1, uploadID)
		expect(t, f.patch(owner, path, 4, []byte("efgh")).status, http.StatusNotFound, "expired")
	})
}

func TestDeleteWhileLeasedIs409(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 8))
		f.exec("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2", timestamp.Now().Int64()+60_000, uploadID)
		busy := f.deleteUpload(owner, path)
		expect(t, busy.status, http.StatusConflict, "busy")
		expect(t, busy.body().str("code"), "upload_busy", "code")
		expect(t, f.uploadsCount(), int64(1), "uploads")
		expect(t, exists(f.stagingPath(uploadID)), true, "staging")
		// The expiry job leaves a leased upload alone too.
		f.exec("UPDATE drive_uploads SET expires_at = 0 WHERE id = $1", uploadID)
		expect(t, f.expire(), int64(0), "removed")
		expect(t, f.uploadsCount(), int64(1), "uploads")
	})
}

func TestDroppedPatchLeavesNoTempFileOrLease(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 100))
		server := httptest.NewServer(f.router)
		defer server.Close()
		// The client sends 10 of 50 bytes and then hangs; then it goes away.
		body, writer := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		request, err := http.NewRequestWithContext(ctx, "PATCH", server.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		request.ContentLength = 50
		request.Header.Set("Authorization", owner.auth)
		request.Header.Set("Tus-Resumable", tusVersion)
		request.Header.Set("Content-Type", offsetType)
		request.Header.Set("Upload-Offset", "0")
		done := make(chan struct{})
		go func() {
			defer close(done)
			if response, err := server.Client().Do(request); err == nil {
				response.Body.Close()
				t.Errorf("the request should not finish: %d", response.StatusCode)
			}
		}()
		if _, err := writer.Write([]byte("0123456789")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
			t.Fatal("the request should still be waiting")
		case <-time.After(500 * time.Millisecond):
		}
		cancel()
		writer.CloseWithError(errors.New("client went away"))
		<-done

		// The server sees the connection end and cleans up.
		want := "upload-drive-" + uploadID.String()
		deadline := time.Now().Add(10 * time.Second)
		for strings.Join(f.temporaryNames(), ",") != want && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		expect(t, strings.Join(f.temporaryNames(), ","), want, "temporary files")
		expect(t, f.leaseOf(uploadID) == nil, true, "lease")
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")
		expect(t, f.patch(owner, path, 0, bytes.Repeat([]byte{1}, 50)).status, http.StatusNoContent, "resumed")
	})
}

func TestPatchAfterLosingAccessIs404Or403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		member := f.member("Member", "member")
		driveID := f.sharedDrive("Team", nil)
		f.driveMember(driveID, member, "editor")
		path, uploadID := f.location(f.create(member, driveID, nil, "a.bin", 8))
		setRole := func(role string) {
			f.exec("DELETE FROM drive_members WHERE drive_id = $1 AND user_id = $2", driveID, member.id)
			if role != "" {
				f.driveMember(driveID, member, role)
			}
		}
		setRole("viewer")
		expect(t, f.patch(member, path, 0, []byte("abcd")).status, http.StatusForbidden, "viewer")
		setRole("")
		expect(t, f.patch(member, path, 0, []byte("abcd")).status, http.StatusNotFound, "outsider")
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")
		expect(t, f.leaseOf(uploadID) == nil, true, "lease")
		setRole("editor")
		expect(t, f.patch(member, path, 0, []byte("abcd")).status, http.StatusNoContent, "editor")
	})
}

func TestHeadWhileCompletionRunsIs423(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		path, uploadID := f.location(f.create(owner, driveID, nil, "a.bin", 8))
		expect(t, f.patch(owner, path, 0, []byte("abcd")).status, http.StatusNoContent, "patch")
		// All bytes are in and another request (the last PATCH, on any server) holds the lease while it completes.
		f.exec("UPDATE drive_uploads SET upload_offset = 8, lease_until = $1 WHERE id = $2",
			timestamp.Now().Int64()+60_000, uploadID)
		// 423 (which tus clients retry), never a 409 that would make them upload the file again.
		locked := f.head(owner, path)
		expect(t, locked.status, http.StatusLocked, "HEAD")
		expect(t, locked.h("Tus-Resumable"), tusVersion, "Tus-Resumable")
		empty := f.patch(owner, path, 8, nil)
		expect(t, empty.status, http.StatusLocked, "PATCH")
		expect(t, empty.body().str("code"), "upload_locked", "code")
		expect(t, f.itemOf(uploadID) == nil, true, "item")

		// The holder died: once its lease runs out, HEAD completes the upload.
		f.exec("UPDATE drive_uploads SET lease_until = $1 WHERE id = $2", timestamp.Now().Int64()-1, uploadID)
		healed := f.head(owner, path)
		expect(t, healed.status, http.StatusOK, "healed")
		expect(t, healed.h("Orbit-Item-Id") != "", true, "item header")
		expect(t, f.itemOf(uploadID) != nil, true, "item")
	})
}

// Finalize (drive.finalize)

var pngStart = []byte("\x89PNG\r\n\x1a\n")

// largePNG is a noisy PNG wider than the 2560 px limit: over 512 KiB, and smaller once shrunk.
func largePNG(t *testing.T, seed uint32) []byte {
	t.Helper()
	picture := image.NewRGBA(image.Rect(0, 0, 3000, 600))
	state := seed
	next := func() uint8 {
		state = state*1_664_525 + 1_013_904_223
		return uint8(state >> 24)
	}
	for y := 0; y < 600; y++ {
		for x := 0; x < 3000; x++ {
			picture.SetRGBA(x, y, color.RGBA{next(), next(), next(), 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, picture); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestFinalizeMarksItemReadyWithSniffedType(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		// The client declares application/pdf (see create); the bytes are a PNG.
		picture := append(append([]byte{}, pngStart...), "rest of the image"...)
		uploadID, itemID := f.uploadFile(f.owner, driveID, nil, "picture.pdf", picture)
		staging := f.stagingPath(uploadID)
		expect(t, exists(staging), true, "staging")

		f.finalize(uploadID)
		state := f.itemState(itemID)
		expect(t, state.status, "ready", "status")
		expect(t, deref(state.mediaType), "image/png", "media type")
		expect(t, state.size, int64(len(picture)), "size")
		expect(t, bytes.Equal(f.blobBytes(deref(state.blob)), picture), true, "blob bytes")
		// The staging, its hard link and the upload row are gone.
		expect(t, exists(staging), false, "staging after")
		expect(t, f.temporaryFiles(), 0, "temporary files")
		expect(t, f.uploadsCount(), int64(0), "uploads")
		expect(t, f.count("SELECT COUNT(*) FROM pending_uploads"), int64(1), "pending uploads")
		expect(t, deref(f.text("SELECT state FROM pending_uploads")), "complete", "pending state")

		// Bytes the sniffer does not know keep the declared type.
		uploadID, itemID = f.uploadFile(f.owner, driveID, nil, "notes.pdf", []byte("just some words"))
		f.finalize(uploadID)
		state = f.itemState(itemID)
		expect(t, state.status, "ready", "status")
		expect(t, deref(state.mediaType), "application/pdf", "declared type")
	})
}

func TestIdenticalBytesReuseExistingBlob(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		data := bytes.Repeat([]byte("quarterly numbers, the same in a task and in Drive"), 20)
		_, blob := f.taskAttachment("numbers.csv", data)
		used, blobs := f.storageUsed(), f.blobCount()

		uploadID, itemID := f.uploadFile(f.owner, driveID, nil, "numbers.csv", data)
		// Full now: only bytes the workspace stores already still fit.
		f.setInstance("workspace_storage_quota_bytes", used)
		f.finalize(uploadID)
		state := f.itemState(itemID)
		expect(t, state.status, "ready", "status")
		expect(t, deref(state.blob), blob, "blob")
		expect(t, f.storageUsed(), used, "storage used")
		expect(t, f.blobCount(), blobs, "blobs")
		expect(t, f.uploadsCount(), int64(0), "uploads")
	})
}

func TestLargePNGIsNotShrunk(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		picture := largePNG(t, 7)
		// A task attachment of these bytes would be stored smaller.
		if _, shrunk := files.ShrinkImage(picture); !shrunk {
			t.Fatal("the image should shrink")
		}
		uploadID, itemID := f.uploadFile(f.owner, driveID, nil, "big.png", picture)
		f.finalize(uploadID)
		state := f.itemState(itemID)
		expect(t, state.status, "ready", "status")
		expect(t, deref(state.mediaType), "image/png", "media type")
		expect(t, state.size, int64(len(picture)), "size")
		expect(t, bytes.Equal(f.blobBytes(deref(state.blob)), picture), true, "the stored bytes equal the upload")
	})
}

func TestQuotaExceededAtFinalizeMarksFailed(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		f.setInstance("workspace_storage_quota_bytes", 1000)
		// Both fit when they are created: uploads in progress count only until their item exists.
		first, firstItem := f.uploadFile(f.owner, driveID, nil, "a.bin", bytes.Repeat([]byte{1}, 600))
		second, secondItem := f.uploadFile(f.owner, driveID, nil, "b.bin", bytes.Repeat([]byte{2}, 600))
		staging := f.stagingPath(second)

		f.finalize(first)
		expect(t, f.itemState(firstItem).status, "ready", "first")
		f.finalize(second)
		state := f.itemState(secondItem)
		expect(t, state.status, "failed", "second")
		expect(t, state.blob == nil, true, "blob")
		expect(t, f.blobCount(), int64(1), "blobs")
		expect(t, f.storageUsed(), int64(600), "storage used")
		expect(t, exists(staging), false, "staging")
		expect(t, f.temporaryFiles(), 0, "temporary files")
		expect(t, f.uploadsCount(), int64(0), "uploads")
		expect(t, f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.file_upload_failed' "+
			"AND resource_id = $1", secondItem), int64(1), "audit")
	})
}

func TestMissingStagingMarksFailed(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		uploadID, itemID := f.uploadFile(f.owner, driveID, nil, "gone.bin", []byte("bytes that go"))
		// Reconcile removed the staging file of an upload that waited too long.
		if err := os.Remove(f.stagingPath(uploadID)); err != nil {
			t.Fatal(err)
		}
		f.finalize(uploadID)
		state := f.itemState(itemID)
		expect(t, state.status, "failed", "status")
		expect(t, state.blob == nil, true, "blob")
		expect(t, f.uploadsCount(), int64(0), "uploads")
		// Once more is a no-op.
		f.finalize(uploadID)
		expect(t, f.itemState(itemID).status, "failed", "status again")
	})
}

func TestFinalizeIsIdempotent(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		uploadID, itemID := f.uploadFile(f.owner, driveID, nil, "a.txt", []byte("first file"))
		f.finalize(uploadID)
		ready := f.itemState(itemID)
		expect(t, ready.status, "ready", "status")
		f.finalize(uploadID)
		again := f.itemState(itemID)
		expect(t, again.status+deref(again.blob)+deref(again.mediaType), ready.status+deref(ready.blob)+
			deref(ready.mediaType), "state")
		expect(t, f.blobCount(), int64(1), "blobs")

		// A run that committed but stopped before its cleanup: the next run only cleans up.
		crashed, crashedItem := f.uploadFile(f.owner, driveID, nil, "b.txt", []byte("second file"))
		f.exec("UPDATE drive_items SET status = 'ready', blob_id = $1 WHERE id = $2", ready.blob, crashedItem)
		staging := f.stagingPath(crashed)
		expect(t, exists(staging), true, "staging")
		f.finalize(crashed)
		expect(t, exists(staging), false, "staging after")
		expect(t, f.uploadsCount(), int64(0), "uploads")
		expect(t, deref(f.itemState(crashedItem).blob), deref(ready.blob), "blob")
		expect(t, f.blobCount(), int64(1), "blobs")

		// Such a row that nothing runs again goes with the expiry job, with its staging.
		left, leftItem := f.uploadFile(f.owner, driveID, nil, "c.txt", []byte("third file"))
		f.exec("UPDATE drive_items SET status = 'failed' WHERE id = $1", leftItem)
		f.exec("UPDATE drive_uploads SET expires_at = 0 WHERE id = $1", left)
		staging = f.stagingPath(left)
		expect(t, f.expire(), int64(1), "removed")
		expect(t, exists(staging), false, "staging")
		expect(t, f.uploadsCount(), int64(0), "uploads")
	})
}

func TestTrashedItemStillGetsItsFile(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		uploadID, itemID := f.uploadFile(f.owner, driveID, nil, "kept.txt", []byte("restore me later"))
		f.setTrashed(itemID, true)
		f.finalize(uploadID)
		state := f.itemState(itemID)
		expect(t, state.status, "ready", "status")
		expect(t, string(f.blobBytes(deref(state.blob))), "restore me later", "bytes")
	})
}

func TestS3FinalizeCopiesStagingIntoBlob(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		bucket, stats := f.useFakeS3()
		ctx := context.Background()
		data := append(append([]byte{}, pngStart...), bytes.Repeat([]byte{9}, 4096)...)
		objectOf := func(key string) ([]byte, bool) {
			t.Helper()
			stored, found, err := bucket.GetBytes(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			return stored, found
		}

		uploadID, itemID := f.uploadFile(f.owner, driveID, nil, "photo.png", data)
		staging := deref(f.text("SELECT staging_key FROM drive_uploads WHERE id = $1", uploadID))
		if _, found := objectOf(staging); !found {
			t.Fatal("no staging object")
		}
		parts := len(stats.PartUploads())
		f.finalize(uploadID)
		state := f.itemState(itemID)
		expect(t, state.status, "ready", "status")
		expect(t, deref(state.mediaType), "image/png", "media type")
		blob := deref(state.blob)
		key := f.blobKey(blob)
		// Copied on the bucket's server: no bytes were uploaded again.
		copies := stats.ObjectCopies()
		expect(t, len(copies), 1, "copies")
		expect(t, copies[0], [2]string{staging, key}, "copy")
		expect(t, len(stats.PartUploads()), parts, "parts")
		stored, _ := objectOf(key)
		expect(t, bytes.Equal(stored, data), true, "blob object")
		_, found := objectOf(staging)
		expect(t, found, false, "staging object")
		expect(t, bytes.Equal(f.blobBytes(blob), data), true, "blob bytes")
		expect(t, f.uploadsCount(), int64(0), "uploads")

		// The same bytes again: the blob is reused, nothing is copied, the staging object goes.
		again, againItem := f.uploadFile(f.owner, driveID, nil, "copy.png", data)
		againStaging := deref(f.text("SELECT staging_key FROM drive_uploads WHERE id = $1", again))
		f.finalize(again)
		state = f.itemState(againItem)
		expect(t, state.status, "ready", "again")
		expect(t, deref(state.blob), blob, "again blob")
		expect(t, len(stats.ObjectCopies()), 1, "copies")
		_, found = objectOf(againStaging)
		expect(t, found, false, "again staging")

		// A staging object that is gone fails the item.
		gone, goneItem := f.uploadFile(f.owner, driveID, nil, "gone.png", []byte("lost bytes"))
		goneStaging := deref(f.text("SELECT staging_key FROM drive_uploads WHERE id = $1", gone))
		if err := bucket.Delete(ctx, goneStaging); err != nil {
			t.Fatal(err)
		}
		f.finalize(gone)
		expect(t, f.itemState(goneItem).status, "failed", "gone")
		expect(t, f.uploadsCount(), int64(0), "uploads")
	})
}

func TestS3FinalizeDedupeDoesNotSelfCopyLargeObjects(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		_, stats := f.useFakeS3()
		data := bytes.Repeat([]byte("the same large video, twice"), 64)

		first, firstItem := f.uploadFile(f.owner, driveID, nil, "a.mp4", data)
		f.finalize(first)
		expect(t, f.itemState(firstItem).status, "ready", "first")
		expect(t, len(stats.ObjectCopies()), 1, "copies")

		// The blob is in the bucket: a HEAD finds it. A self-copy would fail above S3's 5 GiB copy limit.
		second, secondItem := f.uploadFile(f.owner, driveID, nil, "b.mp4", data)
		f.finalize(second)
		state := f.itemState(secondItem)
		expect(t, state.status, "ready", "second")
		expect(t, deref(state.blob), deref(f.itemState(firstItem).blob), "blob")
		expect(t, stats.SelfCopies(), 0, "self copies")
		expect(t, len(stats.ObjectCopies()), 1, "copies")
		expect(t, f.uploadsCount(), int64(0), "uploads")
	})
}

func TestStuckProcessingUploadFailsOnExpiry(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		driveID := f.personalDrive(f.owner)
		now := timestamp.Now().Int64()
		// Its finalize job died for good: nothing will finish the item.
		stuck, stuckItem := f.uploadFile(f.owner, driveID, nil, "stuck.bin", []byte("never finalized"))
		// Only just expired: a retry of its job can still run.
		recent, recentItem := f.uploadFile(f.owner, driveID, nil, "recent.bin", []byte("still retrying"))
		f.exec("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2", now-dayMillis-1000, stuck)
		f.exec("UPDATE drive_uploads SET expires_at = $1 WHERE id = $2", now-1000, recent)
		staging := f.stagingPath(stuck)

		expect(t, f.expire(), int64(1), "removed")
		state := f.itemState(stuckItem)
		expect(t, state.status, "failed", "stuck")
		expect(t, state.blob == nil, true, "blob")
		expect(t, exists(staging), false, "staging")
		expect(t, f.count("SELECT COUNT(*) FROM audit_events WHERE action = 'drive.file_upload_failed' "+
			"AND resource_id = $1", stuckItem), int64(1), "audit")
		expect(t, f.itemState(recentItem).status, "processing", "recent")
		expect(t, f.uploadsCount(), int64(1), "uploads")
		expect(t, deref(f.text("SELECT id FROM drive_uploads")), recent.String(), "left")

		// Running again is harmless, and a late finalize of the failed item only cleans up.
		expect(t, f.expire(), int64(0), "again")
		f.finalize(stuck)
		expect(t, f.itemState(stuckItem).status, "failed", "late finalize")
	})
}

func TestTokenTusUploadCompletes(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		token := f.tokenUser(owner, apitokens.DriveWrite)
		created := f.send("POST", f.public("/uploads"), &token, []string{"Tus-Resumable", tusVersion,
			"Upload-Length", "11", "Upload-Metadata", metadata("drive_id", driveID.String(), "name", "api.txt")}, nil)
		path, uploadID := f.location(created)
		// The Location points back into the public API, so the client keeps using its token.
		expect(t, strings.HasPrefix(path, "/api/public/v1/"), true, "Location %s", path)

		state := f.head(token, path)
		expect(t, state.status, http.StatusOK, "HEAD")
		expect(t, state.h("Upload-Offset"), "0", "offset")
		first := f.patch(token, path, 0, []byte("hello "))
		expect(t, first.status, http.StatusNoContent, "first %s", first.raw)
		last := f.patch(token, path, 6, []byte("world"))
		expect(t, last.status, http.StatusNoContent, "last %s", last.raw)
		itemID := last.h("Orbit-Item-Id")
		expect(t, deref(f.text("SELECT created_by FROM drive_items WHERE id = $1", itemID)), owner.id.String(),
			"created_by")
		expect(t, f.uploadOffset(uploadID), int64(11), "offset")

		// Another user's token does not see the upload, and a session still works on the session route.
		other := f.member("Otto", "admin")
		otherToken := f.tokenUser(other, apitokens.DriveWrite)
		expect(t, f.head(otherToken, path).status, http.StatusNotFound, "other token")
		sessionPath := strings.Replace(path, "/api/public/v1/", "/api/v1/", 1)
		expect(t, f.head(owner, sessionPath).status, http.StatusOK, "session")
		// A session is not a token on the public path.
		expect(t, f.head(owner, path).status, http.StatusUnauthorized, "session on the public path")
	})
}

func TestDriveReadTokenCannotPatchTus403(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		write := f.tokenUser(owner, apitokens.DriveWrite)
		read := f.tokenUser(owner, apitokens.DriveRead)
		headers := []string{"Tus-Resumable", tusVersion, "Upload-Length", "5",
			"Upload-Metadata", metadata("drive_id", driveID.String(), "name", "ro.txt")}
		refused := f.send("POST", f.public("/uploads"), &read, headers, nil)
		expect(t, refused.status, http.StatusForbidden, "refused %s", refused.raw)
		expect(t, refused.body().str("code"), "insufficient_scope", "code")
		expect(t, f.uploadsCount(), int64(0), "uploads")

		path, uploadID := f.location(f.send("POST", f.public("/uploads"), &write, headers, nil))
		for name, r := range map[string]reply{
			"HEAD":   f.head(read, path),
			"PATCH":  f.patch(read, path, 0, []byte("abc")),
			"DELETE": f.deleteUpload(read, path),
		} {
			expect(t, r.status, http.StatusForbidden, "%s %s", name, r.raw)
		}
		expect(t, f.uploadOffset(uploadID), int64(0), "offset")
	})
}

func TestDeletingAFolderExpiresItsPendingUploads(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		folder := f.item(driveID, nil, "Inbox", true)
		// full has all its bytes, but its completion failed while the folder was in the trash; partial has half.
		fullPath, full := f.location(f.create(owner, driveID, &folder, "full.bin", 8))
		partialPath, partial := f.location(f.create(owner, driveID, &folder, "partial.bin", 8))
		for _, path := range []string{fullPath, partialPath} {
			r := f.patch(owner, path, 0, []byte("abcd"))
			expect(t, r.status, http.StatusNoContent, "patch %s", r.raw)
		}
		f.must(http.StatusOK, "POST", f.path("/items/trash"), owner, map[string]any{"item_ids": []string{
			folder.String()}})
		last := f.patch(owner, fullPath, 4, []byte("efgh"))
		expect(t, last.status, http.StatusNotFound, "last %s", last.raw)
		expect(t, f.uploadOffset(full), int64(8), "offset")

		f.must(http.StatusNoContent, "DELETE", f.path("/items/"+folder.String()), owner, nil)

		now := timestamp.Now().Int64()
		for _, uploadID := range []id.ID{full, partial} {
			expires := f.count("SELECT expires_at FROM drive_uploads WHERE id = $1", uploadID)
			expect(t, expires <= now, true, "expires_at %d", expires)
			expect(t, f.text("SELECT parent_id FROM drive_uploads WHERE id = $1", uploadID) == nil, true, "parent")
		}
		// Neither completes now, and nothing lands at the root of the drive.
		expect(t, f.head(owner, fullPath).status, http.StatusNotFound, "HEAD")
		expect(t, f.patch(owner, fullPath, 8, nil).status, http.StatusNotFound, "empty PATCH")
		expect(t, f.patch(owner, partialPath, 4, []byte("efgh")).status, http.StatusNotFound, "partial PATCH")
		expect(t, f.count("SELECT COUNT(*) FROM drive_items WHERE drive_id = $1", driveID), int64(0), "items")

		// The hourly job aborts the staging and removes the rows.
		stagings := []string{f.stagingPath(full), f.stagingPath(partial)}
		for _, staging := range stagings {
			expect(t, exists(staging), true, "staging %s", staging)
		}
		expect(t, f.expire(), int64(2), "removed")
		for _, staging := range stagings {
			expect(t, exists(staging), false, "staging %s", staging)
		}
		expect(t, f.uploadsCount(), int64(0), "uploads")
	})
}

func TestUploadIntoAFolderMovedToAnotherDriveCompletesThere(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		shared := f.sharedDrive("Team", nil)
		f.driveMember(shared, owner, "manager")
		folder := f.item(driveID, nil, "Inbox", true)
		path, uploadID := f.location(f.create(owner, driveID, &folder, "a.bin", 8))
		r := f.patch(owner, path, 0, []byte("abcd"))
		expect(t, r.status, http.StatusNoContent, "first %s", r.raw)
		f.exec("UPDATE drive_items SET drive_id = $1 WHERE id = $2", shared, folder)

		last := f.patch(owner, path, 4, []byte("efgh"))
		expect(t, last.status, http.StatusNoContent, "last %s", last.raw)
		itemID := deref(f.itemOf(uploadID))
		expect(t, deref(f.text("SELECT drive_id FROM drive_items WHERE id = $1", itemID)), shared.String(), "drive")
		expect(t, deref(f.text("SELECT parent_id FROM drive_items WHERE id = $1", itemID)), folder.String(),
			"parent")
	})
}

func TestS3JoinThatFailsAnswers423AndHealsLater(t *testing.T) {
	eachBackend(t, func(t *testing.T, f *fixture) {
		owner := f.owner
		driveID := f.personalDrive(owner)
		_, stats := f.useFakeS3()
		part := 5 * 1024 * 1024
		size := part + 3
		path, uploadID := f.location(f.create(owner, driveID, nil, "movie.mp4", size))
		first := f.patch(owner, path, 0, bytes.Repeat([]byte{7}, part))
		expect(t, first.status, http.StatusNoContent, "first %s", first.raw)
		// A wrong ETag makes S3 refuse the join, and the staging object does not exist: the outcome is not known
		// to be a success, so the client is told to retry.
		parts := deref(f.text("SELECT parts FROM drive_uploads WHERE id = $1", uploadID))
		broken := strings.ReplaceAll(parts, `"etag":"`, `"etag":"x`)
		expect(t, broken != parts, true, "broken parts")
		f.exec("UPDATE drive_uploads SET parts = $1 WHERE id = $2", broken, uploadID)

		last := f.patch(owner, path, part, []byte("end"))
		expect(t, last.status, http.StatusLocked, "last %s", last.raw)
		expect(t, last.body().str("code"), "upload_locked", "code")
		expect(t, f.uploadOffset(uploadID), int64(size), "offset")
		expect(t, f.itemOf(uploadID) == nil, true, "item")
		expect(t, f.leaseOf(uploadID) == nil, true, "lease")
		expect(t, stats.CompletedUploads(), 0, "completed")
		// Once S3 accepts the join, the client's HEAD completes the upload.
		fixed := deref(f.text("SELECT parts FROM drive_uploads WHERE id = $1", uploadID))
		f.exec("UPDATE drive_uploads SET parts = $1 WHERE id = $2",
			strings.ReplaceAll(fixed, `"etag":"x`, `"etag":"`), uploadID)
		healed := f.head(owner, path)
		expect(t, healed.status, http.StatusOK, "healed")
		expect(t, healed.h("Orbit-Item-Id") != "", true, "item")
		expect(t, stats.CompletedUploads(), 1, "completed")
	})
}
