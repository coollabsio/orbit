package mail

// The HTML view document: mail HTML sanitized on each view (no HTML is stored), wrapped in a full document with
// Orbit's base style sheet and nonce frame script (height, theme, quote folding), and the CSP header that goes
// with it (spec §6.5).
//
// The sanitizer (internal/sanitize, which follows ammonia) removes every element and attribute that is not on the allow
// list. It cannot filter whole style sheets, so the content of `<style>` elements and every `style` attribute go
// through filterCSS, a conservative filter of our own: it drops any rule or declaration that could load something
// (`url(`, `@import`, `@font-face`, …). The CSP header (`default-src 'none'`, `font-src 'none'`, a fixed `img-src`)
// blocks what might still get through.

import (
	"crypto/rand"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail/internal/sanitize"
)

// CidURL maps the content ID of a `cid:` image (without angle brackets) to the attachment URL, or false when the
// message has no such part.
type CidURL func(contentID string) (string, bool)

// ProxyURL maps a remote `http(s)` image URL to its signed image proxy URL.
type ProxyURL func(url string) string

// RenderOptions says how RenderDocument rewrites images.
type RenderOptions struct {
	CidURL CidURL
	// ProxyURL is nil until the reader clicks **Load images**: remote images are removed and counted.
	ProxyURL ProxyURL
	// Nonce goes only into the height script; use the same value in CspHeader. See NewNonce.
	Nonce string
}

// Rendered is a view document.
type Rendered struct {
	HTML string
	// BlockedRemoteImages counts the remote images removed because ProxyURL was nil (drives the **Load images**
	// bar).
	BlockedRemoteImages int
}

// maxCSSBytes is the longest style sheet text kept from one message; longer CSS is dropped entirely.
const maxCSSBytes = 256 * 1024

// maxCSSPasses is the number of filterCSS passes before it gives up and drops the CSS (each pass that changes the
// text shortens it).
const maxCSSPasses = 8

// dataImageTypes are the image types that may stay inline as `data:` URLs (the inline image types of the spec;
// no SVG).
var dataImageTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/avif"}

// cssForbidden is text that must not appear in CSS, checked lowercase and without whitespace. Each can load a
// resource or run code.
var cssForbidden = []string{
	"url(", "image(", "image-set(", "cross-fade(", "src(", "attr(", "expression(", "javascript:", "@import",
	"@font-face", "@namespace", "behavior", "-moz-binding", "binding:",
}

// NewNonce returns a fresh CSP nonce: 16 random bytes, base64url.
func NewNonce() string {
	var bytes [16]byte
	_, _ = rand.Read(bytes[:]) // crypto/rand.Read never fails
	return base64.RawURLEncoding.EncodeToString(bytes[:])
}

// RenderDocument sanitizes html and returns the full view document.
func RenderDocument(html string, opts RenderOptions) Rendered {
	blocked, coloured := 0, false
	body := bodyBuilder(opts, &blocked, &coloured).Clean(html)
	css := styleSheets(html)
	plain := supportsDark(html, css) || !(coloured || setsColours(css))
	return Rendered{HTML: document(css, body, opts.Nonce, plain, blocked), BlockedRemoteImages: blocked}
}

// RenderTextDocument is the view document for a message without an HTML part: text escaped in a `<pre>`. A
// trailing quote (the lines that start with `>`, with the "… wrote:" line before them) goes into a
// `.orbit-quote-text` block that the frame script folds. The text document is always plain: it follows the app
// theme.
func RenderTextDocument(text, nonce string) string {
	var body strings.Builder
	body.Grow(len(text) + 64)
	body.WriteString("<pre>")
	if start, ok := textQuoteStart(text); ok {
		pushEscaped(&body, strings.TrimRightFunc(text[:start], unicode.IsSpace))
		body.WriteString("<div class=\"orbit-quote-text\">")
		pushEscaped(&body, strings.TrimRightFunc(text[start:], unicode.IsSpace))
		body.WriteString("</div>")
	} else {
		pushEscaped(&body, text)
	}
	body.WriteString("</pre>")
	return document(textCSS, body.String(), nonce, true, 0)
}

// textQuoteStart is the byte offset where the trailing quote of a plain-text message starts, or false when the
// text does not end with `>` lines or nothing but the quote would stay visible.
func textQuoteStart(text string) (int, bool) {
	type line struct {
		offset int
		text   string
	}
	var lines []line
	for offset := 0; offset < len(text); {
		end := strings.IndexByte(text[offset:], '\n')
		if end < 0 {
			end = len(text)
		} else {
			end += offset + 1
		}
		lines = append(lines, line{offset, text[offset:end]})
		offset = end
	}
	blank := func(i int) bool { return strings.TrimSpace(lines[i].text) == "" }
	quoted := func(i int) bool {
		return strings.HasPrefix(strings.TrimLeftFunc(lines[i].text, unicode.IsSpace), ">")
	}
	end := len(lines)
	for end > 0 && blank(end-1) {
		end--
	}
	start := end
	for start > 0 && (quoted(start-1) || blank(start-1)) {
		start--
	}
	for start < end && blank(start) {
		start++
	}
	if start == end {
		return 0, false
	}
	// "On …, Ann wrote:" in any language: a short line that ends with a colon, blank lines between allowed
	intro := start
	for intro > 0 && blank(intro-1) {
		intro--
	}
	fold := start
	if intro > 0 {
		text := strings.TrimSpace(lines[intro-1].text)
		if strings.HasSuffix(text, ":") && utf8.RuneCountInString(text) < 200 {
			fold = intro - 1
		}
	}
	for i := range fold {
		if !blank(i) {
			return lines[fold].offset, true
		}
	}
	return 0, false
}

func pushEscaped(out *strings.Builder, text string) {
	start := 0
	for i := 0; i < len(text); i++ {
		var replacement string
		switch text[i] {
		case '&':
			replacement = "&amp;"
		case '<':
			replacement = "&lt;"
		case '>':
			replacement = "&gt;"
		default:
			continue
		}
		out.WriteString(text[start:i])
		out.WriteString(replacement)
		start = i + 1
	}
	out.WriteString(text[start:])
}

// cssPieces splits at `{`, `}` and `;`, keeping empty pieces (a split at any of the characters).
func cssPieces(css string) []string {
	var pieces []string
	start := 0
	for i := 0; i < len(css); i++ {
		if css[i] == '{' || css[i] == '}' || css[i] == ';' {
			pieces = append(pieces, css[start:i])
			start = i + 1
		}
	}
	return append(pieces, css[start:])
}

// setsColours: a document is plain (it follows the app theme) when the mail sets no text or background colour of
// its own, or when it says that it supports a dark colour scheme. Any other mail keeps the white page it was
// written for. Layout styles (margins, borders, fonts) do not count: Gmail and Apple Mail put them in almost every
// reply.
//
// css sets colours when one of its declarations sets colourProperties to a real colour. The check splits at `{`,
// `}` and `;`, so a selector or an `@media` prelude is a piece of its own and never matches a property.
func setsColours(css string) bool {
	for _, declaration := range cssPieces(css) {
		property, value, ok := strings.Cut(declaration, ":")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		for strings.HasSuffix(value, "!important") {
			value = strings.TrimSuffix(value, "!important")
		}
		value = strings.TrimSpace(value)
		if slices.Contains(colourProperties, asciiLower(strings.TrimSpace(property))) &&
			!slices.Contains(noColourValues, asciiLower(value)) {
			return true
		}
	}
	return false
}

// supportsDark: the mail says that it has a dark design: a `<meta name="color-scheme">` (or
// `supported-color-schemes`) with `dark`, a `color-scheme` declaration with `dark`, or a
// `prefers-color-scheme: dark` media query. A plain frame in the dark theme gets `color-scheme: dark`, so the
// mail's own dark rules apply.
func supportsDark(html, css string) bool {
	tags := strings.Split(asciiLower(html), "<meta")
	for _, tag := range tags[1:] {
		tag, _, _ = strings.Cut(tag, ">")
		if strings.Contains(tag, "color-scheme") && strings.Contains(tag, "dark") {
			return true
		}
	}
	compact := asciiLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, css))
	if strings.Contains(compact, "prefers-color-scheme:dark") {
		return true
	}
	for _, declaration := range cssPieces(compact) {
		if strings.HasPrefix(declaration, "color-scheme:") && strings.Contains(declaration, "dark") {
			return true
		}
	}
	return false
}

// colourProperties are the CSS properties that set a text or background colour.
var colourProperties = []string{"color", "background", "background-color", "background-image", "-webkit-text-fill-color"}

// noColourValues are the values of colourProperties that set no colour of their own.
var noColourValues = []string{"", "transparent", "none", "inherit", "initial", "unset", "currentcolor"}

// CspHeader returns the `Content-Security-Policy` of the view document. imgSources is a space-separated source list
// (the image proxy and attachment origins, may be empty); frameAncestors is the Orbit app origin that may frame it.
func CspHeader(nonce, imgSources, frameAncestors string) string {
	imgSrc := "data:"
	if sources := cspSources(imgSources); sources != "" {
		imgSrc = sources + " data:"
	}
	return "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox; default-src 'none'; " +
		"script-src 'nonce-" + cleanNonce(nonce) + "'; img-src " + imgSrc + "; style-src 'unsafe-inline'; " +
		"font-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors " + cspSources(frameAncestors)
}

// baseCSS is Orbit's base style sheet. It comes before the mail's own CSS and uses low-specificity selectors, so
// the mail's CSS wins. It has no `"`, nor has frameScript.
const baseCSS = "body{margin:0;padding:12px 16px;" +
	"font:14px/1.55 system-ui,-apple-system,'Segoe UI',Roboto,sans-serif;color:#1f2328;overflow-wrap:anywhere}" +
	"img{max-width:100%;height:auto}" +
	"blockquote{margin:8px 0;padding-left:12px;border-left:2px solid #d0d7de;color:#59636e}" +
	"pre{white-space:pre-wrap}a{color:#0969da}[hidden]{display:none!important}" +
	".orbit-fold{display:block;height:22px;margin:8px 0;padding:0 10px;border:1px solid #d0d7de;border-radius:999px;" +
	"background:#f6f8fa;color:#59636e;font:12px/1 system-ui,sans-serif;letter-spacing:1px;cursor:pointer}" +
	".orbit-fold:hover{background:#eaeef2}"

// darkCSS is the app's dark theme, only in plain documents (the frame script sets `data-theme`). The page colour
// is a gradient over an opaque base, so a see-through or bad `--orbit-bg` never lets a white backdrop show under
// the light text.
const darkCSS = "html[data-theme=dark]{background-color:#0a0a0a;" +
	"background-image:linear-gradient(var(--orbit-bg,#0a0a0a),var(--orbit-bg,#0a0a0a));color-scheme:dark}" +
	"html[data-theme=dark] body{color:#e4e4e7}" +
	"html[data-theme=dark] blockquote{border-left-color:#3f3f46;color:#a1a1aa}" +
	"html[data-theme=dark] a{color:#8ab4f8}" +
	"html[data-theme=dark] .orbit-fold{border-color:#3f3f46;background:#27272a;color:#a1a1aa}" +
	"html[data-theme=dark] .orbit-fold:hover{background:#3f3f46}"

// textCSS is the plain-text document's sheet: the same sans font as HTML mail, not monospace.
const textCSS = "pre{margin:0;font:inherit}"

// frameScript is the frame's one script, at the end of the body. It folds the quoted part of a reply behind a
// "•••" button (the first `.orbit-quote-intro`, `.gmail_quote`, `blockquote.orbit-quote` or `.orbit-quote-text`,
// else a trailing `blockquote` with its "… wrote:" line; never when nothing is visible before it), takes the app
// theme (`{orbitMailTheme, orbitMailBackground}` from the parent only, `dark` or `light` and a colour), and posts
// `{orbitMailHeight, orbitMailPlain, orbitMailBlocked, orbitMailTheme}` on every size change and after each theme
// message: `orbitMailBlocked` is the server's count from `data-orbit-blocked`, and the theme is the one it shows,
// so the app keeps a plain frame hidden until it is in the app theme (no white flash). The height is the
// content's (`documentElement.scrollHeight` never drops below the frame's own height), so the frame shrinks again
// when the quote folds. Its own `<script>` element (the body's last child) never counts as visible text.
const frameScript = `(()=>{const d=document,e=d.documentElement,b=d.body,p=e.hasAttribute('data-orbit-plain'),m=n=>n.nodeType==3?/\S/.test(n.data):n.nodeType==1&&n.nodeName!='SCRIPT'&&(/\S/.test(n.textContent)||n.matches('img')||!!n.querySelector('img')),z=n=>{while(n&&!m(n))n=n.previousSibling;return n};let s=b.querySelector('.orbit-quote-intro,.gmail_quote,blockquote.orbit-quote,.orbit-quote-text'),c=b,k;if(!s){while((k=z(c.lastChild))&&k.nodeName=='DIV')c=k;if(k&&k.nodeName=='BLOCKQUOTE'){s=k;const q=z(k.previousSibling),x=q?q.textContent.trim():'';if(x.length<200&&x.endsWith(':'))s=q}}if(s){let h=[],v=0;for(let a=s,o=s;a!=b;a=a.parentNode,o=a.nextSibling){for(let r=a.previousSibling;r;r=r.previousSibling)v|=m(r);for(;o;o=o.nextSibling)h.push(o)}if(v){h=h.flatMap(n=>{if(n.nodeType==1)return[n];if(!m(n))return[];const w=d.createElement('span');n.before(w);w.append(n);return[w]});const t=d.createElement('button'),f=x=>{t.setAttribute('aria-expanded',x);t.setAttribute('aria-label',(x?'Hide':'Show')+' quoted text');for(const n of h)n.hidden=!x};t.type='button';t.className='orbit-fold';t.textContent='\u2022\u2022\u2022';f(false);t.addEventListener('click',()=>f(t.getAttribute('aria-expanded')!='true'));h[0].before(t)}}const P=()=>parent.postMessage({orbitMailHeight:Math.max(e.offsetHeight,b.scrollHeight),orbitMailPlain:p,orbitMailBlocked:+(e.dataset.orbitBlocked||0),orbitMailTheme:e.dataset.theme||null},'*');addEventListener('message',ev=>{const g=ev.source==parent&&ev.data,t=g&&g.orbitMailTheme,c=g&&g.orbitMailBackground;if(t=='dark'||t=='light')e.dataset.theme=t;if(typeof c=='string'&&/^(#[0-9a-f]{3,8}|(rgba?|oklch|oklab|hsla?|lab|lch|color)\([0-9a-z.,%/ -]{1,80}\))$/i.test(c))e.style.setProperty('--orbit-bg',c);if(g)P()});const o=new ResizeObserver(P);o.observe(e);o.observe(b)})()`

// document builds the full view document. The script goes at the end of the body, after the sanitized mail,
// because it needs the mail's DOM to fold the quote. blocked (the remote images the view removed) goes into
// `data-orbit-blocked` on the `<html>` element, for the script to post.
func document(css, body, nonce string, plain bool, blocked int) string {
	var out strings.Builder
	out.Grow(len(body) + len(css) + len(baseCSS) + len(darkCSS) + len(frameScript) + 192)
	out.WriteString("<!DOCTYPE html><html")
	if plain {
		out.WriteString(" data-orbit-plain")
	}
	if blocked > 0 {
		out.WriteString(" data-orbit-blocked=\"" + strconv.Itoa(blocked) + "\"")
	}
	out.WriteString("><head><meta charset=\"utf-8\"><style>")
	out.WriteString(baseCSS)
	if plain {
		out.WriteString(darkCSS)
	}
	out.WriteString("</style>")
	if css != "" {
		out.WriteString("<style>")
		out.WriteString(css)
		out.WriteString("</style>")
	}
	out.WriteString("</head><body>")
	out.WriteString(body)
	out.WriteString("<script nonce=\"")
	out.WriteString(cleanNonce(nonce))
	out.WriteString("\">")
	out.WriteString(frameScript)
	out.WriteString("</script></body></html>")
	return out.String()
}

// cleanNonce keeps only base64 characters, so a nonce can neither leave its attribute nor add a CSP directive.
func cleanNonce(nonce string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || strings.ContainsRune("+/=-_", r) {
			return r
		}
		return -1
	}, nonce)
}

// cspSources removes characters that would end the directive or start another policy.
func cspSources(sources string) string {
	return strings.Join(strings.FieldsFunc(sources, func(r rune) bool {
		return r == ';' || r == ',' || isASCIIWhitespace(r) || unicode.IsControl(r)
	}), " ")
}

// ---------------------------------------------------------------- body

// bodyBuilder is the sanitizer for the mail body. coloured becomes true when the body sets a colour: a `bgcolor`
// or `color` attribute, or a `style` attribute that setsColours.
func bodyBuilder(opts RenderOptions, blocked *int, coloured *bool) *sanitize.Builder {
	builder := sanitize.Default().
		RmTags("area", "map").
		AddTags("font", "center")
	builder.CleanContentTags = sanitize.Set("script", "style", "title", "noscript")
	builder.GenericAttributes = sanitize.Set("lang", "title", "dir", "class", "style")
	builder.URLSchemes = sanitize.Set("http", "https", "mailto", "cid", "data")
	builder.
		AddTagAttributes("font", "color", "face", "size").
		AddTagAttributes("img", "border", "hspace", "vspace").
		AddTagAttributes("table", "width", "border", "cellpadding", "cellspacing", "bgcolor", "align").
		AddTagAttributes("tr", "bgcolor", "align", "valign").
		AddTagAttributes("td", "width", "height", "bgcolor", "align", "valign", "nowrap").
		AddTagAttributes("th", "width", "height", "bgcolor", "align", "valign", "nowrap").
		AddTagAttributes("div", "align").
		AddTagAttributes("p", "align").
		SetTagAttributeValue("a", "target", "_blank")
	builder.LinkRel = "noopener noreferrer"
	builder.AttributeFilter = func(element, attribute, value string) (string, bool) {
		switch {
		case attribute == "style":
			css := filterCSS(value)
			if setsColours(css) {
				*coloured = true
			}
			return css, css != ""
		case attribute == "bgcolor" || attribute == "color":
			*coloured = true
			return value, true
		case element == "img" && attribute == "src":
			return imageSrc(value, opts.CidURL, opts.ProxyURL, blocked)
		case attribute == "href":
			return value, isLink(value)
		}
		return value, true
	}
	return builder
}

func imageSrc(value string, cidURL CidURL, proxyURL ProxyURL, blocked *int) (string, bool) {
	value = strings.TrimSpace(value)
	lower := asciiLower(value)
	if len(value) >= 4 && strings.EqualFold(value[:4], "cid:") {
		return cidURL(percentDecode(value[4:]))
	}
	if data, ok := strings.CutPrefix(lower, "data:"); ok {
		mediaType := data
		if i := strings.IndexAny(data, ";,"); i >= 0 {
			mediaType = data[:i]
		}
		return value, slices.Contains(dataImageTypes, strings.TrimSpace(mediaType))
	}
	var remote string
	switch {
	case strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://"):
		remote = value
	case strings.HasPrefix(value, "//"):
		remote = "https:" + value
	default:
		return "", false
	}
	if proxyURL == nil {
		*blocked++
		return "", false
	}
	return proxyURL(remote), true
}

func isLink(value string) bool {
	lower := asciiLower(strings.TrimSpace(value))
	return strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "mailto:")
}

// percentDecode decodes a `cid:` URL, which holds the URL-encoded content ID (RFC 2392). Like
// `u8::from_str_radix`, it takes `%+f` as 0x0f, and invalid UTF-8 becomes U+FFFD as in `String::from_utf8_lossy`.
func percentDecode(value string) string {
	out := make([]byte, 0, len(value))
	for i := 0; i < len(value); i++ {
		if value[i] == '%' && i+2 < len(value) {
			if b, ok := hexByte(value[i+1], value[i+2]); ok {
				out = append(out, b)
				i += 2
				continue
			}
		}
		out = append(out, value[i])
	}
	return lossyUTF8(out)
}

func hexByte(a, b byte) (byte, bool) {
	low, ok := hexDigit(b)
	if !ok {
		return 0, false
	}
	if a == '+' {
		return low, true
	}
	high, ok := hexDigit(a)
	return high<<4 | low, ok
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// lossyUTF8 is a lossy UTF-8 conversion: each maximal invalid subsequence becomes one U+FFFD.
func lossyUTF8(bytes []byte) string {
	if utf8.Valid(bytes) {
		return string(bytes)
	}
	var out strings.Builder
	for i := 0; i < len(bytes); {
		r, size := utf8.DecodeRune(bytes[i:])
		if r != utf8.RuneError || size > 1 {
			out.WriteRune(r)
			i += size
			continue
		}
		out.WriteRune(utf8.RuneError)
		i += invalidPrefix(bytes[i:])
	}
	return out.String()
}

// invalidPrefix is the length of the maximal subpart of an ill-formed UTF-8 sequence at the start of b (at least 1).
func invalidPrefix(b []byte) int {
	lead := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xBF)
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		need = 1
	case lead == 0xE0:
		need, lo = 2, 0xA0
	case lead >= 0xE1 && lead <= 0xEC, lead == 0xEE, lead == 0xEF:
		need = 2
	case lead == 0xED:
		need, hi = 2, 0x9F
	case lead == 0xF0:
		need, lo = 3, 0x90
	case lead >= 0xF1 && lead <= 0xF3:
		need = 3
	case lead == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1
	}
	n := 1
	for n <= need && n < len(b) {
		if b[n] < lo || b[n] > hi {
			break
		}
		lo, hi = 0x80, 0xBF
		n++
	}
	return n
}

// ---------------------------------------------------------------- style sheets

// styleSheets returns the filtered content of every `<style>` element, in order. A second sanitizer pass that
// allows only `style` (raw text, no attributes) finds them the way a browser parses them; all other text comes
// out escaped, so the only `<style>` and `</style>` in its output are the elements' own tags.
func styleSheets(html string) string {
	builder := sanitize.Empty().AddTags("style")
	builder.CleanContentTags = sanitize.Set("script", "title", "noscript")
	builder.TagAttributes = map[string]map[string]bool{}
	builder.GenericAttributes = map[string]bool{}
	builder.LinkRel = ""
	extracted := builder.Clean(html)
	var css strings.Builder
	rest := extracted
	for {
		start := strings.Index(rest, "<style>")
		if start < 0 {
			break
		}
		rest = rest[start+len("<style>"):]
		end := strings.Index(rest, "</style>")
		if end < 0 {
			end = len(rest)
		}
		css.WriteString(rest[:end])
		css.WriteByte('\n')
		rest = rest[end:]
	}
	if css.Len() > maxCSSBytes {
		return ""
	}
	return filterCSS(strings.TrimRightFunc(css.String(), unicode.IsSpace))
}

// filterCSS returns css without escapes, comments and `<`, and without any rule or declaration that contains a
// cssForbidden text. It runs until the text no longer changes, so the result is checked as the browser reads it
// (removing a comment or an escape can form new text such as `url(`).
func filterCSS(css string) string {
	if len(css) > maxCSSBytes {
		return ""
	}
	current := css
	for range maxCSSPasses {
		next := dropForbidden(stripComments(unescapeCSS(current)))
		if next == current {
			return next
		}
		current = next
	}
	return ""
}

// unescapeCSS decodes CSS escapes (CSS Syntax §4.3.7) and removes `<` and control characters, so the result has
// no `\`.
func unescapeCSS(css string) string {
	chars := []rune(css)
	var out strings.Builder
	out.Grow(len(css))
	keep := func(c rune) {
		if c != '<' && c != '\\' && (!unicode.IsControl(c) || c == '\t' || c == '\n' || c == '\r' || c == '\f') {
			out.WriteRune(c)
		}
	}
	for i := 0; i < len(chars); i++ {
		c := chars[i]
		if c != '\\' {
			keep(c)
			continue
		}
		if i+1 >= len(chars) {
			continue
		}
		next := chars[i+1]
		switch {
		case next == '\n' || next == '\r' || next == '\f':
			i++
		case next < utf8.RuneSelf && isHex(byte(next)):
			code := 0
			j := i + 1
			for ; j < len(chars) && j < i+7 && chars[j] < utf8.RuneSelf && isHex(byte(chars[j])); j++ {
				d, _ := hexDigit(byte(chars[j]))
				code = code*16 + int(d)
			}
			if j < len(chars) && (chars[j] == ' ' || chars[j] == '\t' || chars[j] == '\n' || chars[j] == '\r' || chars[j] == '\f') {
				j++
			}
			i = j - 1
			if code == 0 || code > unicode.MaxRune || code >= 0xD800 && code <= 0xDFFF {
				keep(unicode.ReplacementChar)
			} else {
				keep(rune(code))
			}
		default:
			keep(next)
			i++
		}
	}
	return out.String()
}

func isHex(c byte) bool {
	_, ok := hexDigit(c)
	return ok
}

// stripComments removes `/* … */` comments; an unclosed comment runs to the end.
func stripComments(css string) string {
	var out strings.Builder
	rest := css
	for {
		start := strings.Index(rest, "/*")
		if start < 0 {
			break
		}
		out.WriteString(rest[:start])
		end := strings.Index(rest[start+2:], "*/")
		if end < 0 {
			rest = ""
		} else {
			rest = rest[start+2+end+2:]
		}
	}
	out.WriteString(rest)
	return out.String()
}

// dropForbidden splits the CSS at `{`, `}` and `;` and drops every piece that contains a forbidden text; a
// forbidden rule prelude (`@font-face {`) drops its whole block. The forbidden texts contain none of the split
// characters, so none can span two pieces.
func dropForbidden(css string) string {
	var out strings.Builder
	out.Grow(len(css))
	depth := 0
	skipToDepth := -1
	segmentStart := 0
	for i := 0; i < len(css); i++ {
		c := css[i]
		if c != '{' && c != '}' && c != ';' {
			continue
		}
		segment := css[segmentStart:i]
		segmentStart = i + 1
		if skipToDepth >= 0 {
			switch c {
			case '{':
				depth++
			case '}':
				if depth > 0 {
					depth--
				}
				if depth == skipToDepth {
					skipToDepth = -1
				}
			}
			continue
		}
		allowed := !isForbidden(segment)
		switch {
		case c == '{' && allowed:
			out.WriteString(segment)
			out.WriteByte('{')
			depth++
		case c == '{':
			skipToDepth = depth
			depth++
		case c == '}':
			if allowed {
				out.WriteString(segment)
			}
			if depth > 0 {
				out.WriteByte('}')
				depth--
			}
		default:
			if allowed {
				out.WriteString(segment)
				out.WriteByte(';')
			}
		}
	}
	if segment := css[segmentStart:]; skipToDepth < 0 && !isForbidden(segment) {
		out.WriteString(segment)
	}
	// Close the blocks that are still open in the output (a skipped block was never written).
	open := depth
	if skipToDepth >= 0 {
		open = skipToDepth
	}
	out.WriteString(strings.Repeat("}", open))
	return out.String()
}

func isForbidden(segment string) bool {
	normalized := asciiLower(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, segment))
	for _, needle := range cssForbidden {
		if strings.Contains(normalized, needle) {
			return true
		}
	}
	return false
}

// asciiLower lower-cases ASCII: only A-Z change.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// isASCIIWhitespace is ASCII white space (no vertical tab).
func isASCIIWhitespace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r'
}
