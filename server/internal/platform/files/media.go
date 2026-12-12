package files

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode"
)

// sniffBytes is how much of a file detectMediaType sees.
const sniffBytes = 8 * 1024

// DetectMediaType is the type of a file by its first bytes (the allowed image types, PDF, SVG, HTML), else
// `application/octet-stream`. Give it at least the first 8 KiB when the file has them.
func DetectMediaType(data []byte) string { return detectMediaType(data) }

// detectMediaType is the type of a file from its first bytes.
func detectMediaType(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && string(data[8:12]) == "WEBP":
		return "image/webp"
	case isAVIF(data):
		return "image/avif"
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "application/pdf"
	}
	text := strings.ToValidUTF8(string(data), "�")
	normalized := asciiLower(strings.TrimLeftFunc(text, unicode.IsSpace))
	switch {
	case strings.HasPrefix(normalized, "<svg") ||
		(strings.HasPrefix(normalized, "<?xml") && strings.Contains(normalized, "<svg")):
		return "image/svg+xml"
	case strings.HasPrefix(normalized, "<!doctype html") || strings.HasPrefix(normalized, "<html"):
		return "text/html"
	}
	return "application/octet-stream"
}

// isAVIF: an ISO-BMFF `ftyp` box whose major or a compatible brand is `avif`/`avis`.
func isAVIF(data []byte) bool {
	if len(data) < 16 || string(data[4:8]) != "ftyp" {
		return false
	}
	boxSize := int(binary.BigEndian.Uint32(data[:4]))
	end := min(max(boxSize, 16), 256, len(data))
	brand := func(offset int) bool {
		b := string(data[offset : offset+4])
		return b == "avif" || b == "avis"
	}
	if brand(8) {
		return true
	}
	for offset := 16; offset < end-3; offset += 4 {
		if brand(offset) {
			return true
		}
	}
	return false
}

func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, s)
}
