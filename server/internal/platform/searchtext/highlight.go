package searchtext

// Highlights and snippets, computed here rather than by FTS5 `highlight()` or Postgres `ts_headline`: both backends
// then mark the same words, word forms and prefixes included, and the indexes need not store the text.

import (
	"strings"
	"unicode/utf16"
)

// Range is `[start, end)` of a text in UTF-16 code units (the offsets of a JavaScript string). It encodes as a JSON
// array of two numbers.
type Range [2]uint32

// matched reports which tokens match a term of q; a phrase marks its words only where they appear in order.
func matched(tokens []Token, q Query) []bool {
	marks := make([]bool, len(tokens))
	for _, term := range q.Terms {
		markTerm(tokens, term, marks)
	}
	return marks
}

func markTerm(tokens []Token, term Term, marks []bool) {
	if len(term.Parts) == 1 {
		for index, token := range tokens {
			if term.MatchesWord(token.Folded) {
				marks[index] = true
			}
		}
		return
	}
	last := len(term.Parts) - 1
	for start := 0; start < len(tokens)-last; start++ {
		fits := true
		for offset, part := range term.Parts {
			word := tokens[start+offset].Folded
			if !(word == part || (offset == last && term.Prefix && strings.HasPrefix(word, part))) {
				fits = false
				break
			}
		}
		if fits {
			for index := start; index <= start+last; index++ {
				marks[index] = true
			}
		}
	}
}

// Highlight returns the matched words of text, as ranges.
func Highlight(text string, q Query) []Range {
	tokens := Tokens(text)
	ranges := []Range{}
	for index, mark := range matched(tokens, q) {
		if mark {
			ranges = append(ranges, Range{tokens[index].Start, tokens[index].End})
		}
	}
	return ranges
}

// Snippet returns a part of text of about words words around its first match (the start when nothing matches), with
// `…` where it cuts the text, and the matched words in it. Line breaks become spaces.
func Snippet(text string, q Query, words int) (string, []Range) {
	tokens := Tokens(text)
	if len(tokens) == 0 {
		return "", []Range{}
	}
	marks := matched(tokens, q)
	first := 0
	for index, mark := range marks {
		if mark {
			first = index
			break
		}
	}
	// A little context before the match, the rest after it.
	before := min(words/4, first)
	startToken := first - before
	endToken := min(startToken+words, len(tokens))
	startToken = min(max(endToken-words, 0), startToken)

	units := utf16Units(text)
	var from uint32
	if startToken != 0 {
		from = tokens[startToken].Start
	}
	to := uint32(len(units))
	if endToken != len(tokens) {
		to = tokens[endToken-1].End
	}
	body := string(utf16.Decode(units[from:to]))
	lead, tail := "", ""
	if from > 0 {
		lead = "…"
	}
	if int(to) < len(units) {
		tail = "…"
	}
	shift := uint32(len(utf16.Encode([]rune(lead))))
	var snippet strings.Builder
	snippet.Grow(len(body) + 6)
	snippet.WriteString(lead)
	for _, character := range body {
		if character == '\n' || character == '\r' {
			character = ' '
		}
		snippet.WriteRune(character)
	}
	snippet.WriteString(tail)
	ranges := []Range{}
	for index := startToken; index < endToken; index++ {
		if marks[index] {
			token := tokens[index]
			ranges = append(ranges, Range{token.Start - from + shift, token.End - from + shift})
		}
	}
	return snippet.String(), ranges
}
