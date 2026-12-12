package files

// Attachment storage on the local disk and, when the root user turns it on, in an S3 bucket. A workspace can
// connect its own bucket: its blobs (`blobs/{workspace_id}/…`) then go there instead.
//
// New blobs go to the active tier; reads try both, so files keep working while the background mover (MoveBlobs)
// moves them from the other tier. Uploads are always staged on the local disk. S3 objects are not in backups, so a
// released S3 blob is kept for ObjectStorageState.KeepReleasedMillis (by default S3DeleteDelayMillis): restoring
// any kept backup still finds the files its database references.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// S3DeleteDelayMillis is the default of ObjectStorageState.KeepReleasedMillis: longer than backup retention (the
// last day, 7 daily + 4 weekly snapshots).
const S3DeleteDelayMillis int64 = 40 * 24 * 60 * 60 * 1000

const (
	// singlePutLimit is the largest object that one S3 PUT takes (5 GiB); bigger files are uploaded in parts.
	singlePutLimit uint64 = 5 * 1024 * 1024 * 1024
	// multipartPartSize is the part size of a multipart upload (10,000 parts allowed, so objects up to 10 TB).
	multipartPartSize uint64 = 1024 * 1024 * 1024
	// maxMoveFailures ends a pass that moved nothing after this many failures: the bucket refuses everything
	// (revoked keys).
	maxMoveFailures = 100
)

// ObjectStorage is where attachments and backups are stored. Shared by the blob store and the backup service;
// saving the storage settings swaps it at run time. Safe for concurrent use.
type ObjectStorage struct {
	mu    sync.RWMutex
	state ObjectStorageState
	// changed holds at most one wakeup.
	changed chan struct{}
}

// ObjectStorageState is one configuration. Do not change it after Configure: readers share its map.
type ObjectStorageState struct {
	// Bucket is the saved bucket. It stays readable when neither switch is on, until no blob is left in it.
	Bucket *S3Bucket
	// Attachments: new attachment blobs go to S3.
	Attachments bool
	// Backups: new backups are uploaded to S3.
	Backups bool
	// WorkspaceBuckets are the buckets that workspaces connected for their own attachment files, by workspace id.
	WorkspaceBuckets map[string]WorkspaceBucket
	// KeepReleasedMillis is how long a released S3 blob stays before reconcile deletes it.
	KeepReleasedMillis int64
}

func DefaultObjectStorageState() ObjectStorageState {
	return ObjectStorageState{KeepReleasedMillis: S3DeleteDelayMillis}
}

type WorkspaceBucket struct {
	Bucket *S3Bucket
	// Active: new blobs of the workspace go to the bucket and its other blobs move there. Off: the workspace
	// removed the bucket, and its blobs move back out of it.
	Active bool
}

// NewObjectStorage is a storage without a bucket.
func NewObjectStorage() *ObjectStorage {
	return &ObjectStorage{state: DefaultObjectStorageState(), changed: make(chan struct{}, 1)}
}

// workspaceBucket is the bucket that the workspace of storageKey connected.
func (s *ObjectStorageState) workspaceBucket(storageKey string) (WorkspaceBucket, bool) {
	rest, found := strings.CutPrefix(storageKey, "blobs/")
	if !found {
		return WorkspaceBucket{}, false
	}
	workspaceID, _, found := strings.Cut(rest, "/")
	if !found {
		return WorkspaceBucket{}, false
	}
	own, found := s.WorkspaceBuckets[workspaceID]
	return own, found
}

func (s *ObjectStorageState) inActiveWorkspaceBucket(storageKey string) bool {
	own, found := s.workspaceBucket(storageKey)
	return found && own.Active
}

// tiers is where the blob can be, the tier that new blobs go to first. A nil bucket is the local disk.
func (s *ObjectStorageState) tiers(storageKey string) []*S3Bucket {
	var tiers []*S3Bucket
	switch {
	case s.Bucket == nil:
		tiers = []*S3Bucket{nil}
	case s.Attachments:
		tiers = []*S3Bucket{s.Bucket, nil}
	default:
		tiers = []*S3Bucket{nil, s.Bucket}
	}
	if own, found := s.workspaceBucket(storageKey); found {
		if own.Active {
			tiers = append([]*S3Bucket{own.Bucket}, tiers...)
		} else {
			tiers = append(tiers, own.Bucket)
		}
	}
	return tiers
}

func (o *ObjectStorage) Configure(state ObjectStorageState) {
	o.mu.Lock()
	o.state = state
	o.mu.Unlock()
	select {
	case o.changed <- struct{}{}:
	default:
	}
}

func (o *ObjectStorage) Current() ObjectStorageState {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.state
}

// Changed receives after the next Configure call (or at once if one happened unseen).
func (o *ObjectStorage) Changed() <-chan struct{} { return o.changed }

// Bucket is the saved bucket; nil when there is none.
func (o *ObjectStorage) Bucket() *S3Bucket { return o.Current().Bucket }

// BackupBucket is the bucket that new backups go to; nil when there is none.
func (o *ObjectStorage) BackupBucket() *S3Bucket {
	state := o.Current()
	if !state.Backups {
		return nil
	}
	return state.Bucket
}

// BlobMoveStatus is the progress of the background move between the local disk and S3.
type BlobMoveStatus struct {
	// Remaining blobs still wait to move to the active tier.
	Remaining int
	// Error is the first error of the last pass; its blob is retried on the next pass. nil for none.
	Error *string
}

type moveStatuses struct {
	installation BlobMoveStatus
	// installationCountedFor is the attachments switch that the last installation pass counted the blobs for.
	installationCountedFor *bool
	workspaces             map[string]workspaceMove
}

// workspaceMove is the move of one workspace's blobs, for the bucket state (connected or removed) it was found for.
type workspaceMove struct {
	active bool
	status BlobMoveStatus
}

// movePass is one pass of a move. A blob that fails is logged and left for the next pass; the pass goes on and
// reports the first failure at its end. An unreachable bucket ends the pass.
type movePass struct {
	moved, failed int
	failure       error
}

// record counts the result of moving storageKey; an error ends the pass.
func (p *movePass) record(storageKey string, err error) error {
	if err == nil {
		p.moved++
		return nil
	}
	slog.Warn("a file could not be moved; retrying on the next pass", "storage_key", storageKey, "error", err)
	p.failed++
	if IsUnreachable(err) || (p.moved == 0 && p.failed >= maxMoveFailures) {
		return err
	}
	if p.failure == nil {
		p.failure = err
	}
	return nil
}

func (p *movePass) finish() (int, error) {
	if p.failure != nil {
		return 0, p.failure
	}
	return p.moved, nil
}

// TieredBlobStore is the blob store of the server: the local disk plus the buckets of ObjectStorage.
type TieredBlobStore struct {
	local     *LocalBlobStore
	storage   *ObjectStorage
	mutations *AttachmentMutationCoordinator
	mu        sync.Mutex
	status    moveStatuses
	// Files above multipartThreshold bytes go to S3 as a multipart upload in multipartPartSize parts.
	multipartThreshold, multipartPartSize uint64
}

func NewTieredBlobStore(local *LocalBlobStore, storage *ObjectStorage, mutations *AttachmentMutationCoordinator) *TieredBlobStore {
	return &TieredBlobStore{local: local, storage: storage, mutations: mutations,
		status:             moveStatuses{workspaces: map[string]workspaceMove{}},
		multipartThreshold: singlePutLimit, multipartPartSize: multipartPartSize}
}

// withMultipartLimits sends files above threshold bytes to S3 as a multipart upload in partSize parts. For tests;
// the defaults are S3's single-PUT limit and 1 GiB.
func (t *TieredBlobStore) withMultipartLimits(threshold, partSize uint64) *TieredBlobStore {
	t.multipartThreshold, t.multipartPartSize = threshold, partSize
	return t
}

// Status is the move between this server's disk and the installation's bucket. False until a pass counted the
// blobs for the current attachments switch, so right after a change the files to move are not known yet.
func (t *TieredBlobStore) Status() (BlobMoveStatus, bool) {
	attachments := t.storage.Current().Attachments
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.status.installationCountedFor == nil || *t.status.installationCountedFor != attachments {
		return BlobMoveStatus{}, false
	}
	return t.status.installation, true
}

// WorkspaceStatus is the move into (or, after it was removed, out of) the workspace's own bucket. False until a
// pass checked the workspace's files for its current bucket state, so right after a save the files to move are
// not known yet.
func (t *TieredBlobStore) WorkspaceStatus(workspaceID string) (BlobMoveStatus, bool) {
	own, found := t.storage.Current().WorkspaceBuckets[workspaceID]
	if !found {
		return BlobMoveStatus{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	move, found := t.status.workspaces[workspaceID]
	if !found || move.active != own.Active {
		return BlobMoveStatus{}, false
	}
	return move.status, true
}

func (t *TieredBlobStore) updateWorkspaceStatus(workspaceID string, active bool, update func(*BlobMoveStatus)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	move, found := t.status.workspaces[workspaceID]
	if !found || move.active != active {
		move = workspaceMove{active: active}
	}
	update(&move.status)
	t.status.workspaces[workspaceID] = move
}

func errorText(err error) *string {
	if err == nil {
		return nil
	}
	text := err.Error()
	return &text
}

// MoveBlobs is one pass of the background move: blobs on an inactive tier are copied to the active tier and
// removed from the inactive one. Each workspace bucket moves on its own, so one that fails does not stop the
// others. Returns how many blobs moved; the error is the installation's.
func (t *TieredBlobStore) MoveBlobs(ctx context.Context) (int, error) {
	state := t.storage.Current()
	moved := 0
	var local []BlobObject
	for _, own := range state.WorkspaceBuckets {
		if own.Active {
			var err error
			if local, err = t.local.Blobs(ctx); err != nil {
				return 0, err
			}
			break
		}
	}
	for workspaceID, own := range state.WorkspaceBuckets {
		count, err := t.moveWorkspacePass(ctx, &state, workspaceID, own, local)
		if err != nil {
			slog.Warn("moving files of a workspace bucket failed; retrying later", "workspace_id", workspaceID, "error", err)
			count = 0
		}
		moved += count
		t.updateWorkspaceStatus(workspaceID, own.Active, func(status *BlobMoveStatus) { status.Error = errorText(err) })
	}
	t.mu.Lock()
	for workspaceID := range t.status.workspaces {
		if _, found := state.WorkspaceBuckets[workspaceID]; !found {
			delete(t.status.workspaces, workspaceID)
		}
	}
	t.mu.Unlock()
	installation, err := t.movePass(ctx, &state)
	t.mu.Lock()
	t.status.installation.Error = errorText(err)
	// A pass that failed before it counted still reports its error for this switch state.
	if err != nil {
		attachments := state.Attachments
		t.status.installationCountedFor = &attachments
	}
	t.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return installation + moved, nil
}

// moveWorkspacePass moves the workspace's blobs into its active bucket, from this server's disk (local, all local
// blobs) and the installation's bucket; or out of a removed bucket to this server's disk (the installation pass
// then moves them on to its bucket).
func (t *TieredBlobStore) moveWorkspacePass(ctx context.Context, state *ObjectStorageState, workspaceID string, own WorkspaceBucket, local []BlobObject) (int, error) {
	prefix := "blobs/" + workspaceID + "/"
	setRemaining := func(remaining int) {
		t.updateWorkspaceStatus(workspaceID, own.Active, func(status *BlobMoveStatus) { status.Remaining = remaining })
	}
	// The installation's bucket at the same location holds the same objects: they are in place already, and
	// moving them onto themselves would delete them.
	shared := state.Bucket != nil && state.Bucket.Config().SameLocation(own.Bucket.Config())
	var installation *S3Bucket
	if !shared {
		installation = state.Bucket
	}
	if !own.Active && shared {
		// The installation's pass moves them.
		setRemaining(0)
		return 0, nil
	}
	if !own.Active {
		objects, err := own.Bucket.List(ctx, prefix)
		if err != nil {
			return 0, err
		}
		setRemaining(len(objects))
		var pass movePass
		for _, object := range objects {
			if err := t.moveOne(ctx, &pass, object.Key, func() error {
				return t.moveToLocal(ctx, own.Bucket, object.Key)
			}); err != nil {
				return 0, err
			}
			setRemaining(len(objects) - pass.moved)
		}
		return pass.finish()
	}
	var mine []BlobObject
	for _, object := range local {
		if strings.HasPrefix(object.StorageKey, prefix) {
			mine = append(mine, object)
		}
	}
	var remote []S3Object
	if installation != nil {
		var err error
		if remote, err = installation.List(ctx, prefix); err != nil {
			return 0, err
		}
	}
	total := len(mine) + len(remote)
	setRemaining(total)
	var pass movePass
	for _, object := range mine {
		if err := t.moveOne(ctx, &pass, object.StorageKey, func() error {
			return t.uploadLocal(ctx, own.Bucket, object.StorageKey, object.Path)
		}); err != nil {
			return 0, err
		}
		setRemaining(total - pass.moved)
	}
	for _, object := range remote {
		if err := t.moveOne(ctx, &pass, object.Key, func() error {
			// Through this server's disk, a tier that reads find: two endpoint names for one bucket make the source
			// and the target one object, and the delete from the source removes it from the target too.
			if err := t.moveToLocal(ctx, installation, object.Key); err != nil {
				return err
			}
			path, err := t.local.Path(object.Key)
			if err != nil {
				return err
			}
			return t.uploadLocal(ctx, own.Bucket, object.Key, path)
		}); err != nil {
			return 0, err
		}
		setRemaining(total - pass.moved)
	}
	return pass.finish()
}

// moveOne runs step (the move of storageKey) as one attachment mutation and records its result in pass. The error
// ends the pass: the coordinator's (a cancelled context), an unreachable bucket, or too many failures.
func (t *TieredBlobStore) moveOne(ctx context.Context, pass *movePass, storageKey string, step func() error) error {
	release, err := t.mutations.Begin(ctx)
	if err != nil {
		return err
	}
	moved := step()
	release()
	return pass.record(storageKey, moved)
}

// moveToLocal moves a blob from bucket to this server's disk.
func (t *TieredBlobStore) moveToLocal(ctx context.Context, bucket *S3Bucket, storageKey string) error {
	if err := t.download(ctx, bucket, storageKey); err != nil {
		return err
	}
	return bucket.Delete(ctx, storageKey)
}

// putFile puts a local file into bucket: a multipart upload above the single-PUT limit, else one PUT.
func (t *TieredBlobStore) putFile(ctx context.Context, bucket *S3Bucket, storageKey, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return s3IOError(path, err)
	}
	if uint64(info.Size()) > t.multipartThreshold {
		return bucket.PutFileMultipart(ctx, storageKey, path, t.multipartPartSize)
	}
	return bucket.PutFile(ctx, storageKey, path)
}

// uploadLocal puts a blob from this server's disk into bucket (unless it is there already), then deletes it from
// the disk.
func (t *TieredBlobStore) uploadLocal(ctx context.Context, bucket *S3Bucket, storageKey, path string) error {
	_, found, err := bucket.LastModified(ctx, storageKey)
	if err != nil {
		return err
	}
	if !found {
		// A file that reconcile deleted meanwhile is not an error.
		if err := t.putFile(ctx, bucket, storageKey, path); err != nil {
			var s3Error *S3Error
			if !(errors.As(err, &s3Error) && s3Error.Kind == S3ErrorIO && errors.Is(err, fs.ErrNotExist)) {
				return err
			}
		}
	}
	return t.local.Delete(ctx, storageKey)
}

// movePass is the installation's own move: blobs of workspaces with an active bucket are left to their pass.
func (t *TieredBlobStore) movePass(ctx context.Context, state *ObjectStorageState) (int, error) {
	bucket := state.Bucket
	if bucket == nil {
		t.setCounted(state.Attachments, 0)
		return 0, nil
	}
	if state.Attachments {
		all, err := t.local.Blobs(ctx)
		if err != nil {
			return 0, err
		}
		var objects []BlobObject
		for _, object := range all {
			if !state.inActiveWorkspaceBucket(object.StorageKey) {
				objects = append(objects, object)
			}
		}
		t.setCounted(state.Attachments, len(objects))
		var pass movePass
		for _, object := range objects {
			if err := t.moveOne(ctx, &pass, object.StorageKey, func() error {
				return t.uploadLocal(ctx, bucket, object.StorageKey, object.Path)
			}); err != nil {
				return 0, err
			}
			t.setRemaining(len(objects) - pass.moved)
		}
		return pass.finish()
	}
	all, err := bucket.List(ctx, "blobs/")
	if err != nil {
		return 0, err
	}
	var objects []S3Object
	for _, object := range all {
		if !state.inActiveWorkspaceBucket(object.Key) {
			objects = append(objects, object)
		}
	}
	t.setCounted(state.Attachments, len(objects))
	var pass movePass
	for _, object := range objects {
		if err := t.moveOne(ctx, &pass, object.Key, func() error {
			return t.moveToLocal(ctx, bucket, object.Key)
		}); err != nil {
			return 0, err
		}
		t.setRemaining(len(objects) - pass.moved)
	}
	return pass.finish()
}

// download copies the object to this server's disk, unless the file is there already.
func (t *TieredBlobStore) download(ctx context.Context, bucket *S3Bucket, storageKey string) error {
	destination, err := t.local.Path(storageKey)
	if err != nil {
		return err
	}
	if _, err := os.Stat(destination); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return ioError(destination, err)
	}
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return ioError(parent, err)
	}
	partial := filepath.Join(parent, ".download-"+id.New().String())
	err = func() error {
		found, err := bucket.GetToFile(ctx, storageKey, partial)
		if err != nil || !found {
			return err
		}
		if err := os.Rename(partial, destination); err != nil {
			return ioError(destination, err)
		}
		return nil
	}()
	if err != nil {
		os.Remove(partial)
	}
	return err
}

func (t *TieredBlobStore) setCounted(attachments bool, remaining int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.status.installationCountedFor = &attachments
	t.status.installation.Remaining = remaining
}

func (t *TieredBlobStore) setRemaining(remaining int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.status.installation.Remaining = remaining
}

func (t *TieredBlobStore) installIn(ctx context.Context, bucket *S3Bucket, upload *StagedUpload) (StoredObject, error) {
	storageKey := blobStorageKey(upload)
	copy, err := t.local.verifiedCopy(upload)
	if err != nil {
		return StoredObject{}, err
	}
	defer os.Remove(copy)
	// Copying an existing object onto itself refreshes its modified time, like a local deduplication.
	deduplicated, err := bucket.Touch(ctx, storageKey)
	if err != nil {
		return StoredObject{}, err
	}
	if !deduplicated {
		if err := t.putFile(ctx, bucket, storageKey, copy); err != nil {
			return StoredObject{}, err
		}
	}
	if err := removeIfExists(copy); err != nil {
		return StoredObject{}, err
	}
	if err := t.local.DeleteTemporary(ctx, upload.temporaryPath); err != nil {
		return StoredObject{}, err
	}
	return StoredObject{StorageKey: storageKey, Deduplicated: deduplicated}, nil
}

func (t *TieredBlobStore) CreateTemporary() (string, error) { return t.local.CreateTemporary() }

// TemporaryDirectory is the local disk's: uploads are always staged there.
func (t *TieredBlobStore) TemporaryDirectory() (string, bool) { return t.local.TemporaryDirectory() }

func (t *TieredBlobStore) Install(ctx context.Context, upload *StagedUpload) (StoredObject, error) {
	state := t.storage.Current()
	if own, found := state.WorkspaceBuckets[upload.WorkspaceID.String()]; found && own.Active {
		return t.installIn(ctx, own.Bucket, upload)
	}
	if state.Bucket != nil && state.Attachments {
		return t.installIn(ctx, state.Bucket, upload)
	}
	return t.local.Install(ctx, upload)
}

func (t *TieredBlobStore) Open(ctx context.Context, storageKey string) (io.ReadCloser, error) {
	return t.openInTiers(ctx, storageKey, nil)
}

// OpenRange opens the bytes start..=endInclusive from the first tier that has the blob: a seek on the local disk, a
// Range GET in a bucket.
func (t *TieredBlobStore) OpenRange(ctx context.Context, storageKey string, start, endInclusive uint64) (io.ReadCloser, error) {
	return t.openInTiers(ctx, storageKey, &[2]uint64{start, endInclusive})
}

// openInTiers opens the blob, or the byte range of it, from the first tier that has it.
func (t *TieredBlobStore) openInTiers(ctx context.Context, storageKey string, byteRange *[2]uint64) (io.ReadCloser, error) {
	state := t.storage.Current()
	// A tier that fails (a bucket that is down) does not hide a copy on the next one.
	var failure error
	for _, bucket := range state.tiers(storageKey) {
		if bucket == nil {
			var reader io.ReadCloser
			var err error
			if byteRange == nil {
				reader, err = t.local.Open(ctx, storageKey)
			} else {
				reader, err = t.local.OpenRange(ctx, storageKey, byteRange[0], byteRange[1])
			}
			var ioErr *IOError
			if errors.As(err, &ioErr) && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err == nil {
				return reader, nil
			}
			if failure == nil {
				failure = err
			}
			continue
		}
		var reader io.ReadCloser
		var found bool
		var err error
		if byteRange == nil {
			reader, found, err = bucket.Get(ctx, storageKey)
		} else {
			reader, found, err = bucket.GetRange(ctx, storageKey, byteRange[0], byteRange[1])
		}
		if err != nil {
			if failure == nil {
				failure = err
			}
			continue
		}
		if found {
			return reader, nil
		}
	}
	if failure != nil {
		return nil, failure
	}
	return nil, &IOError{Path: storageKey, Err: notFoundError{}}
}

func (t *TieredBlobStore) Delete(ctx context.Context, storageKey string) error {
	state := t.storage.Current()
	for _, bucket := range state.tiers(storageKey) {
		var err error
		if bucket == nil {
			err = t.local.Delete(ctx, storageKey)
		} else {
			err = bucket.Delete(ctx, storageKey)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (t *TieredBlobStore) Release(ctx context.Context, storageKey string) error {
	state := t.storage.Current()
	if err := t.local.Delete(ctx, storageKey); err != nil {
		return err
	}
	if state.Bucket != nil {
		// Restarts the delete delay; reconcile deletes the untracked object after it.
		if _, err := state.Bucket.Touch(ctx, storageKey); err != nil {
			return err
		}
	}
	if own, found := state.workspaceBucket(storageKey); found {
		// A workspace bucket that fails (revoked keys) must not stop the cleanup of all other files; the object is
		// untracked now, so reconcile deletes it once the bucket works again.
		if _, err := own.Bucket.Touch(ctx, storageKey); err != nil {
			slog.Warn("a released file stays in a workspace bucket", "storage_key", storageKey, "error", err)
		}
	}
	return nil
}

func (t *TieredBlobStore) DeleteTemporary(ctx context.Context, path string) error {
	return t.local.DeleteTemporary(ctx, path)
}

func (t *TieredBlobStore) BlobModifiedAt(ctx context.Context, storageKey string) (int64, bool, error) {
	state := t.storage.Current()
	newest, found, err := t.local.BlobModifiedAt(ctx, storageKey)
	if err != nil {
		return 0, false, err
	}
	keep := func(modified int64, ok bool) {
		if ok && (!found || modified > newest) {
			newest, found = modified, true
		}
	}
	if state.Bucket != nil {
		modified, ok, err := state.Bucket.LastModified(ctx, storageKey)
		if err != nil {
			return 0, false, err
		}
		keep(modified, ok)
	}
	if own, ownFound := state.workspaceBucket(storageKey); ownFound {
		modified, ok, err := own.Bucket.LastModified(ctx, storageKey)
		if err != nil {
			slog.Warn("a workspace bucket cannot be read", "storage_key", storageKey, "error", err)
		}
		keep(modified, ok && err == nil)
	}
	return newest, found, nil
}

func (t *TieredBlobStore) Blobs(ctx context.Context) ([]BlobObject, error) {
	local, err := t.local.Blobs(ctx)
	if err != nil {
		return nil, err
	}
	objects := make(map[string]BlobObject, len(local))
	for _, object := range local {
		objects[object.StorageKey] = object
	}
	state := t.storage.Current()
	var remote []S3Object
	if state.Bucket != nil {
		if remote, err = state.Bucket.List(ctx, "blobs/"); err != nil {
			return nil, err
		}
	}
	for workspaceID, own := range state.WorkspaceBuckets {
		// Skipped while it fails: its objects are then only not deleted yet.
		listed, err := own.Bucket.List(ctx, fmt.Sprintf("blobs/%s/", workspaceID))
		if err != nil {
			slog.Warn("a workspace bucket cannot be listed", "workspace_id", workspaceID, "error", err)
			continue
		}
		remote = append(remote, listed...)
	}
	for _, object := range remote {
		if found, ok := objects[object.Key]; ok {
			found.ModifiedAtMillis = max(found.ModifiedAtMillis, object.LastModifiedMillis)
			found.KeepUntrackedMillis = state.KeepReleasedMillis
			objects[object.Key] = found
			continue
		}
		objects[object.Key] = BlobObject{
			StorageKey:          object.Key,
			ModifiedAtMillis:    object.LastModifiedMillis,
			KeepUntrackedMillis: state.KeepReleasedMillis,
		}
	}
	list := make([]BlobObject, 0, len(objects))
	for _, object := range objects {
		list = append(list, object)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].StorageKey < list[j].StorageKey })
	return list, nil
}

func (t *TieredBlobStore) TemporaryFiles(ctx context.Context) ([]BlobObject, error) {
	return t.local.TemporaryFiles(ctx)
}
