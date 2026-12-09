package export

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Safe, unique file and folder names inside an export archive, and relative links between them.

const (
	// StemMaxChars is the longest file-name stem, in characters (the extension and a " (n)" suffix come on top).
	StemMaxChars = 80
	// AssetsDir is the folder that holds a page's files next to its sub-pages.
	AssetsDir = "assets"
)

var windowsReserved = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true, "COM1": true, "COM2": true, "COM3": true, "COM4": true,
	"COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true, "LPT1": true, "LPT2": true, "LPT3": true,
	"LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// SanitizeSegment is a single path segment built from user text: no separators, control or Windows-reserved
// characters, no leading/trailing dots or spaces, no reserved device names, at most maxChars characters. Empty
// results become fallback.
func SanitizeSegment(text string, maxChars int, fallback string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case strings.ContainsRune(`/\:*?"<>|`, r):
			return '-'
		case unicode.IsControl(r):
			return ' '
		}
		return r
	}, text)
	collapsed := strings.Join(strings.Fields(cleaned), " ")
	trimmed := strings.Trim(firstChars(collapsed, maxChars), ". ")
	if trimmed == "" {
		return fallback
	}
	base, _, _ := strings.Cut(trimmed, ".")
	if windowsReserved[asciiUpper(base)] {
		return "_" + trimmed
	}
	return trimmed
}

// SplitFileName splits name.ext into a sanitized stem and a short lowercase extension (letters/digits only).
func SplitFileName(name string) (string, string) {
	if index := strings.LastIndexAny(name, `/\`); index >= 0 {
		name = name[index+1:]
	}
	stem, extension := name, ""
	if index := strings.LastIndexByte(name, '.'); index >= 0 {
		candidate, ext := name[:index], name[index+1:]
		if strings.TrimSpace(candidate) != "" && len(ext) >= 1 && len(ext) <= 10 && asciiAlphanumeric(ext) {
			stem, extension = candidate, strings.ToLower(ext)
		}
	}
	return SanitizeSegment(stem, StemMaxChars, "file"), extension
}

// NameSet hands out names that are unique within one folder, ignoring case (for case-insensitive file systems):
// the second "Notes" becomes "Notes (2)".
type NameSet struct{ taken map[string]bool }

// NewNameSet is a set in which reserved names (e.g. AssetsDir) are already taken.
func NewNameSet(reserved ...string) *NameSet {
	set := &NameSet{taken: map[string]bool{}}
	for _, name := range reserved {
		set.taken[strings.ToLower(name)] = true
	}
	return set
}

// Claim is a unique stem for stem: every stem.extension (an empty extension is the bare stem, e.g. ["md", ""] for
// a page's file and folder) must be free; all are then taken.
func (s *NameSet) Claim(stem string, extensions ...string) string {
	for attempt := 1; ; attempt++ {
		candidate := stem
		if attempt > 1 {
			candidate = fmt.Sprintf("%s (%d)", stem, attempt)
		}
		names := make([]string, len(extensions))
		free := true
		for i, extension := range extensions {
			names[i] = strings.ToLower(WithExtension(candidate, extension))
			free = free && !s.taken[names[i]]
		}
		if free {
			for _, name := range names {
				s.taken[name] = true
			}
			return candidate
		}
	}
}

// WithExtension is stem.extension, or just stem without an extension.
func WithExtension(stem, extension string) string {
	if extension == "" {
		return stem
	}
	return stem + "." + extension
}

// RelativeLink is the path of target relative to the folder fromDir (both archive paths with /), with every
// segment percent-encoded for use as a Markdown link destination.
func RelativeLink(fromDir, target []string) string {
	common := 0
	for common < len(fromDir) && common < len(target) && fromDir[common] == target[common] {
		common++
	}
	var parts []string
	for range fromDir[common:] {
		parts = append(parts, "..")
	}
	for _, segment := range target[common:] {
		parts = append(parts, EncodeSegment(segment))
	}
	return strings.Join(parts, "/")
}

// EncodeSegment percent-encodes everything but unreserved characters and non-ASCII letters (which Markdown
// renderers and file browsers handle), so the link survives any Markdown dialect.
func EncodeSegment(segment string) string {
	var out strings.Builder
	for _, r := range segment {
		if r < utf8.RuneSelf && (isASCIIAlphanumeric(byte(r)) || strings.ContainsRune("-._~", r)) ||
			r >= utf8.RuneSelf && !unicode.IsControl(r) {
			out.WriteRune(r)
			continue
		}
		for _, b := range []byte(string(r)) {
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// ASCIIFileName is an ASCII-only download file name (quotes, backslashes, controls and non-ASCII replaced) for
// the plain filename= parameter.
func ASCIIFileName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '"' || r == '\\' || r == ';' || r == '%':
			return '_'
		case r < utf8.RuneSelf && r >= 0x20 && r != 0x7f:
			return r
		}
		return '_'
	}, name)
}

// RFC5987 is the RFC 5987 ext-value encoding (UTF-8, percent-encoded attr-chars) for filename*=.
func RFC5987(value string) string {
	var out strings.Builder
	out.WriteString("UTF-8''")
	for i := 0; i < len(value); i++ {
		b := value[i]
		if isASCIIAlphanumeric(b) || strings.IndexByte("!#$&+-.^_`|~", b) >= 0 {
			out.WriteByte(b)
		} else {
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

func isASCIIAlphanumeric(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func asciiAlphanumeric(text string) bool {
	for i := 0; i < len(text); i++ {
		if !isASCIIAlphanumeric(text[i]) {
			return false
		}
	}
	return true
}

func asciiUpper(text string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		return r
	}, text)
}

func firstChars(value string, limit int) string {
	count := 0
	for index := range value {
		if count == limit {
			return value[:index]
		}
		count++
	}
	return value
}
