package export

import (
	"archive/zip"
	"context"
	"io"
	"os"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// OpenFile opens the bytes of a page's file for the exporting member, through the page-file access checks. A
// file the member may no longer read is ErrNotFound.
type OpenFile func(ctx context.Context, file FileKey) (io.ReadCloser, error)

// WriteArchive writes the archive into an anonymous temporary file (removed from the file system at once) and
// returns it rewound. File bytes are read one at a time (write_archive).
func WriteArchive(ctx context.Context, plan Plan, open OpenFile, exportedAt timestamp.Millis,
	limits Limits) (*os.File, error) {
	file, err := os.CreateTemp("", "orbit-export-*.zip")
	if err != nil {
		return nil, &IOError{Err: err}
	}
	_ = os.Remove(file.Name())
	fail := func(err error) (*os.File, error) {
		file.Close()
		return nil, err
	}
	archive := zip.NewWriter(file)
	modified := zipTime(exportedAt)
	var total uint64
	for _, entry := range plan.Entries {
		bytes := []byte(entry.Text)
		if entry.Asset != nil {
			if bytes, err = readFile(ctx, open, *entry.Asset, limits.MaxBytes-min(total, limits.MaxBytes)); err != nil {
				return fail(err)
			}
		}
		total += uint64(len(bytes))
		if total > limits.MaxBytes {
			return fail(&TooLargeError{Limit: limits.MaxBytes})
		}
		header := &zip.FileHeader{Name: entry.Path, Method: zip.Store, Modified: modified}
		if entry.Compress {
			header.Method = zip.Deflate
		}
		header.SetMode(0o644)
		writer, err := archive.CreateHeader(header)
		if err != nil {
			return fail(&IOError{Err: err})
		}
		if _, err := writer.Write(bytes); err != nil {
			return fail(&IOError{Err: err})
		}
	}
	if err := archive.Close(); err != nil {
		return fail(&IOError{Err: err})
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fail(&IOError{Err: err})
	}
	return file, nil
}

// readFile reads at most budget+1 bytes of a file, so that a file over the budget fails the size check.
func readFile(ctx context.Context, open OpenFile, key FileKey, budget uint64) ([]byte, error) {
	reader, err := open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	limit := int64(budget + 1)
	if budget >= 1<<62 {
		limit = 1 << 62
	}
	bytes, err := io.ReadAll(io.LimitReader(reader, limit))
	if err != nil {
		return nil, &IOError{Err: err}
	}
	return bytes, nil
}

// zipTime is the entry time in UTC; a time a ZIP date cannot hold is 1980-01-01 00:00 like zip's default.
func zipTime(at timestamp.Millis) time.Time {
	value := at.Time()
	if value.Year() < 1980 || value.Year() > 2107 {
		return time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return value.Truncate(time.Second)
}
