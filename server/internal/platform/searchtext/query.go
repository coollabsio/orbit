package searchtext

// A search box query: free words, quoted phrases and `key:value` filters, and the match expressions the indexes
// take.
//
// Matching works in tiers (see Mode): every word first, then any word. Each word matches itself, and also its
// English word forms when it has a useful stem ("invited" finds "invite", "invites", "invitation"). The last word of
// the query is a prefix, so results come while the user types. A quoted phrase matches exactly, without word forms.

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// MaxTerms is the number of words a query keeps; more are ignored (one keystroke must not build a huge expression).
const MaxTerms = 16

// Term is one word or phrase of a query.
type Term struct {
	// Parts are the folded words; more than one for a quoted phrase or a word with punctuation ("e-mail").
	Parts []string
	// Prefix: the last part is a prefix (the last word of a query, not quoted).
	Prefix bool
	// Exact: quoted, so no word forms and no typo correction.
	Exact bool
}

// Stem returns the English stem to match as a prefix, for a single unquoted word.
func (t Term) Stem() (string, bool) {
	if len(t.Parts) == 1 && !t.Exact {
		return Stem(t.Parts[0])
	}
	return "", false
}

// MatchesWord reports whether word (folded) matches this one-word term: equal, or starts with it when the term is a
// prefix, or starts with its stem.
func (t Term) MatchesWord(word string) bool {
	if len(t.Parts) != 1 {
		return false
	}
	part := t.Parts[0]
	if word == part || (t.Prefix && strings.HasPrefix(word, part)) {
		return true
	}
	stem, ok := t.Stem()
	return ok && strings.HasPrefix(word, stem)
}

// Filter is a `key:value` filter. The key is lower case; the value keeps its case, without quotes.
type Filter struct {
	Key   string
	Value string
}

// Query is a parsed query.
type Query struct {
	Terms   []Term
	Filters []Filter
	// Text is the free text: the input without its filters, words separated by one space.
	Text string
}

// IsEmpty reports whether the query has no words to match (filters may remain).
func (q Query) IsEmpty() bool {
	return len(q.Terms) == 0
}

// Filter returns the value of the first filter named key.
func (q Query) Filter(key string) (string, bool) {
	for _, filter := range q.Filters {
		if filter.Key == key {
			return filter.Value, true
		}
	}
	return "", false
}

// WithTerms returns the query with terms in place of its own (a typo-corrected query).
func (q Query) WithTerms(terms []Term) Query {
	return Query{Terms: terms, Filters: slices.Clone(q.Filters), Text: q.Text}
}

// isWhitespace is Rust's char::is_whitespace (the White_Space property).
func isWhitespace(character rune) bool {
	return unicode.Is(unicode.White_Space, character)
}

// split splits input into tokens, keeping `"two words"` and `key:"two words"` together.
func split(input string) []string {
	var tokens []string
	var current strings.Builder
	quoted := false
	for _, character := range input {
		switch {
		case character == '"':
			quoted = !quoted
			current.WriteRune(character)
		case isWhitespace(character) && !quoted:
			if current.Len() != 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(character)
		}
	}
	if current.Len() != 0 {
		tokens = append(tokens, current.String())
	}
	return tokens
}

// FilterSpans returns where each `key:value` token of input stands (UTF-16 code units, end exclusive), split as
// Parse splits: a quoted value (`subject:"last week"`) is one token. A word inside one is part of a filter, not text.
func FilterSpans(input string) [][2]uint32 {
	var spans [][2]uint32
	var at, start uint32
	quoted, inToken, colon := false, false, false
	end := func() {
		if inToken && colon {
			spans = append(spans, [2]uint32{start, at})
		}
		inToken, colon = false, false
	}
	for _, character := range input {
		if isWhitespace(character) && !quoted {
			end()
		} else {
			if !inToken {
				inToken, start = true, at
			}
			switch character {
			case '"':
				quoted = !quoted
			case ':':
				colon = true
			}
		}
		at += uint32(utf16.RuneLen(character))
	}
	end()
	return spans
}

// asciiLower is Rust's str::to_ascii_lowercase: only A–Z change.
func asciiLower(text string) string {
	return strings.Map(func(character rune) rune {
		if 'A' <= character && character <= 'Z' {
			return character + 'a' - 'A'
		}
		return character
	}, text)
}

// Parse parses input. A `key:value` token whose key is one of keys (lower case) is a filter; any other token is
// text. An empty value (`from:`) stays text.
func Parse(input string, keys []string) Query {
	return ParseWith(input, func(key, _ string) bool { return slices.Contains(keys, key) })
}

// ParseWith parses input, taking a `key:value` token as a filter when accept(key, value) (the key in lower case, the
// value without quotes); any other token is text. An empty value stays text.
func ParseWith(input string, accept func(key, value string) bool) Query {
	filters := []Filter{}
	var words []string
	tokens := split(input)
	// lastTokenIsWord: the input's last token is text, not a filter.
	lastTokenIsWord := false
	for index, token := range tokens {
		if key, value, ok := strings.Cut(token, ":"); ok {
			key = asciiLower(key)
			value = strings.TrimFunc(strings.Trim(value, `"`), isWhitespace)
			if value != "" && accept(key, value) {
				filters = append(filters, Filter{Key: key, Value: value})
				continue
			}
		}
		words = append(words, token)
		lastTokenIsWord = index == len(tokens)-1
	}
	terms := []Term{}
	// lastTermIsLastWord: the last term comes from the last word.
	lastTermIsLastWord := false
	for index, word := range words {
		quoted := len(word) > 1 && strings.HasPrefix(word, `"`) && strings.HasSuffix(word, `"`)
		parts := Words(word)
		if len(parts) == 0 {
			continue
		}
		terms = append(terms, Term{Parts: parts, Exact: quoted})
		lastTermIsLastWord = index == len(words)-1
		if len(terms) == MaxTerms {
			break
		}
	}
	// The word being typed is a prefix: the input's last token, unless the input ends in a space or a quote. A
	// filter typed after the word (`log from:sam`) ends it, as a quoted filter (`log from:"sam"`) does.
	last, _ := utf8.DecodeLastRuneInString(input)
	endsInSpace := input != "" && isWhitespace(last)
	typing := lastTokenIsWord && lastTermIsLastWord && !endsInSpace && !strings.HasSuffix(input, `"`)
	if typing {
		terms[len(terms)-1].Prefix = !terms[len(terms)-1].Exact
	}
	return Query{Terms: terms, Filters: filters, Text: strings.Join(words, " ")}
}

// Mode is how many words a result must match.
type Mode int

const (
	// ModeAll matches every word (tier 1).
	ModeAll Mode = iota
	// ModeAny matches at least one word (tier 2), for when every word finds too little.
	ModeAny
)

// FTS5 returns a SQLite FTS5 match expression, searching only columns, or false when the query has no words. Every
// token is quoted, and tokens hold only letters and digits, so user input cannot add FTS5 syntax.
func FTS5(q Query, mode Mode, columns []string) (string, bool) {
	if len(q.Terms) == 0 {
		return "", false
	}
	terms := make([]string, len(q.Terms))
	for index, term := range q.Terms {
		quotedParts := make([]string, len(term.Parts))
		for partIndex, part := range term.Parts {
			quotedParts[partIndex] = `"` + part + `"`
		}
		phrase := strings.Join(quotedParts, " + ")
		if term.Prefix {
			phrase += "*"
		}
		options := []string{phrase}
		if stem, ok := term.Stem(); ok {
			options = append(options, `"`+stem+`"*`)
		}
		if len(options) == 1 {
			terms[index] = options[0]
		} else {
			terms[index] = "(" + strings.Join(options, " OR ") + ")"
		}
	}
	separator := " AND "
	if mode == ModeAny {
		separator = " OR "
	}
	joined := strings.Join(terms, separator)
	switch len(columns) {
	case 0:
		return joined, true
	case 1:
		return columns[0] + " : (" + joined + ")", true
	default:
		return "{" + strings.Join(columns, " ") + "} : (" + joined + ")", true
	}
}

// TSQuery returns a Postgres `to_tsquery('orbit_search', …)` string, or false when the query has no words. The
// pieces hold only letters and digits, so user input cannot add tsquery syntax.
func TSQuery(q Query, mode Mode) (string, bool) {
	if len(q.Terms) == 0 {
		return "", false
	}
	terms := make([]string, len(q.Terms))
	for index, term := range q.Terms {
		phrase := strings.Join(term.Parts, " <-> ")
		if term.Prefix {
			phrase += ":*"
		}
		if stem, ok := term.Stem(); ok {
			terms[index] = "(" + phrase + " | " + stem + ":*)"
		} else if len(term.Parts) > 1 {
			terms[index] = "(" + phrase + ")"
		} else {
			terms[index] = phrase
		}
	}
	separator := " & "
	if mode == ModeAny {
		separator = " | "
	}
	return strings.Join(terms, separator), true
}

// WorkspaceToken returns the FTS5 token of a workspace in an index's `ws` column: `w` and the id without hyphens, so
// the tokenizer keeps it as one word.
func WorkspaceToken(workspaceID string) string {
	var token strings.Builder
	token.Grow(33)
	token.WriteByte('w')
	for _, character := range workspaceID {
		switch {
		case 'a' <= character && character <= 'z', '0' <= character && character <= '9':
			token.WriteRune(character)
		case 'A' <= character && character <= 'Z':
			token.WriteRune(character + 'a' - 'A')
		}
	}
	return token.String()
}

// FTS5InWorkspace returns an FTS5 expression limited to one workspace's rows (the index's `ws` column).
func FTS5InWorkspace(workspaceID, expression string) string {
	return `ws : "` + WorkspaceToken(workspaceID) + `" AND (` + expression + ")"
}
