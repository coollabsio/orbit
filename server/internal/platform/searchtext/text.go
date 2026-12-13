package searchtext

// Words of a text as the indexes see them: runs of letters and digits, lower case, without diacritics. This matches
// SQLite FTS5 `unicode61 remove_diacritics 2` and the Postgres `orbit_search` configuration (`unaccent` + `simple`,
// after non-alphanumerics become spaces) closely enough for highlights, tiers and typo correction; the database
// decides what matches.
//
// Character classes follow Rust's char methods. Rust's tables follow the Unicode version of its toolchain and Go's
// follow the Unicode version of the unicode package, so a character added in a newer Unicode version may be a
// letter on one side only. Rust strings are always valid UTF-8; Go reads each invalid byte as U+FFFD (not a word
// character), so such a byte splits words.

import (
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/kljensen/snowball/english"
	"golang.org/x/text/unicode/norm"
)

// Token is a word of a text, folded, with its place in the original text in UTF-16 code units (the offsets the web
// client uses for highlights).
type Token struct {
	Folded string
	Start  uint32
	End    uint32
}

// Fold returns text in lower case without diacritics ("Über" → "uber").
func Fold(text string) string {
	var folded strings.Builder
	folded.Grow(len(text))
	for _, character := range text {
		foldRune(character, &folded)
	}
	return folded.String()
}

// foldRune writes the lower case of character, decomposed (NFD), without its combining marks. Rust's
// char::to_lowercase uses the full mapping; the only character whose full lower case differs from Go's simple
// mapping is U+0130 ("i" + U+0307 against "i"), and the combining U+0307 is dropped anyway.
func foldRune(character rune, into *strings.Builder) {
	if character < 0x80 {
		if 'A' <= character && character <= 'Z' {
			character += 'a' - 'A'
		}
		into.WriteRune(character)
		return
	}
	lower := unicode.ToLower(character)
	for _, part := range norm.NFD.String(string(lower)) {
		if !isCombiningMark(part) {
			into.WriteRune(part)
		}
	}
}

// isCombiningMark is unicode-normalization's is_combining_mark: General_Category Mn, Mc or Me.
func isCombiningMark(character rune) bool {
	return unicode.IsMark(character)
}

// isAlphabetic is Rust's char::is_alphabetic: the derived Alphabetic property (Lu, Ll, Lt, Lm, Lo, Nl,
// Other_Alphabetic, and the Other_Uppercase and Other_Lowercase characters through Uppercase and Lowercase).
// unicode.IsLetter alone misses Nl and symbols such as "Ⓐ".
func isAlphabetic(character rune) bool {
	return unicode.IsLetter(character) ||
		unicode.Is(unicode.Nl, character) ||
		unicode.Is(unicode.Other_Alphabetic, character) ||
		unicode.Is(unicode.Other_Uppercase, character) ||
		unicode.Is(unicode.Other_Lowercase, character)
}

// isNumeric is Rust's char::is_numeric: General_Category Nd, Nl or No.
func isNumeric(character rune) bool {
	return unicode.IsNumber(character)
}

// IsWordChar reports whether character is part of a word (FTS5 unicode61: letters, numbers, private use).
func IsWordChar(character rune) bool {
	return isAlphabetic(character) || isNumeric(character) || isCombiningMark(character)
}

// utf16Len is the number of UTF-16 code units of character (Rust's char::len_utf16).
func utf16Len(character rune) uint32 {
	if character >= 0x10000 {
		return 2
	}
	return 1
}

// Tokens returns the words of text, in order.
func Tokens(text string) []Token {
	tokens := []Token{}
	var current strings.Builder
	var start, offset uint32
	for _, character := range text {
		width := utf16Len(character)
		if IsWordChar(character) {
			if current.Len() == 0 {
				start = offset
			}
			foldRune(character, &current)
		} else if current.Len() != 0 {
			tokens = append(tokens, Token{Folded: current.String(), Start: start, End: offset})
			current.Reset()
		}
		offset += width
	}
	if current.Len() != 0 {
		tokens = append(tokens, Token{Folded: current.String(), Start: start, End: offset})
	}
	return tokens
}

// Words returns the folded words of text, without offsets.
func Words(text string) []string {
	tokens := Tokens(text)
	words := make([]string, len(tokens))
	for index, token := range tokens {
		words[index] = token.Folded
	}
	return words
}

// Stem returns the English stem of a folded word ("invited" → "invit"), or false when stemming would not help:
// short words, numbers, and words the stemmer leaves as they are.
//
// The stemmer is Snowball English (Porter2), as rust-stemmers' Algorithm::English; it stems stop words too.
func Stem(word string) (string, bool) {
	if utf8.RuneCountInString(word) < 4 {
		return "", false
	}
	for _, character := range word {
		if !isAlphabetic(character) {
			return "", false
		}
	}
	stemmed := english.Stem(word, true)
	// A stem of 3 letters or fewer as a prefix would match far too much ("use" → "us").
	if stemmed != word && utf8.RuneCountInString(stemmed) >= 4 {
		return stemmed, true
	}
	return "", false
}

// utf16Units returns text in UTF-16 code units.
func utf16Units(text string) []uint16 {
	return utf16.Encode([]rune(text))
}
