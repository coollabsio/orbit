package searchindex

import (
	"cmp"
	"slices"

	"github.com/coollabsio/orbit/server/internal/platform/searchtext"
)

// Ranked is one result with what the merge orders by.
type Ranked[T any] struct {
	Item  T
	Score searchtext.Score
	// Rank is the index rank (BM25 / -ts_rank): lower is better; 0 when unknown.
	Rank float64
	// UpdatedAt is when the item last changed (ms).
	UpdatedAt int64
}

// Found is a source's results, best first.
type Found[T any] struct {
	Items []Ranked[T]
	// Total is the matches within CAP.
	Total int
	// Capped: more than CAP matched.
	Capped bool
}

// Finish sorts items best first and keeps limit of them.
func Finish[T any](items []Ranked[T], total, limit int) Found[T] {
	slices.SortStableFunc(items, Compare[T])
	if len(items) > limit {
		items = items[:limit]
	}
	return Found[T]{Items: items, Total: max(total, len(items)), Capped: total >= CAP}
}

// Map converts the items of found with f.
func Map[T, U any](found Found[T], f func(T) U) Found[U] {
	items := make([]Ranked[U], len(found.Items))
	for i, ranked := range found.Items {
		items[i] = Ranked[U]{Item: f(ranked.Item), Score: ranked.Score, Rank: ranked.Rank, UpdatedAt: ranked.UpdatedAt}
	}
	return Found[U]{Items: items, Total: found.Total, Capped: found.Capped}
}

// Compare orders better first: the tier score, then the index rank, then the newer.
func Compare[T any](a, b Ranked[T]) int {
	if c := a.Score.Compare(b.Score); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Rank, b.Rank); c != 0 {
		return c
	}
	return cmp.Compare(b.UpdatedAt, a.UpdatedAt)
}

// TextRange is a [start, end) range of a highlight in UTF-16 code units of the text.
type TextRange struct {
	Start uint32 `json:"start"`
	End   uint32 `json:"end"`
}

// TextRanges converts the engine's ranges to the API's TextRange. The result is never nil.
func TextRanges(ranges []searchtext.Range) []TextRange {
	out := make([]TextRange, 0, len(ranges))
	for _, r := range ranges {
		out = append(out, TextRange{Start: r[0], End: r[1]})
	}
	return out
}
