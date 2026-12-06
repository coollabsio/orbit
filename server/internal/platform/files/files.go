// Package files is the attachment blob store: blobs on the local disk and in S3,
// staged uploads, reconcile and image shrinking.
package files

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// StoredObject is a blob that Install put in the store.
type StoredObject struct {
	StorageKey   string
	Deduplicated bool
}

// BlobObject is a blob or temporary file found in the store.
type BlobObject struct {
	StorageKey string
	// Local file path; empty for objects in S3.
	Path             string
	ModifiedAtMillis int64
	// Reconcile deletes an object without a database record only after it stayed unchanged this long (at least
	// the upload quarantine). S3 objects are kept longer than any backup, so restoring a backup finds its files.
	KeepUntrackedMillis int64
}

// IOError is BlobStoreError::Io: a local file operation failed. errors.Is(err, fs.ErrNotExist) finds a
// missing file.
type IOError struct {
	Path string
	Err  error
}

func (e *IOError) Error() string {
	return fmt.Sprintf("blob storage I/O failed at %s: %v", e.Path, e.Err)
}
func (e *IOError) Unwrap() error { return e.Err }

// UnsafeStorageKeyError is BlobStoreError::UnsafeStorageKey.
type UnsafeStorageKeyError struct{ Key string }

func (e *UnsafeStorageKeyError) Error() string { return "unsafe blob storage key " + e.Key }

// UnsafeTemporaryPathError is BlobStoreError::UnsafeTemporaryPath.
type UnsafeTemporaryPathError struct{ Path string }

func (e *UnsafeTemporaryPathError) Error() string {
	return "temporary path is outside the blob store: " + e.Path
}

// ErrBodyTooLarge and ErrBodyInvalid are BlobStoreError::Io of kind io::ErrorKind::FileTooLarge and InvalidData: the
// request body that an upload streamed from went over its limit, or was malformed.
var (
	ErrBodyTooLarge = errors.New("the upload body exceeds the request size limit")
	ErrBodyInvalid  = errors.New("the upload body is invalid")
)

// ErrStagedContentChanged is BlobStoreError::StagedContentChanged.
var ErrStagedContentChanged = errors.New("staged upload contents changed after validation")

// notFoundError is a blob that no tier has. Its text is the error text of Orbit 0.5.1.
type notFoundError struct{}

func (notFoundError) Error() string        { return "entity not found" }
func (notFoundError) Is(target error) bool { return target == fs.ErrNotExist }

// ioError wraps a file error with its path, without the path that *fs.PathError repeats.
func ioError(path string, err error) error { return &IOError{Path: path, Err: unwrapPathError(err)} }

func unwrapPathError(err error) error {
	var pathError *fs.PathError
	if errors.As(err, &pathError) {
		return pathError.Err
	}
	var linkError *os.LinkError
	if errors.As(err, &linkError) {
		return linkError.Err
	}
	return err
}

// blobStorageKey: blobs are deduplicated per workspace by content.
func blobStorageKey(upload *StagedUpload) string {
	return fmt.Sprintf("blobs/%s/%s-%d", upload.WorkspaceID, upload.SHA256, upload.SizeBytes)
}

// BlobStore is where blob bytes live: LocalBlobStore or TieredBlobStore.
type BlobStore interface {
	CreateTemporary() (string, error)
	Install(ctx context.Context, upload *StagedUpload) (StoredObject, error)
	Open(ctx context.Context, storageKey string) (io.ReadCloser, error)
	// Delete deletes the blob now.
	Delete(ctx context.Context, storageKey string) error
	// Release: the database no longer references the blob. A store whose blobs are not in backups keeps it for a
	// while (reconcile deletes it later as an untracked object), so restoring an older backup still finds it.
	Release(ctx context.Context, storageKey string) error
	DeleteTemporary(ctx context.Context, path string) error
	// BlobModifiedAt is the newest modification time in Unix milliseconds; false when no tier has the blob.
	BlobModifiedAt(ctx context.Context, storageKey string) (int64, bool, error)
	Blobs(ctx context.Context) ([]BlobObject, error)
	TemporaryFiles(ctx context.Context) ([]BlobObject, error)
}
