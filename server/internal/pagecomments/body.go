// Package pagecomments is the comment threads
// on a page, anchored to text by BlockNote's `comment` mark inside the collaborative document (the mark's
// threadId is a thread id here; the server never writes the mark). A thread holds comments whose bodies are
// BlockNote blocks of the comment editor (paragraphs with styled text, links and `mention` inline content).
//
// Access is the page's: teamspace pages for every member, private pages for their owner only, trashed pages for
// nobody; everyone else gets ErrPageNotFound, the same as for an unknown id. Anyone who can see the page can
// start threads, reply, resolve and reopen; only authors edit or delete their comments, and only a thread's
// creator (or a comment moderator) deletes the whole thread.
//
// Mentions are read from the body (`mention` nodes with a userId). Only members who can see the page count;
// newly mentioned ones (never the author) get a page_comment_mentioned notification.
package pagecomments

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/collab/doc"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	// Blocks in one comment.
	maxBlocks = 50
	// Characters of a comment's plain text (mention names included).
	maxTextChars = 10_000
	// Serialized size of a comment body.
	maxBodyBytes = 64 * 1024
	// Characters of the quoted text stored with a thread.
	maxQuoteChars = 1_000
	// Distinct users one comment may mention.
	maxMentions         = 50
	maxMentionNameChars = 100
)

// Body is a validated comment body (CommentBody).
type Body struct {
	blocks   []any
	text     string
	mentions []id.ID
}

// Text is the body's plain text (mentions as @name).
func (b Body) Text() string { return b.text }

// Mentions is every user id the body mentions, in id order (before the visibility filter).
func (b Body) Mentions() []id.ID { return b.mentions }

// ParseBody keeps paragraphs with text, links (safe hrefs only; others become plain text) and mentions, and drops
// everything else. It fails when nothing readable remains or a limit is hit.
func ParseBody(value any) (Body, error) {
	invalid := &InvalidError{Field: "body"}
	blocks, ok := value.([]any)
	if !ok || len(blocks) == 0 || len(blocks) > maxBlocks {
		return Body{}, invalid
	}
	clean := make([]any, 0, len(blocks))
	lines := make([]string, 0, len(blocks))
	mentions := map[id.ID]bool{}
	for _, raw := range blocks {
		block, _ := raw.(map[string]any)
		if kind, _ := block["type"].(string); kind != "paragraph" {
			continue
		}
		content := []any{}
		var line strings.Builder
		items, _ := block["content"].([]any)
		for _, item := range items {
			var err error
			if content, err = cleanInline(item, content, &line, mentions); err != nil {
				return Body{}, err
			}
		}
		lines = append(lines, line.String())
		props := map[string]any{}
		if source, ok := block["props"].(map[string]any); ok {
			for _, key := range []string{"textColor", "backgroundColor", "textAlignment"} {
				if value, ok := source[key].(string); ok && len(value) <= 32 {
					props[key] = value
				}
			}
		}
		out := map[string]any{"type": "paragraph", "props": props, "content": content, "children": []any{}}
		if blockID, ok := block["id"].(string); ok && len(blockID) <= 64 {
			out["id"] = blockID
		}
		clean = append(clean, out)
	}
	text := strings.TrimSpace(strings.Join(lines, "\n"))
	if text == "" || utf8.RuneCountInString(text) > maxTextChars {
		return Body{}, invalid
	}
	if len(mentions) > maxMentions {
		return Body{}, &InvalidError{Field: "mentions"}
	}
	trimmed := doc.TrimCommentBlocks(clean)
	if len(doc.Marshal(trimmed)) > maxBodyBytes {
		return Body{}, invalid
	}
	ordered := make([]id.ID, 0, len(mentions))
	for userID := range mentions {
		ordered = append(ordered, userID)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].String() < ordered[j].String() })
	return Body{blocks: trimmed, text: text, mentions: ordered}, nil
}

func cleanStyles(styles any) map[string]any {
	out := map[string]any{}
	source, _ := styles.(map[string]any)
	for name, value := range source {
		switch name {
		case "bold", "italic", "underline", "strike", "code":
			if value == true {
				out[name] = true
			}
		}
	}
	return out
}

func cleanText(item any, line *strings.Builder) (map[string]any, bool) {
	object, _ := item.(map[string]any)
	text, ok := object["text"].(string)
	if !ok || text == "" {
		return nil, false
	}
	line.WriteString(text)
	return map[string]any{"type": "text", "text": text, "styles": cleanStyles(object["styles"])}, true
}

func cleanInline(item any, content []any, line *strings.Builder, mentions map[id.ID]bool) ([]any, error) {
	object, _ := item.(map[string]any)
	kind, _ := object["type"].(string)
	switch kind {
	case "text":
		if text, ok := cleanText(object, line); ok {
			content = append(content, text)
		}
	case "link":
		runs := []any{}
		children, _ := object["content"].([]any)
		for _, run := range children {
			if text, ok := cleanText(run, line); ok {
				runs = append(runs, text)
			}
		}
		normalized, ok := "", false
		if href, isString := object["href"].(string); isString {
			normalized, ok = doc.NormalizeLinkHref(href)
		}
		if ok && len(runs) > 0 {
			content = append(content, map[string]any{"type": "link", "href": normalized, "content": runs})
		} else {
			content = append(content, runs...)
		}
	case "mention":
		props, _ := object["props"].(map[string]any)
		raw, _ := props["userId"].(string)
		userID, err := id.Parse(raw)
		if err != nil {
			return nil, &InvalidError{Field: "mentions"}
		}
		name, _ := props["name"].(string)
		name = firstChars(name, maxMentionNameChars)
		line.WriteByte('@')
		line.WriteString(name)
		mentions[userID] = true
		content = append(content, map[string]any{"type": "mention",
			"props": map[string]any{"userId": userID.String(), "name": name}})
	}
	return content, nil
}

// quote is the stored quote: trimmed, at most maxQuoteChars characters.
func quote(value string) string { return firstChars(strings.TrimSpace(value), maxQuoteChars) }

func firstChars(value string, limit int) string {
	count := 0
	for index := range value {
		if count == limit {
			return value[:index]
		}
		count++
	}
	return value
}
