package imagecompression

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// largePNG is an uncompressed PNG above files.ShrinkMinBytes that ShrinkImage makes smaller; seed changes its bytes.
func largePNG(t *testing.T, seed uint8) []byte {
	t.Helper()
	picture := image.NewNRGBA(image.Rect(0, 0, 800, 400))
	for y := range 400 {
		for x := range 800 {
			picture.SetNRGBA(x, y, color.NRGBA{uint8(x*7) + seed, uint8(y * 13), uint8(x ^ y), 255})
		}
	}
	var encoded bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestCompressImagesSkipsDriveBlobsAndFilesThatAreNotImages(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		owner := testdb.User(t, database, "owner@example.com")
		workspace := testdb.Workspace(t, database, owner, "W")
		store := files.NewTieredBlobStore(files.NewLocalBlobStore(t.TempDir()), files.NewObjectStorage(),
			files.NewAttachmentMutationCoordinator())
		uploads := files.NewUploadService(database, store, files.NewAttachmentMutationCoordinator(),
			files.DefaultUploadLimits())
		store_ := func(data []byte) files.FinalizedBlob {
			finalization, err := uploads.BeginFinalization(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer finalization.Close()
			prepared, err := finalization.PrepareUnmeteredBytes(ctx, workspace, data)
			if err != nil {
				t.Fatal(err)
			}
			tx, err := database.ImmediateTransaction(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
			if err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			return blob
		}
		exec := func(query string, args ...any) {
			if _, err := database.Pool().ExecContext(ctx, query, args...); err != nil {
				t.Fatal(err)
			}
		}
		drivePNG, taskPNG := largePNG(t, 1), largePNG(t, 2)
		driveBlob, taskBlob := store_(drivePNG), store_(taskPNG)
		// A large file that is not an image: skipped by its first bytes.
		other := store_(bytes.Repeat([]byte("not an image "), 50_000))
		drive := id.New()
		exec("INSERT INTO drives (id, workspace_id, kind, owner_user_id, created_by, created_at, updated_at) "+
			"VALUES ($1, $2, 'personal', $3, $3, 1, 1)", drive, workspace, owner)
		exec("INSERT INTO drive_items (id, workspace_id, drive_id, kind, name, name_key, blob_id, media_type, "+
			"byte_size, created_by, updated_by, created_at, updated_at) VALUES ($1, $2, $3, 'file', 'photo.png', "+
			"'photo.png', $4, 'image/png', $5, $6, $6, 1, 1)", id.New(), workspace, drive, driveBlob.ID,
			int64(len(drivePNG)), owner)

		dry, err := CompressImages(ctx, database, uploads, true, func(CompressSummary) {})
		if err != nil || dry.Compressed != 1 || dry.Skipped != 1 {
			t.Fatalf("%+v %v", dry, err)
		}
		done, err := CompressImages(ctx, database, uploads, false, func(CompressSummary) {})
		if err != nil || done.Compressed != 1 {
			t.Fatalf("%+v %v", done, err)
		}
		key := func(blob files.FinalizedBlob) string {
			var storageKey string
			if err := database.Pool().QueryRow("SELECT storage_key FROM attachment_blobs WHERE id = $1",
				blob.ID.String()).Scan(&storageKey); err != nil {
				t.Fatal(err)
			}
			return storageKey
		}
		if key(driveBlob) != driveBlob.StorageKey {
			t.Fatal("Drive bytes were recompressed")
		}
		if key(taskBlob) == taskBlob.StorageKey {
			t.Fatal("the task image was not compressed")
		}
		if key(other) != other.StorageKey {
			t.Fatal("a file that is not an image changed")
		}
		if data, err := uploads.ReadBlob(ctx, driveBlob.StorageKey); err != nil || !bytes.Equal(data, drivePNG) {
			t.Fatal("Drive bytes changed", err)
		}
	})
}
