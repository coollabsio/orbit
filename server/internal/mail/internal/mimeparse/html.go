package mimeparse

import (
	"strings"
	"unicode/utf8"
)

// addHTMLToken adds a token, with `&...;` entities decoded.
func addHTMLToken(result *strings.Builder, token []byte, addSpace bool) {
	if addSpace {
		result.WriteByte(' ')
	}
	if len(token) >= 2 && token[0] == '&' && token[len(token)-1] == ';' {
		entity := token[1 : len(token)-1]
		var code uint32
		found := false
		if len(entity) > 0 && entity[0] == '#' {
			digits, radix := entity[1:], uint64(10)
			if len(digits) > 0 && (digits[0] == 'x' || digits[0] == 'X') {
				digits, radix = digits[1:], 16
			}
			code, found = parseRustU32Radix(digits, radix)
		} else {
			code, found = htmlEntities[string(entity)]
		}
		if found {
			if code > utf8.MaxRune || (code >= 0xD800 && code <= 0xDFFF) {
				result.WriteRune(utf8.RuneError)
			} else {
				result.WriteRune(rune(code))
			}
			return
		}
	}
	result.Write(token)
}

// parseRustU32Radix parses a u32 in a radix: an optional '+', then at least one digit, no overflow.
func parseRustU32Radix(digits []byte, radix uint64) (uint32, bool) {
	if len(digits) > 0 && digits[0] == '+' {
		digits = digits[1:]
	}
	if len(digits) == 0 {
		return 0, false
	}
	var value uint64
	for _, ch := range digits {
		d := hexValue(ch)
		if d < 0 || uint64(d) >= radix {
			return 0, false
		}
		value = value*radix + uint64(d)
		if value > 0xFFFFFFFF {
			return 0, false
		}
	}
	return uint32(value), true
}

// HTMLToText converts HTML to plain text.
func HTMLToText(text string) string {
	input := []byte(text)
	var result strings.Builder
	result.Grow(len(input))

	inTag, inHead, inStyle, inScript, inTemplate, inComment := false, false, false, false, false, false
	isTokenStart, isAfterSpace, isTagClose, isNewLine := true, false, false, true
	tokenStart, tokenEnd := 0, 0
	tagTokenPos, commentPos := 0, 0
	hidden := func() bool { return inHead || inStyle || inScript || inTemplate }

	for pos, ch := range input {
		if inComment {
			switch {
			case ch == '-':
				commentPos++
			case ch == '>' && commentPos == 2:
				commentPos = 0
				inComment = false
				inTag = false
				isTokenStart = true
			default:
				commentPos = 0
			}
			continue
		}
		switch {
		case ch == '<':
			if !inTag && !hidden() && !isTokenStart {
				addHTMLToken(&result, input[tokenStart:tokenEnd+1], isAfterSpace)
				isAfterSpace = false
			}
			tagTokenPos = 0
			inTag = true
			isTokenStart = true
			isTagClose = false
			continue
		case ch == '>' && inTag:
			if tagTokenPos == 1 && tokenEnd+1 >= tokenStart && tokenEnd+1 <= len(input) {
				tag := string(input[tokenStart : tokenEnd+1])
				switch {
				case equalFoldASCII(tag, "br") || (equalFoldASCII(tag, "p") && isTagClose):
					result.WriteByte('\n')
					isAfterSpace = false
					isNewLine = true
				case equalFoldASCII(tag, "head"):
					inHead = !isTagClose
				case equalFoldASCII(tag, "style"):
					inStyle = !isTagClose
				case equalFoldASCII(tag, "script"):
					inScript = !isTagClose
				case equalFoldASCII(tag, "template"):
					inTemplate = !isTagClose
				}
			}
			inTag = false
			isTokenStart = true
			continue
		case ch == '/' && inTag:
			if tagTokenPos == 0 {
				isTagClose = true
			}
			continue
		case ch == '!' && inTag && tagTokenPos == 0:
			if pos+3 <= len(input) && input[pos+1] == '-' && input[pos+2] == '-' {
				inComment = true
				continue
			}
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
			if !inTag && !hidden() {
				if !isTokenStart {
					addHTMLToken(&result, input[tokenStart:tokenEnd+1], isAfterSpace && !isNewLine)
					isNewLine = false
				}
				isAfterSpace = true
			}
			isTokenStart = true
			continue
		case ch == '&' && !inTag && !isTokenStart && !inHead:
			if inStyle || inScript || inTemplate {
				continue
			}
			addHTMLToken(&result, input[tokenStart:tokenEnd+1], isAfterSpace && !isNewLine)
			isNewLine = false
			isTokenStart = true
			isAfterSpace = false
		case ch == ';' && !inTag && !isTokenStart && !inHead:
			if inStyle || inScript || inTemplate {
				continue
			}
			addHTMLToken(&result, input[tokenStart:pos+1], isAfterSpace && !isNewLine)
			isTokenStart = true
			isAfterSpace = false
			isNewLine = false
			continue
		}
		if isTokenStart {
			tokenStart = pos
			isTokenStart = false
			if inTag {
				tagTokenPos++
			}
		}
		tokenEnd = pos
	}

	if !inTag && !isTokenStart && !hidden() {
		addHTMLToken(&result, input[tokenStart:tokenEnd+1], isAfterSpace && !isNewLine)
	}
	return result.String()
}
