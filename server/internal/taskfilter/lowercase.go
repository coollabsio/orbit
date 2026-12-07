package taskfilter

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// rustLowercase is the full lowercase mapping, which differs from Go's
// strings.ToLower for U+0130 (to "i̇", two code points) and for a word-final capital sigma (to ς).
func rustLowercase(text string) string {
	var out strings.Builder
	out.Grow(len(text))
	for i, r := range text {
		switch r {
		case 'İ':
			out.WriteString("i̇")
		case 'Σ':
			if finalSigma(text, i) {
				out.WriteRune('ς')
			} else {
				out.WriteRune('σ')
			}
		default:
			out.WriteRune(unicode.ToLower(r))
		}
	}
	return out.String()
}

// finalSigma is Unicode's Final_Sigma condition for the Σ at byte i: a cased letter before it and none after
// it, skipping case-ignorable characters.
func finalSigma(text string, i int) bool {
	before := text[:i]
	casedBefore := false
	for len(before) > 0 {
		r, size := utf8.DecodeLastRuneInString(before)
		before = before[:len(before)-size]
		if caseIgnorable(r) {
			continue
		}
		casedBefore = cased(r)
		break
	}
	if !casedBefore {
		return false
	}
	for _, r := range text[i+len("Σ"):] {
		if caseIgnorable(r) {
			continue
		}
		return !cased(r)
	}
	return true
}

// cased is the Unicode Cased property.
func cased(r rune) bool {
	return unicode.IsLower(r) || unicode.IsUpper(r) || unicode.IsTitle(r) ||
		unicode.Is(unicode.Other_Lowercase, r) || unicode.Is(unicode.Other_Uppercase, r)
}

// caseIgnorable is the Unicode Case_Ignorable property: Mn, Me, Cf, Lm, Sk, and Word_Break MidLetter,
// MidNumLet and Single_Quote.
func caseIgnorable(r rune) bool {
	switch r {
	case '\'', '.', ':', '^', '`', '·', '·', '՟', '״', '‘', '’', '․', '‧',
		'︓', '﹒', '﹕', '＇', '．', '：':
		return true
	}
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf, unicode.Lm, unicode.Sk)
}
