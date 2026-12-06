package workspacestorage

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/hooks"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// Services are what the bucket routes need of the running server.
type Services struct {
	// Applied is the storage the server uses; the routes make it use a saved or removed bucket at once.
	Applied *objectstorage.Applied
	// Blobs reports how many files still wait to move.
	Blobs *files.TieredBlobStore
	// Environment is the ORBIT_* storage overrides.
	Environment *config.InstanceConfig
	// AppKey encrypts the secret key; nil makes saving a bucket a 503.
	AppKey *config.AppKey
}

type routes struct {
	auth     *session.Authenticator
	store    *Store
	services Services
}

// Register adds the storage routes of a workspace.
func Register(r *httpx.Router, auth *session.Authenticator, store *Store, services Services) {
	h := &routes{auth: auth, store: store, services: services}
	const base = "/api/v1/workspaces/{workspace_id}/storage"
	r.Handle("GET "+base, h.storage)
	r.Handle("DELETE "+base+"/files/{file_id}", h.deleteFile)
	r.Handle("GET "+base+"/bucket", h.getBucket)
	r.Handle("PUT "+base+"/bucket", h.saveBucket)
	r.Handle("DELETE "+base+"/bucket", h.removeBucket)
}

type storageQuery struct {
	// How many of the largest files to list for an admin: 1 to 500 (default 10).
	Files *uint32 `json:"files"`
	// How many of the largest files to skip first, for the next pages (default 0).
	Offset *uint32 `json:"offset"`
}

// storage is how many bytes of files the workspace stores, and its quota. Any member may read it.
func (h *routes) storage(c *httpx.Ctx) error {
	var query storageQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	files, offset := uint32(10), uint32(0)
	if query.Files != nil {
		files = max(*query.Files, 1)
	}
	if query.Offset != nil {
		offset = *query.Offset
	}
	storage, err := h.store.Storage(c.Context(), workspaceID, actorID, files, offset)
	if err != nil {
		return problem(err)
	}
	return c.OK(storage)
}

// deleteFile deletes a stored file (one of the storage's largest files) for an admin. Tasks, pages and chat
// messages keep their link to it, which then says "Deleted file".
func (h *routes) deleteFile(c *httpx.Ctx) error {
	workspaceID, actorID, err := h.scope(c)
	if err != nil {
		return err
	}
	fileID, err := httpx.ParseID(c.Path("file_id"), notFound())
	if err != nil {
		return err
	}
	if err := h.store.DeleteFile(c.Context(), workspaceID, actorID, fileID, c.RequestID()); err != nil {
		return problem(err)
	}
	return c.NoContent()
}

// s3View is a saved bucket. The secret key is never returned.
type s3View struct {
	Endpoint    string `json:"endpoint"`
	Region      string `json:"region"`
	Bucket      string `json:"bucket"`
	Prefix      string `json:"prefix"`
	AccessKeyID string `json:"access_key_id"`
	PathStyle   bool   `json:"path_style"`
}

// bucketView is the S3 bucket that a workspace connected for its own files (WorkspaceBucketView).
type bucketView struct {
	// nil while the workspace uses the installation's storage.
	S3 *s3View `json:"s3"`
	// The bucket was removed: its files move back to the installation's storage, then it disappears.
	Removing bool `json:"removing"`
	// Orbit has not counted the files to move since the bucket was saved or removed yet.
	Checking bool `json:"checking"`
	// The workspace's files still waiting to move into the bucket (or back out of it).
	FilesToMove uint64 `json:"files_to_move"`
	// Why moving files stopped last time. Orbit retries every ten minutes.
	MoveError *string `json:"move_error"`
}

func (h *routes) bucketView(c *httpx.Ctx, workspaceID, userID id.ID) error {
	saved, err := h.store.Bucket(c.Context(), workspaceID, userID)
	if err != nil {
		return problem(err)
	}
	var moving files.BlobMoveStatus
	known := false
	if h.services.Blobs != nil {
		moving, known = h.services.Blobs.WorkspaceStatus(workspaceID.String())
	}
	view := bucketView{Checking: saved != nil && !known, FilesToMove: uint64(max(moving.Remaining, 0)),
		MoveError: moving.Error}
	if saved != nil {
		view.Removing = !saved.Active
		view.S3 = &s3View{Endpoint: saved.S3.Endpoint, Region: saved.S3.Region, Bucket: saved.S3.Bucket,
			Prefix: saved.S3.Prefix, AccessKeyID: saved.S3.AccessKeyID, PathStyle: saved.S3.PathStyle}
	}
	return c.OK(view)
}

// getBucket is the workspace's own bucket. Owners and admins only.
func (h *routes) getBucket(c *httpx.Ctx) error {
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	return h.bucketView(c, workspaceID, userID)
}

type s3Body struct {
	// `https://s3.eu-central-1.amazonaws.com`, `https://<account>.r2.cloudflarestorage.com`.
	Endpoint string `json:"endpoint"`
	// Empty: `us-east-1`.
	Region *string `json:"region"`
	Bucket string  `json:"bucket"`
	// Key prefix in the bucket. Empty: the bucket root.
	Prefix      *string `json:"prefix"`
	AccessKeyID string  `json:"access_key_id"`
	// Absent or empty: keep the saved secret key.
	SecretAccessKey *string `json:"secret_access_key"`
	// `endpoint/bucket/key` URLs instead of `bucket.endpoint/key`.
	PathStyle bool `json:"path_style" default:""`
}

func invalidStorage(field, detail string) *httpx.Error {
	return httpx.NewError(http.StatusUnprocessableEntity, "invalid_storage_settings", "Invalid storage settings",
		field+": "+detail)
}

// validatedS3 is the checked fields of an s3Body, without the secret key (validated_s3).
func validatedS3(body *s3Body) (objectstorage.S3Settings, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(body.Endpoint), "/")
	if !(strings.HasPrefix(endpoint, "https://") || strings.HasPrefix(endpoint, "http://")) || len(endpoint) > 2048 {
		return objectstorage.S3Settings{}, invalidStorage("endpoint", "enter the http(s) URL of the S3 server.")
	}
	bucket := strings.TrimSpace(body.Bucket)
	if len(bucket) < 3 || len(bucket) > 63 {
		return objectstorage.S3Settings{}, invalidStorage("bucket", "enter a bucket name of 3 to 63 characters.")
	}
	region := "us-east-1"
	if body.Region != nil {
		if trimmed := strings.TrimSpace(*body.Region); trimmed != "" {
			region = trimmed
		}
	}
	if len(region) > 64 {
		return objectstorage.S3Settings{}, invalidStorage("region", "use at most 64 characters.")
	}
	prefix := ""
	if body.Prefix != nil {
		prefix = strings.Trim(strings.TrimSpace(*body.Prefix), "/")
	}
	validPrefix := len(prefix) <= 512 && strings.IndexFunc(prefix, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_./", c))
	}) < 0
	for _, part := range strings.Split(prefix, "/") {
		validPrefix = validPrefix && part != "." && part != ".."
	}
	if !validPrefix {
		return objectstorage.S3Settings{}, invalidStorage("prefix",
			"use letters, digits, '-', '_', '.' and '/' (at most 512).")
	}
	accessKeyID := strings.TrimSpace(body.AccessKeyID)
	if accessKeyID == "" || len(accessKeyID) > 256 {
		return objectstorage.S3Settings{}, invalidStorage("access_key_id", "enter the access key.")
	}
	return objectstorage.S3Settings{Endpoint: endpoint, Region: region, Bucket: bucket, Prefix: prefix,
		AccessKeyID: accessKeyID, PathStyle: body.PathStyle}, nil
}

// saveBucket connects the workspace's own S3 bucket, after writing, reading and deleting a test object in it
// (502 storage_unreachable when that fails). Moving to another bucket or prefix needs the files back out of the
// old one first (409 storage_in_use).
func (h *routes) saveBucket(c *httpx.Ctx) error {
	var body s3Body
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	s3, err := validatedS3(&body)
	if err != nil {
		return err
	}
	ctx := c.Context()
	saved, err := h.store.Bucket(ctx, workspaceID, userID)
	if err != nil {
		return problem(err)
	}
	key := h.services.AppKey
	if key == nil {
		return httpx.NewError(http.StatusServiceUnavailable, "app_key_missing", "App key missing",
			"The server has no app key to encrypt the secret with.")
	}
	secret := ""
	if body.SecretAccessKey != nil {
		secret = *body.SecretAccessKey
	}
	if secret == "" {
		decrypted, err := "", errors.New("no saved secret")
		if saved != nil {
			decrypted, err = secretbox.DecryptSecret((*[32]byte)(key), saved.S3.SecretAccessKey)
		}
		if err != nil {
			return invalidStorage("secret_access_key", "enter the secret key.")
		}
		secret = decrypted
	}
	if s3.SecretAccessKey, err = secretbox.EncryptSecret((*[32]byte)(key), secret); err != nil {
		return httpx.Internal(errors.New("could not encrypt the secret"))
	}
	installation, err := objectstorage.LoadSaved(ctx, h.store.db, h.services.Environment)
	if err != nil {
		return httpx.Internal(err)
	}
	if own := installation.Installation.S3; own != nil && objectstorage.Overlap(own, &s3) {
		return invalidStorage("prefix", "the installation keeps its files in this bucket under this prefix, or a prefix "+
			"inside or around it; use another bucket or prefix.")
	}
	if saved != nil && (saved.S3.Endpoint != s3.Endpoint || saved.S3.Bucket != s3.Bucket || saved.S3.Prefix != s3.Prefix) {
		old, err := objectstorage.SavedBucket(&saved.S3, key, objectstorage.OwnerWorkspace)
		if err != nil {
			return httpx.Internal(err)
		}
		filesLeft, err := old.Any(ctx, "blobs/"+workspaceID.String()+"/")
		if err != nil {
			return storageUnreachable(err)
		}
		if filesLeft {
			return httpx.NewError(http.StatusConflict, "storage_in_use", "Storage in use",
				"Files are in the saved bucket. Remove it and wait until no files are left to move before you "+
					"change the endpoint, bucket or prefix.")
		}
	}
	bucket, err := objectstorage.Bucket(&s3, secret, objectstorage.OwnerWorkspace)
	if err != nil {
		return invalidStorage("endpoint", err.Error())
	}
	if err := bucket.Probe(ctx); err != nil {
		return storageUnreachable(err)
	}
	if err := h.store.SaveBucket(ctx, workspaceID, userID, &s3, c.RequestID(), timestamp.Now()); err != nil {
		return problem(err)
	}
	if err := h.reload(c); err != nil {
		return err
	}
	return h.bucketView(c, workspaceID, userID)
}

// removeBucket stops using the workspace's own bucket: new files go to the installation's storage, and the files
// in the bucket move back and are deleted from it. The bucket disappears from the settings when none are left.
func (h *routes) removeBucket(c *httpx.Ctx) error {
	workspaceID, userID, err := h.scope(c)
	if err != nil {
		return err
	}
	if err := h.store.RemoveBucket(c.Context(), workspaceID, userID, c.RequestID(), timestamp.Now()); err != nil {
		return problem(err)
	}
	if err := h.reload(c); err != nil {
		return err
	}
	return h.bucketView(c, workspaceID, userID)
}

// reload makes the running server, and the other servers of the database, use the saved storage settings
// (reload_storage).
func (h *routes) reload(c *httpx.Ctx) error {
	if h.services.Applied == nil {
		return nil
	}
	saved, err := objectstorage.LoadSaved(c.Context(), h.store.db, h.services.Environment)
	if err != nil {
		return httpx.Internal(err)
	}
	if err := h.services.Applied.ApplyAndKeep(&saved); err != nil {
		return httpx.Internal(err)
	}
	hooks.StorageChanged()
	return nil
}

func storageUnreachable(err error) error {
	slog.Warn("bucket check failed", "error", err)
	summary := err.Error()
	var s3Error *files.S3Error
	if errors.As(err, &s3Error) {
		summary = s3Error.Summary()
	}
	return httpx.NewError(http.StatusBadGateway, "storage_unreachable", "Storage unreachable",
		fmt.Sprintf("Orbit could not use the bucket: %s", summary))
}

// scope is the signed-in user (401) and the workspace of the path (404).
func (h *routes) scope(c *httpx.Ctx) (workspaceID, actorID id.ID, err error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return workspaceID, actorID, err
	}
	workspaceID, err = httpx.ParseID(c.Path("workspace_id"), notFound())
	return workspaceID, s.User.ID, err
}

func notFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "workspace_resource_not_found", "Workspace resource not found",
		"The requested workspace resource was not found.")
}

// problem maps a store error (workspace_problem, workspace_storage_problem).
func problem(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return notFound()
	case errors.Is(err, ErrForbidden):
		return httpx.NewError(http.StatusForbidden, "workspace_action_forbidden", "Workspace action forbidden",
			"Your workspace role does not permit this action.")
	case errors.Is(err, ErrConflict):
		return httpx.NewError(http.StatusConflict, "workspace_conflict", "Workspace conflict",
			"The workspace operation conflicts with its current state.")
	}
	return httpx.Internal(err)
}
