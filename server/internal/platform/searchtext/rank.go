package searchtext

// Result tiers. BM25 and `ts_rank` values of different indexes cannot be compared, so each result gets a tier from
// what it matched, computed the same way for every kind of item; the merge orders by tier first, then by the index's
// own rank and by recency.

import (
	"cmp"
	"slices"
	"strings"
)

// Tier is how well a result matches, best first: a lower Tier is better, so `score.Tier <= TierAll` means "every
// word or better".
type Tier int

const (
	// TierExact: the title (or name, or ID) is the query.
	TierExact Tier = iota
	// TierTitlePrefix: the title starts with the query.
	TierTitlePrefix
	// TierTitleAll: every word is in the title.
	TierTitleAll
	// TierAll: every word is in the item.
	TierAll
	// TierPartial: some words are in the item.
	TierPartial
	// TierTypo: found only after typo correction.
	TierTypo
)

// String returns the Rust variant name of the tier ("Exact", "TitlePrefix", …).
func (t Tier) String() string {
	switch t {
	case TierExact:
		return "Exact"
	case TierTitlePrefix:
		return "TitlePrefix"
	case TierTitleAll:
		return "TitleAll"
	case TierAll:
		return "All"
	case TierPartial:
		return "Partial"
	case TierTypo:
		return "Typo"
	}
	return "Tier(?)"
}

// Score is what a result matched.
type Score struct {
	Tier Tier
	// Matched is the number of query words found (word forms and prefixes count).
	Matched int
	// Exact is the number of query words found exactly as typed.
	Exact int
}

// Compare orders scores better first: the tier, then more words, then more exact words. It returns a negative number
// when s is better than other, 0 when they are equal, and a positive number when s is worse (Rust's
// Ordering::Less, Equal, Greater), so `slices.SortFunc(results, func(a, b R) int { return a.Score.Compare(b.Score) })`
// puts the best first.
func (s Score) Compare(other Score) int {
	return cmp.Or(
		cmp.Compare(s.Tier, other.Tier),
		cmp.Compare(other.Matched, s.Matched),
		cmp.Compare(other.Exact, s.Exact),
	)
}

// inWords reports whether term is in list (hit), and whether it is there exactly as typed.
func inWords(term Term, list []string) (hit, exact bool) {
	if len(term.Parts) == 1 {
		exact = slices.Contains(list, term.Parts[0])
		if exact {
			return true, true
		}
		return slices.ContainsFunc(list, term.MatchesWord), false
	}
	// a phrase: its words in order
	size := len(term.Parts)
	last := size - 1
	found := false
	for start := 0; start+size <= len(list); start++ {
		fits := true
		for index, part := range term.Parts {
			word := list[start+index]
			if !(word == part || (index == last && term.Prefix && strings.HasPrefix(word, part))) {
				fits = false
				break
			}
		}
		if fits {
			found = true
			break
		}
	}
	if !found {
		return false, false
	}
	for start := 0; start+size <= len(list); start++ {
		if slices.Equal(list[start:start+size], term.Parts) {
			return true, true
		}
	}
	return true, false
}

// Rank scores a result with title and other searchable texts (body, comment, values) against q. corrected marks a
// result of a typo-corrected query. It is the Rust crate's `score` function.
func Rank(q Query, title string, texts []string, corrected bool) Score {
	titleWords := Words(title)
	// one word list per text: a phrase must not run across two fields (an email's end and a title's start)
	otherWords := make([][]string, len(texts))
	for index, text := range texts {
		otherWords[index] = Words(text)
	}
	terms := q.Terms
	matched, exact, inTitle := 0, 0, 0
	for _, term := range terms {
		titleHit, titleExact := inWords(term, titleWords)
		otherHit, otherExact := false, false
		for _, list := range otherWords {
			hit, wordExact := inWords(term, list)
			otherHit = otherHit || hit
			otherExact = otherExact || wordExact
		}
		if titleHit {
			inTitle++
		}
		if titleHit || otherHit {
			matched++
		}
		if titleExact || otherExact {
			exact++
		}
	}
	var queryWords []string
	for _, term := range terms {
		queryWords = append(queryWords, term.Parts...)
	}
	var tier Tier
	switch {
	case corrected:
		tier = TierTypo
	case len(queryWords) > 0 && slices.Equal(titleWords, queryWords):
		tier = TierExact
	case len(queryWords) > 0 && len(titleWords) >= len(queryWords) && titleStartsWith(titleWords, queryWords, terms):
		tier = TierTitlePrefix
	case len(terms) > 0 && inTitle == len(terms):
		tier = TierTitleAll
	case len(terms) > 0 && matched == len(terms):
		tier = TierAll
	default:
		tier = TierPartial
	}
	return Score{Tier: tier, Matched: matched, Exact: exact}
}

// titleStartsWith reports whether the title's words start with the query's words, the last one as a prefix when the
// last term is one.
func titleStartsWith(titleWords, queryWords []string, terms []Term) bool {
	lastPrefix := len(terms) > 0 && terms[len(terms)-1].Prefix
	for index, part := range queryWords {
		word := titleWords[index]
		if !(word == part || (index == len(queryWords)-1 && lastPrefix && strings.HasPrefix(word, part))) {
			return false
		}
	}
	return true
}
