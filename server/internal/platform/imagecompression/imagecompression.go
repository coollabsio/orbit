// Package imagecompression makes large stored images smaller with files.ShrinkImage, as uploads are now (long edge
// at most 2560 px, WebP). The running server does it from Admin → Storage,
// for files on the local disk and in S3; `orbit attachments compress` does it offline for local files. Each blob
// keeps its id (UploadService.ReplaceBlob), so tasks, pages and chat messages keep their references.
package imagecompression

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sync"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

type CompressSummary struct {
	Compressed  uint64 `json:"compressed"`
	BytesBefore uint64 `json:"bytes_before"`
	BytesAfter  uint64 `json:"bytes_after"`
	// Skipped: not a still JPEG, PNG or WebP, not readable, or not smaller after re-encoding.
	Skipped uint64 `json:"skipped"`
}

func (s CompressSummary) Report(dryRun bool) string {
	verb := "compressed"
	if dryRun {
		verb = "would compress"
	}
	return fmt.Sprintf("%s %d image(s): %s -> %s; skipped %d", verb, s.Compressed, megabytes(s.BytesBefore),
		megabytes(s.BytesAfter), s.Skipped)
}

func megabytes(bytes uint64) string {
	return fmt.Sprintf("%.1f MB", float64(bytes)/(1024*1024))
}

// startsLikeShrinkableImage reports whether the first bytes of the blob are a JPEG, PNG or WebP. An unreadable blob
// counts as not an image.
func startsLikeShrinkableImage(ctx context.Context, uploads *files.UploadService, storageKey string) bool {
	reader, err := uploads.OpenBlob(ctx, storageKey)
	if err != nil {
		return false
	}
	defer reader.Close()
	head := make([]byte, 12)
	filled, _ := io.ReadFull(reader, head)
	head = head[:filled]
	return bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF}) || bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")) ||
		(len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP")
}

// CompressImages compresses every large image blob. With dryRun, it only reports what would change. progress gets
// the running totals after each blob.
func CompressImages(ctx context.Context, database *db.Database, uploads *files.UploadService, dryRun bool, progress func(CompressSummary)) (CompressSummary, error) {
	var summary CompressSummary
	minBytes := int64(math.MaxInt64)
	if files.ShrinkMinBytes <= math.MaxInt64 {
		minBytes = int64(files.ShrinkMinBytes)
	}
	rows, err := database.Pool().QueryContext(ctx,
		"SELECT id, storage_key FROM attachment_blobs WHERE byte_size >= $1 AND deleted_at IS NULL "+
			"AND NOT EXISTS (SELECT 1 FROM drive_items WHERE drive_items.blob_id = attachment_blobs.id) "+
			"ORDER BY created_at, id",
		minBytes)
	if err != nil {
		return summary, &files.DatabaseError{Err: err}
	}
	var blobs [][2]string
	for rows.Next() {
		var blobID, storageKey string
		if err := rows.Scan(&blobID, &storageKey); err != nil {
			rows.Close()
			return summary, &files.DatabaseError{Err: err}
		}
		blobs = append(blobs, [2]string{blobID, storageKey})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return summary, &files.DatabaseError{Err: err}
	}
	for _, blob := range blobs {
		blobID, storageKey := blob[0], blob[1]
		// Only a JPEG, PNG or WebP can shrink: look at its first bytes before reading the whole file.
		if !startsLikeShrinkableImage(ctx, uploads, storageKey) {
			summary.Skipped++
			progress(summary)
			continue
		}
		// Unreadable (for example, an S3 file while the command runs offline): skip it, do not stop.
		original, err := uploads.ReadBlob(ctx, storageKey)
		if err != nil {
			slog.Debug("image compression skipped an unreadable blob", "error", err, "storage_key", storageKey)
			summary.Skipped++
			progress(summary)
			continue
		}
		compressed, ok := files.ShrinkImage(original)
		changed := ok && dryRun
		if ok && !dryRun {
			if changed, err = uploads.ReplaceBlob(ctx, blobID, storageKey, compressed, "webp"); err != nil {
				return summary, err
			}
		}
		if changed {
			summary.Compressed++
			summary.BytesBefore += uint64(len(original))
			summary.BytesAfter += uint64(len(compressed))
		} else {
			summary.Skipped++
		}
		progress(summary)
	}
	return summary, nil
}

// CompressionStatus is the state of the last compression started from Admin → Storage.
type CompressionStatus struct {
	Running bool `json:"running"`
	CompressSummary
	// Error is why the last run stopped early.
	Error *string `json:"error"`
}

// ImageCompressor runs one compression at a time among the servers of the database, next to uploads, backups and
// the S3 mover. The status is the one of this server's last run.
type ImageCompressor struct {
	database *db.Database
	uploads  *files.UploadService
	mu       sync.Mutex
	status   CompressionStatus
}

func NewImageCompressor(database *db.Database, uploads *files.UploadService) *ImageCompressor {
	return &ImageCompressor{database: database, uploads: uploads}
}

func (c *ImageCompressor) Status() CompressionStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Start starts a run in the background; it does nothing while one is running. ctx is the server's lifetime.
func (c *ImageCompressor) Start(ctx context.Context) {
	c.mu.Lock()
	if c.status.Running {
		c.mu.Unlock()
		return
	}
	c.status = CompressionStatus{Running: true}
	c.mu.Unlock()
	go func() {
		summary, err := c.run(ctx)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.status.Running = false
		if err != nil {
			slog.Warn("image compression stopped", "error", err)
			text := err.Error()
			c.status.Error = &text
			return
		}
		slog.Info("image compression finished", "report", summary.Report(false))
		c.status.CompressSummary = summary
	}()
}

func (c *ImageCompressor) run(ctx context.Context) (CompressSummary, error) {
	one, err := c.database.TrySingleton(ctx, "image-compression")
	if err != nil {
		return CompressSummary{}, err
	}
	if one == nil {
		return CompressSummary{}, fmt.Errorf("Another server is compressing images.")
	}
	defer one.Release()
	return CompressImages(ctx, c.database, c.uploads, false, func(summary CompressSummary) {
		c.mu.Lock()
		c.status.CompressSummary = summary
		c.mu.Unlock()
	})
}
