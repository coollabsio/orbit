package searchtext

// Typo correction against a vocabulary of the words in a workspace's titles and names (not bodies: the vocabulary
// stays small, and a correction then leads to something with that word in its name). A caller shows a correction
// only when the corrected search finds results the user may open, so the vocabulary never reveals a word by itself.

import (
	"cmp"
	"slices"
	"strings"
)

// MinLength is the length below which words are never corrected: too many short words are one edit apart.
const MinLength = 4

// vocabularyWord is a known word, its characters and how often it occurs.
type vocabularyWord struct {
	chars []rune
	word  string
	count uint32
}

// vocabularyLength holds the known words of one length (in characters).
type vocabularyLength struct {
	length int
	words  []vocabularyWord
}

// Vocabulary holds folded words and how often each occurs, grouped by length for the lookup.
//
// The Rust crate keeps the groups in a HashMap, so on a full tie (same distance and same count) the word Correct
// returns depends on the map's random order. This port is deterministic: lengths ascending, then words in byte
// order, and the first of a full tie wins.
type Vocabulary struct {
	byLength []vocabularyLength
	words    int
}

// VocabularyFromTexts returns the vocabulary of texts.
func VocabularyFromTexts(texts []string) *Vocabulary {
	counts := map[string]uint32{}
	for _, text := range texts {
		for _, word := range Words(text) {
			chars := []rune(word)
			if len(chars) >= MinLength-1 && !allASCIIDigits(chars) {
				counts[word]++
			}
		}
	}
	groups := map[int][]vocabularyWord{}
	for word, count := range counts {
		chars := []rune(word)
		groups[len(chars)] = append(groups[len(chars)], vocabularyWord{chars: chars, word: word, count: count})
	}
	vocabulary := &Vocabulary{words: len(counts)}
	for length, list := range groups {
		slices.SortFunc(list, func(a, b vocabularyWord) int { return strings.Compare(a.word, b.word) })
		vocabulary.byLength = append(vocabulary.byLength, vocabularyLength{length: length, words: list})
	}
	slices.SortFunc(vocabulary.byLength, func(a, b vocabularyLength) int { return cmp.Compare(a.length, b.length) })
	return vocabulary
}

func allASCIIDigits(chars []rune) bool {
	for _, character := range chars {
		if character < '0' || character > '9' {
			return false
		}
	}
	return true
}

// Len returns the number of distinct words.
func (v *Vocabulary) Len() int {
	return v.words
}

// IsEmpty reports whether the vocabulary has no words.
func (v *Vocabulary) IsEmpty() bool {
	return v.words == 0
}

// Contains reports whether word (folded) is in the vocabulary.
func (v *Vocabulary) Contains(word string) bool {
	length := len([]rune(word))
	for _, group := range v.byLength {
		if group.length != length {
			continue
		}
		for _, known := range group.words {
			if known.word == word {
				return true
			}
		}
	}
	return false
}

// Correct returns the closest known word to word (folded): one edit away (two for words of 8 letters or more), the
// most frequent on a tie. It returns false when the word is known, too short, or nothing is close. For a prefix
// word, a known word that starts with it counts as known, and a correction may be a prefix of a longer known word.
func (v *Vocabulary) Correct(word string, prefix bool) (string, bool) {
	target := []rune(word)
	if len(target) < MinLength || allASCIIDigits(target) {
		return "", false
	}
	if v.Contains(word) {
		return "", false
	}
	if prefix {
		for _, group := range v.byLength {
			if group.length <= len(target) {
				continue
			}
			for _, known := range group.words {
				if strings.HasPrefix(known.word, word) {
					return "", false
				}
			}
		}
	}
	limit := 1
	if len(target) >= 8 {
		limit = 2
	}
	shortest := max(len(target)-limit, 0)
	longest := len(target) + limit
	found := false
	var bestDistance int
	var bestCount uint32
	var bestWord string
	for _, group := range v.byLength {
		if group.length < shortest || (!prefix && group.length > longest) {
			continue
		}
		for _, known := range group.words {
			var distance int
			var ok bool
			if prefix && len(known.chars) > len(target) {
				// the typed word may be the start of the known one
				distance, ok = editDistance(target, known.chars[:len(target)], limit)
			} else {
				distance, ok = editDistance(target, known.chars, limit)
			}
			if !ok {
				continue
			}
			if !found || distance < bestDistance || (distance == bestDistance && known.count > bestCount) {
				found, bestDistance, bestCount, bestWord = true, distance, known.count, known.word
			}
		}
	}
	return bestWord, found
}

// CorrectQuery returns q with each correctable word replaced, or false when nothing changed.
func (v *Vocabulary) CorrectQuery(q Query) (Query, bool) {
	changed := false
	terms := make([]Term, len(q.Terms))
	for index, term := range q.Terms {
		terms[index] = cloneTerm(term)
		if term.Exact || len(term.Parts) != 1 {
			continue
		}
		if word, ok := v.Correct(term.Parts[0], term.Prefix); ok {
			changed = true
			terms[index] = Term{Parts: []string{word}}
		}
	}
	if !changed {
		return Query{}, false
	}
	return q.WithTerms(terms), true
}

func cloneTerm(term Term) Term {
	term.Parts = slices.Clone(term.Parts)
	return term
}

// editDistance returns the optimal string alignment distance between a and b (adjacent swaps count as one edit), or
// false when it is above limit.
func editDistance(a, b []rune, limit int) (int, bool) {
	if abs(len(a)-len(b)) > limit {
		return 0, false
	}
	width := len(b) + 1
	previous2 := make([]int, width)
	previous := make([]int, width)
	for index := range previous {
		previous[index] = index
	}
	current := make([]int, width)
	for i := 1; i <= len(a); i++ {
		current[0] = i
		rowMin := current[0]
		for j := 1; j <= len(b); j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}
			value := min(previous[j]+1, current[j-1]+1, previous[j-1]+cost)
			if i > 1 && j > 1 && a[i-1] == b[j-2] && a[i-2] == b[j-1] {
				value = min(value, previous2[j-2]+1)
			}
			current[j] = value
			rowMin = min(rowMin, value)
		}
		if rowMin > limit {
			return 0, false
		}
		previous2, previous, current = previous, current, previous2
	}
	distance := previous[len(b)]
	if distance > limit {
		return 0, false
	}
	return distance, true
}

func abs(value int) int {
	if value < 0 {
		return -value
	}
	return value
}
