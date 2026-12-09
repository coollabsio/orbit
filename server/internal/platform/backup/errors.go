package backup

import (
	"errors"
	"fmt"
)

// Kind tells callers what failed.
type Kind int

const (
	KindIO Kind = iota
	KindManifest
	KindNotFound
	KindChecksumMismatch
	KindUnsupportedAttachment
	KindUnsafeManifestPath
	KindInventoryMismatch
	KindPathOverlap
	KindUnsupportedSchema
	KindSchemaVersion
	KindCollabEpochs
	KindOnlineBackup
	KindCancelled
	KindRestoreTargetOwned
	KindRestorePathOverlap
	KindRestoreRollback
	KindObjectStorage
	KindPostgres
	KindInvalidSnapshot
	KindSnapshotRead
	KindWrongBackend
	KindKeyRequired
	KindKeyMismatch
	KindCrypto
)

// Error is a backup failure with its message text.
type Error struct {
	Kind    Kind
	Message string
	Err     error
}

func (e *Error) Error() string { return e.Message }
func (e *Error) Unwrap() error { return e.Err }

// IsKind reports whether err is a backup error of kind.
func IsKind(err error, kind Kind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == kind
}

func newError(kind Kind, err error, format string, args ...any) *Error {
	return &Error{Kind: kind, Message: fmt.Sprintf(format, args...), Err: err}
}

func ioError(path string, err error) error {
	return newError(KindIO, err, "backup I/O failed at %s: %v", path, unwrapPathError(err))
}

func cryptoError(path string) error {
	return newError(KindCrypto, nil, "backup file %s could not be encrypted or decrypted", path)
}

func manifestError(path string, err error) error {
	return newError(KindManifest, err, "backup manifest is invalid at %s: %v", path, err)
}

func notFound(id string) error { return newError(KindNotFound, nil, "backup %s does not exist", id) }

func invalidSnapshot(format string, args ...any) error {
	return newError(KindInvalidSnapshot, nil, "backup snapshot is invalid: "+format, args...)
}

func postgresError(err error) error {
	return newError(KindPostgres, err, "Postgres backup failed: %v", err)
}

func objectStorageError(err error) error {
	return newError(KindObjectStorage, err, "backup object storage failed: %v", err)
}

func snapshotReadError(err error) error {
	return newError(KindSnapshotRead, err, "backup snapshot could not be read: %v", err)
}

func collabEpochsError(err error) error {
	return newError(KindCollabEpochs, err, "backup restore could not reset collaborative documents: %v", err)
}

var errCancelled = &Error{Kind: KindCancelled, Message: "backup was cancelled"}

var errInventoryMismatch = &Error{Kind: KindInventoryMismatch,
	Message: "backup manifest does not match the files stored in the snapshot"}
