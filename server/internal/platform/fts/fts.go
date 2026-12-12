// Package fts turns a user's search words into the query text of the page_search index: an FTS5 MATCH expression
// on SQLite, a to_tsquery('orbit_search', …) string on Postgres. Neither exposes the index's query syntax.
package fts

import (
	"strings"
	"unicode"
)

// MaxTerms is the most words of a search that are searched for.
const MaxTerms = 16

// Query builds an FTS5 query: every whitespace-separated word becomes a quoted string, words without a letter or
// digit are dropped, the last word matches as a prefix, and all words must match. With column set, each word
// must be in that column of the table. false when nothing is searchable (fts_query).
func Query(input, column string) (string, bool) {
	filter := ""
	if column != "" {
		filter = column + " : "
	}
	var terms []string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		// `"` separates tokens anyway; inside the quoted string it would end it.
		term = strings.ReplaceAll(term, `"`, " ")
		if !strings.ContainsFunc(term, isAlphanumeric) {
			continue
		}
		terms = append(terms, term)
		if len(terms) == MaxTerms {
			break
		}
	}
	if len(terms) == 0 {
		return "", false
	}
	quoted := make([]string, len(terms))
	for i, term := range terms {
		quoted[i] = filter + `"` + term + `"`
		if i == len(terms)-1 {
			quoted[i] += "*"
		}
	}
	return strings.Join(quoted, " "), true
}

// TSQuery is the Postgres counterpart of Query. Every whitespace-separated term is split into alphanumeric runs
// like the unicode61 tokenizer; the runs of one term form a phrase, terms are ANDed, and the last run is a prefix
// (pg_tsquery). With weights set ("A": titles), each lexeme must have one of them. The pieces are purely
// alphanumeric, so they cannot inject tsquery syntax.
func TSQuery(input, weights string) (string, bool) {
	var terms [][]string
	for _, term := range strings.FieldsFunc(input, unicode.IsSpace) {
		var parts []string
		for _, part := range strings.FieldsFunc(term, func(r rune) bool { return !isAlphanumeric(r) }) {
			parts = append(parts, strings.ToLower(part))
		}
		if len(parts) == 0 {
			continue
		}
		terms = append(terms, parts)
		if len(terms) == MaxTerms {
			break
		}
	}
	if len(terms) == 0 {
		return "", false
	}
	phrases := make([]string, len(terms))
	for i, parts := range terms {
		marked := make([]string, len(parts))
		for j, part := range parts {
			prefix := i == len(terms)-1 && j == len(parts)-1
			switch {
			case prefix:
				part += ":*" + weights
			case weights != "":
				part += ":" + weights
			}
			marked[j] = part
		}
		phrases[i] = strings.Join(marked, " <-> ")
	}
	return strings.Join(phrases, " & "), true
}

// isAlphanumeric reports Unicode Alphabetic or Numeric (Nd, Nl, No).
func isAlphanumeric(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Other_Alphabetic, r) ||
		unicode.Is(unicode.Nl, r)
}
