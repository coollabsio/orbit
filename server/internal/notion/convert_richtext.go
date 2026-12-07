package notion

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/linkpreview"
)

// Notion rich text → BlockNote inline content (`text` and `link` items).

// blockNoteColors are BlockNote's default color names; Notion uses the same palette.
var blockNoteColors = []string{"gray", "brown", "red", "orange", "yellow", "green", "blue", "purple", "pink"}

var notionHosts = []string{"notion.so", "www.notion.so", "app.notion.com", "notion.com", "www.notion.com"}

// splitColor splits a Notion color (red, red_background, default) into BlockNote (textColor, backgroundColor);
// "" is none. Unknown colors map to neither.
func splitColor(color string) (textColor, background string) {
	name, isBackground := strings.CutSuffix(color, "_background")
	for _, known := range blockNoteColors {
		if known == name {
			if isBackground {
				return "", name
			}
			return name, ""
		}
	}
	return "", ""
}

// styledText is a styled BlockNote text item.
func styledText(value string, styles map[string]any) map[string]any {
	return map[string]any{"type": "text", "text": value, "styles": styles}
}

// plain is an unstyled BlockNote text item.
func plain(value string) map[string]any {
	return styledText(value, map[string]any{})
}

// link is a BlockNote link item wrapping styled text items.
func link(href string, content []any) map[string]any {
	return map[string]any{"type": "link", "href": href, "content": content}
}

// richTextToInline converts a Notion rich text array to BlockNote inline content. Empty text runs are dropped and
// adjacent runs of the same link are merged into one link item.
func richTextToInline(items []any, ctx *ConvertContext) []any {
	out := []any{}
	for _, item := range items {
		if mention, ok := memberMention(item, ctx); ok {
			out = append(out, mention)
			continue
		}
		content, href, linked, ok := convertRichTextItem(item, ctx)
		if !ok {
			continue
		}
		if !linked {
			out = append(out, content)
			continue
		}
		if len(out) > 0 {
			if last, ok := out[len(out)-1].(map[string]any); ok && last["type"] == "link" && last["href"] == href {
				if existing, ok := last["content"].([]any); ok {
					last["content"] = append(existing, content)
					continue
				}
			}
		}
		out = append(out, link(href, []any{content}))
	}
	return out
}

// memberMention turns a Notion user mention whose email belongs to an Orbit member into an Orbit `mention`.
func memberMention(item any, ctx *ConvertContext) (map[string]any, bool) {
	if kind, _ := StrAt(item, "type"); kind != "mention" {
		return nil, false
	}
	if kind, _ := StrAt(item, "mention", "type"); kind != "user" {
		return nil, false
	}
	email, ok := StrAt(item, "mention", "user", "person", "email")
	if !ok {
		return nil, false
	}
	member, ok := ctx.resolver.MemberByEmail(strings.ToLower(strings.TrimSpace(email)))
	if !ok {
		return nil, false
	}
	return map[string]any{"type": "mention", "props": map[string]any{"userId": member.UserID, "name": member.Name}}, true
}

// convertRichTextItem turns one rich text item into a styled text item and its link target (linked false: none).
// ok is false for an empty run.
func convertRichTextItem(item any, ctx *ConvertContext) (content map[string]any, href string, linked, ok bool) {
	annotations, _ := jsonField(item, "annotations")
	styles := richTextStyles(annotations)
	plainText, _ := StrAt(item, "plain_text")
	kind, _ := StrAt(item, "type")
	var value string
	switch kind {
	case "text":
		value = plainText
		if content, ok := StrAt(item, "text", "content"); ok {
			value = content
		}
		raw, ok := StrAt(item, "text", "link", "url")
		if !ok {
			raw, ok = StrAt(item, "href")
		}
		if ok {
			href, linked = resolveHref(raw, ctx)
		}
	case "equation":
		styles["code"] = true
		value = plainText
		if expression, ok := StrAt(item, "equation", "expression"); ok {
			value = expression
		}
	case "mention":
		value, href, linked = mentionText(item, plainText, ctx)
	default:
		ctx.lossy("rich_text:" + kind)
		if raw, ok := StrAt(item, "href"); ok {
			href, linked = resolveHref(raw, ctx)
		}
		value = plainText
	}
	if value == "" {
		return nil, "", false, false
	}
	return styledText(value, styles), href, linked, true
}

// mentionText is a mention's label and link target.
func mentionText(item any, plainText string, ctx *ConvertContext) (label, href string, linked bool) {
	mention, _ := jsonField(item, "mention")
	kind, _ := StrAt(mention, "type")
	data, _ := jsonField(mention, kind)
	itemHref := func() (string, bool) { return StrAt(item, "href") }
	switch kind {
	case "page", "database", "data_source":
		raw, hasRaw := StrAt(data, "id")
		id, hasID := "", false
		if hasRaw {
			id, hasID = NormalizeID(raw)
		}
		label = plainText
		if label == "" || label == "Untitled" {
			if hasID {
				if title, ok := ctx.resolver.PageTitle(id); ok {
					label = title
				}
			}
		}
		if label == "" {
			label = "Untitled"
		}
		if hasID {
			fallback, hasFallback := itemHref()
			return label, ctx.pageHref(id, fallback, hasFallback), true
		}
		if raw, ok := itemHref(); ok {
			href, linked = resolveHref(raw, ctx)
		}
		return label, href, linked
	case "user":
		name, ok := StrAt(data, "name")
		if !ok {
			if userID, hasID := StrAt(data, "id"); hasID {
				name, ok = ctx.resolver.UserName(userID)
			}
		}
		switch {
		case ok:
			return "@" + name, "", false
		case strings.HasPrefix(plainText, "@"):
			return plainText, "", false
		case plainText == "":
			return "@Unknown user", "", false
		}
		return "@" + plainText, "", false
	case "date":
		if formatted, ok := formatDateValue(data); ok {
			return formatted, "", false
		}
		return plainText, "", false
	case "link_preview":
		url, ok := StrAt(data, "url")
		if !ok {
			url, ok = itemHref()
		}
		label = plainText
		if label == "" {
			label = url
		}
		if ok {
			href, linked = resolveHref(url, ctx)
		}
		return label, href, linked
	case "link_mention":
		url, ok := StrAt(data, "href")
		if !ok {
			url, ok = itemHref()
		}
		label = plainText
		if title, hasTitle := StrAt(data, "title"); hasTitle && title != "" {
			label = title
		}
		if ok {
			href, linked = resolveHref(url, ctx)
		}
		return label, href, linked
	case "custom_emoji":
		if name, ok := StrAt(data, "name"); ok {
			return ":" + name + ":", "", false
		}
		return plainText, "", false
	case "template_mention":
		return plainText, "", false
	}
	ctx.lossy("mention:" + kind)
	if raw, ok := itemHref(); ok {
		href, linked = resolveHref(raw, ctx)
	}
	return plainText, href, linked
}

func richTextStyles(annotations any) map[string]any {
	styles := map[string]any{}
	for _, pair := range [][2]string{
		{"bold", "bold"}, {"italic", "italic"}, {"underline", "underline"}, {"strikethrough", "strike"},
		{"code", "code"},
	} {
		if jsonTrue(annotations, pair[0]) {
			styles[pair[1]] = true
		}
	}
	if color, ok := StrAt(annotations, "color"); ok {
		textColor, background := splitColor(color)
		switch {
		case textColor != "":
			styles["textColor"] = textColor
		case background != "":
			styles["backgroundColor"] = background
		}
	}
	return styles
}

// resolveHref rewrites a link target: Notion page links become /docs/<orbit id> when the page is imported, else
// an absolute Notion URL; other links pass through when their scheme is http, https, mailto or tel. Anything else
// (e.g. javascript:) is dropped and reported.
func resolveHref(raw string, ctx *ConvertContext) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "#") {
		return "", false
	}
	if id, ok := notionPageID(raw); ok {
		fallback := raw
		if strings.HasPrefix(raw, "/") {
			fallback = "https://www.notion.so" + raw
		}
		return ctx.pageHref(id, fallback, true), true
	}
	if strings.HasPrefix(raw, "//") {
		ctx.lossy("unsafe_link")
		return "", false
	}
	if strings.HasPrefix(raw, "/") {
		return "https://www.notion.so" + raw, true
	}
	if parsed, ok := parseLinkURL(raw); ok {
		switch parsed.scheme {
		case "http", "https", "mailto", "tel":
			return raw, true
		}
	}
	ctx.lossy("unsafe_link")
	return "", false
}

// notionPageID is the Notion page id a link points to (/<id>, /Title-<id>, notion.so/..., ?p=<id>).
func notionPageID(raw string) (string, bool) {
	var parts linkpreview.WebURLParts
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		parsed, ok := linkpreview.ParseWebURLParts("https://www.notion.so" + raw)
		if !ok {
			return "", false
		}
		parts = parsed
	} else {
		parsed, ok := parseLinkURL(raw)
		if !ok || !parsed.hasHost {
			return "", false
		}
		host := strings.ToLower(parsed.Host)
		known := strings.HasSuffix(host, ".notion.site")
		for _, notionHost := range notionHosts {
			known = known || host == notionHost
		}
		if !known {
			return "", false
		}
		parts = parsed.WebURLParts
	}
	if value, ok := firstQueryPair(parts.Query, "p"); ok {
		if id, ok := NormalizeID(value); ok {
			return id, true
		}
	}
	if parts.Segments == nil {
		return "", false
	}
	segment := ""
	for i := len(parts.Segments) - 1; i >= 0; i-- {
		if parts.Segments[i] != "" {
			segment = parts.Segments[i]
			break
		}
	}
	if segment == "" {
		return "", false
	}
	if id, ok := NormalizeID(segment); ok {
		return id, true
	}
	if len(segment) < 32 {
		return "", false
	}
	return NormalizeID(segment[len(segment)-32:])
}

// linkURL is what the converter reads of url::Url::parse.
type linkURL struct {
	scheme  string
	hasHost bool
	linkpreview.WebURLParts
}

// parseLinkURL is url::Url::parse (no base) as far as the converter reads it. http(s) (and ws, wss and ftp, which
// parse their host the same way) use the linkpreview URL parser; other schemes are read approximately: the
// authority after `//` (forbidden host characters and a non-numeric port fail), the path and the query.
func parseLinkURL(raw string) (linkURL, bool) {
	input := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' }))
	scheme, rest, ok := splitURLScheme(input)
	if !ok {
		return linkURL{}, false
	}
	web := ""
	switch scheme {
	case "http", "https":
		web = input
	case "ws", "ftp":
		web = "http:" + rest
	case "wss":
		web = "https:" + rest
	}
	if web != "" {
		parts, ok := linkpreview.ParseWebURLParts(web)
		return linkURL{scheme: scheme, hasHost: true, WebURLParts: parts}, ok
	}
	out := linkURL{scheme: scheme}
	path := rest
	if authority, ok := strings.CutPrefix(rest, "//"); ok {
		end := strings.IndexAny(authority, "/?#")
		if end < 0 {
			end = len(authority)
		}
		authority, path = authority[:end], authority[end:]
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			authority = authority[at+1:]
		}
		host, port := authority, ""
		if strings.HasPrefix(authority, "[") {
			end := strings.IndexByte(authority, ']')
			if end < 0 {
				return linkURL{}, false
			}
			host, port = authority[:end+1], authority[end+1:]
			if port != "" && !strings.HasPrefix(port, ":") {
				return linkURL{}, false
			}
			port = strings.TrimPrefix(port, ":")
		} else {
			if colon := strings.IndexByte(authority, ':'); colon >= 0 {
				host, port = authority[:colon], authority[colon+1:]
			}
			// The forbidden host code points that can still be in the host here.
			if strings.ContainsAny(host, "\x00 <>[\\]^|") {
				return linkURL{}, false
			}
		}
		if port != "" {
			if _, err := strconv.ParseUint(port, 10, 16); err != nil {
				return linkURL{}, false
			}
		}
		out.hasHost, out.Host = true, host
	}
	if hash := strings.IndexByte(path, '#'); hash >= 0 {
		path = path[:hash]
	}
	if question := strings.IndexByte(path, '?'); question >= 0 {
		query := path[question+1:]
		out.Query, path = &query, path[:question]
	}
	if strings.HasPrefix(path, "/") {
		out.Segments = strings.Split(path[1:], "/")
	}
	return out, true
}

// splitURLScheme is the scheme state: an ASCII letter, then letters, digits, +, - and ., up to ':'; lower-cased.
func splitURLScheme(input string) (string, string, bool) {
	for i := 0; i < len(input); i++ {
		c := input[i]
		alpha := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		switch {
		case c == ':' && i > 0:
			return strings.ToLower(input[:i]), input[i+1:], true
		case alpha, i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return "", "", false
		}
	}
	return "", "", false
}

// firstQueryPair is query_pairs().find(key): the value of the first pair named key (form-urlencoded).
func firstQueryPair(query *string, key string) (string, bool) {
	if query == nil {
		return "", false
	}
	decode := func(text string) string { return percentDecode(strings.ReplaceAll(text, "+", " ")) }
	for _, pair := range strings.Split(*query, "&") {
		if pair == "" {
			continue
		}
		name, value, _ := strings.Cut(pair, "=")
		if decode(name) == key {
			return decode(value), true
		}
	}
	return "", false
}

// formatDateValue formats a Notion date object: start, start → end, plus " (time zone)" when set.
func formatDateValue(date any) (string, bool) {
	start, ok := StrAt(date, "start")
	if !ok {
		return "", false
	}
	out := formatTimestamp(start)
	if end, ok := StrAt(date, "end"); ok {
		out += " → " + formatTimestamp(end)
	}
	if zone, ok := StrAt(date, "time_zone"); ok {
		out += " (" + zone + ")"
	}
	return out, true
}

// formatTimestamp: 2026-09-01 stays; 2026-09-01T09:00:00.000Z → 2026-09-01 09:00 UTC;
// 2026-09-15T09:00:00-07:00 → 2026-09-15 09:00 UTC-07:00.
func formatTimestamp(raw string) string {
	date, clockAndZone, ok := strings.Cut(raw, "T")
	if !ok {
		return raw
	}
	clock := []rune(clockAndZone)
	if len(clock) > 5 {
		clock = clock[:5]
	}
	zone := ""
	if strings.HasSuffix(clockAndZone, "Z") {
		zone = " UTC"
	} else if position := strings.LastIndexAny(clockAndZone, "+-"); position >= 0 {
		zone = " UTC" + clockAndZone[position:]
	}
	return date + " " + string(clock) + zone
}

// ---- JSON value accessors the converter uses ----

// jsonField is Value::get(key): false when value is not an object or has no such key.
func jsonField(value any, key string) (any, bool) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	field, ok := object[key]
	return field, ok
}

// jsonTrue is value.get(key).and_then(Value::as_bool) == Some(true).
func jsonTrue(value any, key string) bool {
	field, _ := jsonField(value, key)
	flag, _ := field.(bool)
	return flag
}

// jsonArray is value.get(key).and_then(Value::as_array).
func jsonArray(value any, key string) ([]any, bool) {
	field, _ := jsonField(value, key)
	items, ok := field.([]any)
	return items, ok
}

// jsonU64 is Value::as_u64: a non-negative integer that fits u64.
func jsonU64(value any) (uint64, bool) {
	number, ok := value.(json.Number)
	if !ok || strings.ContainsAny(string(number), ".eE") {
		return 0, false
	}
	parsed, err := strconv.ParseUint(string(number), 10, 64)
	return parsed, err == nil
}
