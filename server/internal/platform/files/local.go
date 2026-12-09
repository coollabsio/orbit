package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// TemporaryDirectory holds upload staging files under the attachment root. They are not attachments, so backups
// leave them out.
const TemporaryDirectory = "temporary"

// LocalBlobStore keeps blobs as files under root: blobs/<workspace>/<sha256>-<size>.
type LocalBlobStore struct {
	root string
}

func NewLocalBlobStore(root string) *LocalBlobStore { return &LocalBlobStore{root: root} }

func (s *LocalBlobStore) Root() string { return s.root }

// Path is the file of storageKey. It refuses an absolute key and a key with a `..` component or a leading `.`
// component.
func (s *LocalBlobStore) Path(storageKey string) (string, error) {
	if strings.HasPrefix(storageKey, "/") {
		return "", &UnsafeStorageKeyError{Key: storageKey}
	}
	for index, part := range strings.Split(storageKey, "/") {
		switch {
		case part == "..", part == "." && index == 0:
			return "", &UnsafeStorageKeyError{Key: storageKey}
		}
	}
	return filepath.Join(s.root, storageKey), nil
}

func (s *LocalBlobStore) temporaryDirectory() string {
	return filepath.Join(s.root, TemporaryDirectory)
}

// TemporaryDirectory is the directory of CreateTemporary, for a staging file with a fixed name.
func (s *LocalBlobStore) TemporaryDirectory() (string, bool) { return s.temporaryDirectory(), true }

func (s *LocalBlobStore) Blobs(context.Context) ([]BlobObject, error) {
	return listFiles(s.root, filepath.Join(s.root, "blobs"))
}

func (s *LocalBlobStore) TemporaryFiles(context.Context) ([]BlobObject, error) {
	return listFiles(s.root, s.temporaryDirectory())
}

// verifiedCopy copies the staged upload to a private file in the staging directory and checks its hash, size and
// media type on the way, so only verified bytes are published (to S3) even if the staging file changes. The caller
// removes the returned file.
func (s *LocalBlobStore) verifiedCopy(upload *StagedUpload) (string, error) {
	if !s.temporaryPathIsSafe(upload.temporaryPath) {
		return "", &UnsafeTemporaryPathError{Path: upload.temporaryPath}
	}
	// The `upload-` name lets reconcile remove a copy left behind by a crash.
	path := filepath.Join(s.temporaryDirectory(), "upload-"+id.New().String()+".publish")
	if err := createVerified(upload, path); err != nil {
		return "", err
	}
	return path, nil
}

// createVerified creates path (it must not exist) with the verified bytes of upload; on an error it removes it.
func createVerified(upload *StagedUpload, path string) error {
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return ioError(path, err)
	}
	err = copyAndVerify(upload, path, output)
	if closeErr := output.Close(); err == nil && closeErr != nil {
		err = ioError(path, closeErr)
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

func (s *LocalBlobStore) temporaryPathIsSafe(path string) bool {
	return filepath.Dir(path) == s.temporaryDirectory() && path != s.temporaryDirectory() &&
		strings.HasPrefix(filepath.Base(path), "upload-")
}

func (s *LocalBlobStore) CreateTemporary() (string, error) {
	directory := s.temporaryDirectory()
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return "", ioError(directory, err)
	}
	path := filepath.Join(directory, "upload-"+id.New().String())
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "", ioError(path, err)
	}
	file.Close()
	return path, nil
}

func (s *LocalBlobStore) Install(_ context.Context, upload *StagedUpload) (StoredObject, error) {
	if !s.temporaryPathIsSafe(upload.temporaryPath) {
		return StoredObject{}, &UnsafeTemporaryPathError{Path: upload.temporaryPath}
	}
	storageKey := blobStorageKey(upload)
	destination, err := s.Path(storageKey)
	if err != nil {
		return StoredObject{}, err
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return StoredObject{}, ioError(parent, err)
	}

	// Publish only the bytes that were hashed. Copying to a private inode before linking removes the
	// inspect-then-publish race on the caller-visible staging file.
	publishing := filepath.Join(parent, ".publish-"+id.New().String())
	if err := createVerified(upload, publishing); err != nil {
		return StoredObject{}, err
	}
	defer os.Remove(publishing)
	if err := os.Chtimes(publishing, time.Time{}, time.Now()); err != nil {
		return StoredObject{}, ioError(publishing, err)
	}

	deduplicated := false
	if err := os.Link(publishing, destination); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return StoredObject{}, ioError(destination, err)
		}
		if err := os.Chtimes(destination, time.Time{}, time.Now()); err != nil {
			return StoredObject{}, ioError(destination, err)
		}
		deduplicated = true
	}
	if err := removeIfExists(publishing); err != nil {
		return StoredObject{}, err
	}
	if err := removeIfExists(upload.temporaryPath); err != nil {
		return StoredObject{}, err
	}
	return StoredObject{StorageKey: storageKey, Deduplicated: deduplicated}, nil
}

func (s *LocalBlobStore) Open(_ context.Context, storageKey string) (io.ReadCloser, error) {
	path, err := s.Path(storageKey)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, ioError(path, err)
	}
	return file, nil
}

// OpenRange seeks to start and reads up to endInclusive (fewer bytes when the file ends earlier).
func (s *LocalBlobStore) OpenRange(_ context.Context, storageKey string, start, endInclusive uint64) (io.ReadCloser, error) {
	path, err := s.Path(storageKey)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, ioError(path, err)
	}
	if _, err := file.Seek(int64(min(start, math.MaxInt64)), io.SeekStart); err != nil {
		file.Close()
		return nil, ioError(path, err)
	}
	return limitedReadCloser(file, rangeLength(start, endInclusive)), nil
}

func (s *LocalBlobStore) Delete(_ context.Context, storageKey string) error {
	path, err := s.Path(storageKey)
	if err != nil {
		return err
	}
	return removeIfExists(path)
}

func (s *LocalBlobStore) Release(ctx context.Context, storageKey string) error {
	return s.Delete(ctx, storageKey)
}

func (s *LocalBlobStore) DeleteTemporary(_ context.Context, path string) error {
	if !s.temporaryPathIsSafe(path) {
		return &UnsafeTemporaryPathError{Path: path}
	}
	return removeIfExists(path)
}

func (s *LocalBlobStore) BlobModifiedAt(_ context.Context, storageKey string) (int64, bool, error) {
	path, err := s.Path(storageKey)
	if err != nil {
		return 0, false, err
	}
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, ioError(path, err)
	}
	return modifiedMillis(info), true, nil
}

func modifiedMillis(info fs.FileInfo) int64 {
	return max(info.ModTime().UnixMilli(), 0)
}

func copyAndVerify(upload *StagedUpload, destination string, output *os.File) error {
	input, err := os.Open(upload.temporaryPath)
	if err != nil {
		return ioError(upload.temporaryPath, err)
	}
	defer input.Close()
	digest := sha256.New()
	var sizeBytes uint64
	sniffed := make([]byte, 0, sniffBytes)
	buffer := make([]byte, 64*1024)
	for {
		count, err := input.Read(buffer)
		if count > 0 {
			sizeBytes += uint64(count)
			sniffed = append(sniffed, buffer[:min(count, sniffBytes-len(sniffed))]...)
			digest.Write(buffer[:count])
			if _, err := output.Write(buffer[:count]); err != nil {
				return ioError(destination, err)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return ioError(upload.temporaryPath, err)
		}
	}
	if err := output.Sync(); err != nil {
		return ioError(destination, err)
	}
	if sizeBytes != upload.SizeBytes || hex.EncodeToString(digest.Sum(nil)) != upload.SHA256 ||
		detectMediaType(sniffed) != upload.DetectedMediaType {
		return ErrStagedContentChanged
	}
	return nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ioError(path, err)
	}
	return nil
}

func listFiles(root, directory string) ([]BlobObject, error) {
	if _, err := os.Stat(directory); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, ioError(directory, err)
	}
	pending := []string{directory}
	var files []BlobObject
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		entries, err := os.ReadDir(current)
		if err != nil {
			return nil, ioError(current, err)
		}
		for _, entry := range entries {
			path := filepath.Join(current, entry.Name())
			switch {
			case entry.IsDir():
				pending = append(pending, path)
			case entry.Type().IsRegular():
				info, err := entry.Info()
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, ioError(path, err)
				}
				relative, err := filepath.Rel(root, path)
				if err != nil {
					return nil, ioError(path, err)
				}
				files = append(files, BlobObject{
					StorageKey:       filepath.ToSlash(relative),
					Path:             path,
					ModifiedAtMillis: modifiedMillis(info),
				})
			}
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].StorageKey < files[j].StorageKey })
	return files, nil
}
