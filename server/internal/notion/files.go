package notion

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The Notion file host allowlist and file names.

var exactHosts = []string{
	"file.notion.so",
	"prod-files-secure.s3.us-west-2.amazonaws.com",
	"notion-static.com",
}

var ownedDomainSuffixes = []string{".notion-static.com"}

var pathStyleS3Hosts = []string{"s3.us-west-2.amazonaws.com", "s3-us-west-2.amazonaws.com"}

var notionBuckets = []string{
	"secure.notion-static.com",
	"public.notion-static.com",
	"prod-files-secure",
}

// IsAllowedFileURL reports whether url is a Notion-hosted file that the importer may download.
func IsAllowedFileURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && isAllowedNotionFile(u)
}

func isAllowedNotionFile(u *url.URL) bool {
	if !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Opaque != "" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, exact := range exactHosts {
		if host == exact {
			return true
		}
	}
	for _, suffix := range ownedDomainSuffixes {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	for _, s3 := range pathStyleS3Hosts {
		if host == s3 {
			bucket, _, _ := strings.Cut(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
			for _, b := range notionBuckets {
				if bucket == b {
					return true
				}
			}
			return false
		}
	}
	return false
}

// SuggestedFileName is the downloadName query parameter, else the last path segment, sanitized.
func SuggestedFileName(u *url.URL) string {
	if values, err := url.ParseQuery(u.RawQuery); err == nil {
		if names, ok := values["downloadName"]; ok && len(names) > 0 {
			return SanitizeFileName(names[0])
		}
	}
	path := u.EscapedPath()
	last := path
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		last = path[i+1:]
	}
	if path == "" {
		last = ""
	}
	return SanitizeFileName(percentDecode(last))
}

// SanitizeFileName replaces path separators and control characters, trims dots and spaces, and keeps at most
// 200 characters; an empty result is "file".
func SanitizeFileName(raw string) string {
	var cleaned strings.Builder
	for _, c := range raw {
		if c == '/' || c == '\\' || unicode.IsControl(c) {
			cleaned.WriteRune('_')
		} else {
			cleaned.WriteRune(c)
		}
	}
	trimmed := strings.TrimFunc(cleaned.String(), func(c rune) bool { return c == '.' || unicode.IsSpace(c) })
	if trimmed == "" {
		return "file"
	}
	return takeChars(trimmed, 200)
}

func takeChars(value string, limit int) string {
	count := 0
	for i := range value {
		if count == limit {
			return value[:i]
		}
		count++
	}
	return value
}

func percentDecode(input string) string {
	out := make([]byte, 0, len(input))
	for i := 0; i < len(input); {
		if input[i] == '%' && i+2 < len(input) {
			high, okHigh := hexValue(input[i+1])
			low, okLow := hexValue(input[i+2])
			if okHigh && okLow {
				out = append(out, high*16+low)
				i += 3
				continue
			}
		}
		out = append(out, input[i])
		i++
	}
	return strings.ToValidUTF8(string(out), string(utf8.RuneError))
}

func hexValue(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	}
	return 0, false
}
