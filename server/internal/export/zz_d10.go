package export

import (
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ZipTime is zip_time for the workspace export (D10): the entry time of an archive written at `at`.
func ZipTime(at timestamp.Millis) time.Time { return zipTime(at) }

// CompressedType is compressed_type for the workspace export (D10): such files are stored, not deflated.
func CompressedType(mimeType string) bool { return compressedType(mimeType) }
