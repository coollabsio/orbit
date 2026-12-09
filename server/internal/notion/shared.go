package notion

import (
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

// Helpers that the Obsidian and Orbit importers share with the Notion importer (clamp,
// TRUNCATION_NOTE, cut_to_size).

// TruncationNote ends a page whose content was cut to the page size limit.
const TruncationNote = "The rest of this page was not imported because it is larger than Orbit's page size limit."

// Clamp cuts value to maxChars characters and maxBytes bytes, on a character boundary.
func Clamp(value string, maxChars, maxBytes int) string {
	count := 0
	for i, c := range value {
		if count >= maxChars || i+utf8.RuneLen(c) > maxBytes {
			return value[:i]
		}
		count++
	}
	return value
}

// CutToSize drops top-level blocks from the end until the serialized content fits max bytes with room (1 KB) for
// a note; it returns the kept blocks and how many were dropped (0 when it already fits).
func CutToSize(content []any, max int) ([]any, int) {
	sizes := make([]int, len(content))
	sum := 0
	for i, block := range content {
		if bytes, err := jsonx.Marshal(block); err == nil {
			sizes[i] = len(bytes) + 1
		}
		sum += sizes[i]
	}
	if sum+2 <= max {
		return content, 0
	}
	budget := max - 1024
	if budget < 0 {
		budget = 0
	}
	total, keep := 2, 0
	for _, size := range sizes {
		if total+size > budget {
			break
		}
		total += size
		keep++
	}
	return content[:keep], len(content) - keep
}

// LossyUTF8 is String::from_utf8_lossy (the Obsidian import reads notes with it).
func LossyUTF8(data []byte) string { return lossyUTF8(data) }
