package drive

import "strings"

const octetStream = "application/octet-stream"

// NormalizeMediaType is the essence of a declared media type (`type/subtype`, lowercase, no parameters), or
// application/octet-stream when the value is not a valid media type.
func NormalizeMediaType(value string) string {
	essence, _, _ := strings.Cut(value, ";")
	essence = strings.ToLower(strings.TrimSpace(essence))
	kind, subtype, ok := strings.Cut(essence, "/")
	if !ok || !isToken(kind) || !isToken(subtype) {
		return octetStream
	}
	return essence
}

func isToken(part string) bool {
	if part == "" {
		return false
	}
	for i := 0; i < len(part); i++ {
		b := part[i]
		isAlnum := b < 0x80 && (b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z')
		if !isAlnum && !strings.ContainsRune("!#$%&'*+-.^_`|~", rune(b)) {
			return false
		}
	}
	return true
}

// MediaType is the media type a stored file gets: the sniffed one, or the declared one when sniffing found
// nothing better than application/octet-stream.
func MediaType(sniffed string, declared *string) string {
	if sniffed == octetStream && declared != nil {
		return *declared
	}
	return sniffed
}
