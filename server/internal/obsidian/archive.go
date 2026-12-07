package obsidian

// Where an uploaded vault waits for its jobs. Like a workspace export, in the workspace's own
// bucket, the installation bucket (when attachments go there), or the server's disk, so any server of the cluster
// can run the scan and the import. The Orbit import stores its archives here too.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Location is where an archive is stored (obsidian_imports.archive_location).
type Location string

const (
	LocationLocal           Location = "local"
	LocationBucket          Location = "bucket"
	LocationWorkspaceBucket Location = "workspace_bucket"
)

// ParseLocation is Location::parse.
func ParseLocation(value string) (Location, bool) {
	switch location := Location(value); location {
	case LocationLocal, LocationBucket, LocationWorkspaceBucket:
		return location, true
	}
	return "", false
}

// LocalArchive is an archive opened for a job: the stored file itself (disk) or a downloaded copy, which Close
// deletes.
type LocalArchive struct {
	Path      string
	temporary bool
}

// Close deletes a downloaded copy.
func (a *LocalArchive) Close() {
	if a != nil && a.temporary {
		_ = os.Remove(a.Path)
	}
}

// ArchiveStore stores uploaded archives. localRoot holds imports/… for archives on the server's disk.
type ArchiveStore struct {
	storage   *files.ObjectStorage
	localRoot string
}

func NewArchiveStore(storage *files.ObjectStorage, localRoot string) *ArchiveStore {
	return &ArchiveStore{storage: storage, localRoot: localRoot}
}

func archiveKey(workspaceID, importID id.ID) string {
	return "imports/" + workspaceID.String() + "/" + importID.String() + ".zip"
}

// PartialPath is a path on this server's disk for an upload in progress.
func (s *ArchiveStore) PartialPath(workspaceID, importID id.ID) (string, error) {
	path := filepath.Join(s.localRoot, archiveKey(workspaceID, importID)+".partial")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, nil
}

// Store moves a finished upload to the tier that new attachment blobs of the workspace go to.
func (s *ArchiveStore) Store(ctx context.Context, workspaceID, importID id.ID, file string) (Location, error) {
	key := archiveKey(workspaceID, importID)
	state := s.storage.Current()
	location, bucket := LocationLocal, (*files.S3Bucket)(nil)
	if own, ok := state.WorkspaceBuckets[workspaceID.String()]; ok && own.Active {
		location, bucket = LocationWorkspaceBucket, own.Bucket
	} else if state.Bucket != nil && state.Attachments {
		location, bucket = LocationBucket, state.Bucket
	}
	if bucket != nil {
		stored := bucket.PutFile(ctx, key, file)
		_ = os.Remove(file)
		if stored != nil {
			return "", stored
		}
		return location, nil
	}
	if err := os.Rename(file, filepath.Join(s.localRoot, key)); err != nil {
		return "", err
	}
	return location, nil
}

func (s *ArchiveStore) bucket(workspaceID id.ID, location Location) *files.S3Bucket {
	state := s.storage.Current()
	switch location {
	case LocationBucket:
		return state.Bucket
	case LocationWorkspaceBucket:
		if own, ok := state.WorkspaceBuckets[workspaceID.String()]; ok {
			return own.Bucket
		}
	}
	return nil
}

// Open is the archive as a local file, or nil when it is gone. Close the result.
func (s *ArchiveStore) Open(ctx context.Context, workspaceID, importID id.ID, location Location) (*LocalArchive,
	error) {
	key := archiveKey(workspaceID, importID)
	if location == LocationLocal {
		path := filepath.Join(s.localRoot, key)
		if _, err := os.Stat(path); err != nil {
			return nil, nil
		}
		return &LocalArchive{Path: path}, nil
	}
	bucket := s.bucket(workspaceID, location)
	if bucket == nil {
		return nil, nil
	}
	path := filepath.Join(s.localRoot, "imports", "tmp", importID.String()+"-"+id.New().String()+".zip")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	archive := &LocalArchive{Path: path, temporary: true}
	found, err := bucket.GetToFile(ctx, key, path)
	if err != nil || !found {
		archive.Close()
		return nil, err
	}
	return archive, nil
}

// Delete deletes a stored archive; a missing one is not an error.
func (s *ArchiveStore) Delete(ctx context.Context, workspaceID, importID id.ID, location Location) error {
	key := archiveKey(workspaceID, importID)
	if location == LocationLocal {
		err := os.Remove(filepath.Join(s.localRoot, key))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	bucket := s.bucket(workspaceID, location)
	if bucket == nil {
		// The bucket was removed from the settings; its objects are out of Orbit's reach.
		return nil
	}
	return bucket.Delete(ctx, key)
}
