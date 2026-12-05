package mail

// The behavior tests of the HTML view document and the filterCSS unit tests.

import (
	"fmt"
	"strings"
	"testing"
)

const viewNonce = "r4nd0mN0nce"

func viewOptions(proxy bool) RenderOptions {
	opts := RenderOptions{
		CidURL: func(cid string) (string, bool) {
			if cid == "logo@example.com" {
				return "https://orbit.test/att/1?inline=1", true
			}
			return "", false
		},
		Nonce: viewNonce,
	}
	if proxy {
		opts.ProxyURL = func(url string) string { return fmt.Sprintf("https://orbit.test/image?u=%d&sig=s", len(url)) }
	}
	return opts
}

func renderMail(html string) Rendered {
	return RenderDocument(html, viewOptions(false))
}

// mailPart is the document without Orbit's own parts (the base style sheet and the frame script), so assertions see
// only what came from the mail.
func mailPart(t *testing.T, html string) string {
	t.Helper()
	rendered := renderMail(html).HTML
	script := frameScriptOf(t, rendered)
	base := baseStyleOf(t, rendered)
	return strings.Replace(strings.ReplaceAll(rendered, script, ""), base, "", 1)
}

// frameScriptOf returns Orbit's frame script element: exactly one, with the nonce, at the end of the body.
func frameScriptOf(t *testing.T, document string) string {
	t.Helper()
	open := "<script nonce=\"" + viewNonce + "\">"
	if n := strings.Count(document, open); n != 1 {
		t.Fatalf("%d frame scripts in %s", n, document)
	}
	start := strings.Index(document, open)
	end := start + strings.Index(document[start:], "</script>") + len("</script>")
	if document[end:] != "</body></html>" {
		t.Fatalf("the frame script does not end the body: %s", document)
	}
	return document[start:end]
}

// baseStyleOf returns Orbit's base style sheet: the first `<style>` element, right after the charset.
func baseStyleOf(t *testing.T, document string) string {
	t.Helper()
	start := strings.Index(document, "<style>")
	if !strings.HasSuffix(document[:start], "<head><meta charset=\"utf-8\">") {
		t.Fatalf("the base style sheet does not follow the charset: %s", document)
	}
	end := start + strings.Index(document[start:], "</style>") + len("</style>")
	return document[start:end]
}

// textBody returns the `<pre>` of a text document.
func textBody(text string) string {
	out := RenderTextDocument(text, viewNonce)
	start := strings.Index(out, "<body>") + len("<body>")
	end := strings.Index(out, "<script nonce=")
	return out[start:end]
}

func assertAbsent(t *testing.T, html string, needles ...string) {
	t.Helper()
	out := mailPart(t, html)
	lower := asciiLower(out)
	for _, needle := range needles {
		if strings.Contains(lower, asciiLower(needle)) {
			t.Errorf("%q survived in %s", needle, out)
		}
	}
}

func assertContains(t *testing.T, out string, needles ...string) {
	t.Helper()
	for _, needle := range needles {
		if !strings.Contains(out, needle) {
			t.Errorf("%q missing in %s", needle, out)
		}
	}
}

// ---------------------------------------------------------------- document

func TestDocumentHasTheFrameScriptWithTheNonce(t *testing.T) {
	rendered := renderMail("<p>Hello</p>")
	if !strings.HasPrefix(rendered.HTML, "<!DOCTYPE html>") {
		t.Fatal(rendered.HTML)
	}
	assertContains(t, rendered.HTML, "<body><p>Hello</p><script nonce=\"r4nd0mN0nce\">")
	script := frameScriptOf(t, rendered.HTML)
	assertContains(t, script,
		"orbitMailHeight:",
		"orbitMailPlain:p",
		"ev.source==parent",
		"orbitMailTheme",
		"t=='dark'||t=='light'",
		"e.dataset.theme=t",
		"'.orbit-quote-intro,.gmail_quote,blockquote.orbit-quote,.orbit-quote-text'",
		"createElement('button')",
		"t.type='button'",
		"'aria-expanded'",
		"' quoted text'",
		"addEventListener('click'",
		"new ResizeObserver(",
		"orbitMailBlocked:+(e.dataset.orbitBlocked||0)",
		// its own script element is not visible text (else a trailing blockquote never folds)
		"n.nodeName!='SCRIPT'",
		"orbitMailTheme:e.dataset.theme||null",
		"if(g)P()",
	)
	// one element: no quote can end an attribute, no handler attribute, no network load
	inner := script[strings.IndexByte(script, '>')+1 : len(script)-len("</script>")]
	for _, needle := range []string{"\"", "</", "<!--", "onclick", "fetch(", ".src", "src=", "import"} {
		if strings.Contains(inner, needle) {
			t.Errorf("%q in %s", needle, inner)
		}
	}
	if rendered.BlockedRemoteImages != 0 {
		t.Errorf("%d blocked images", rendered.BlockedRemoteImages)
	}
}

func TestBaseStyleSheetComesBeforeTheMailCSS(t *testing.T) {
	out := renderMail("<style>body{color:red;font-family:Georgia}</style><p>x</p>").HTML
	base := baseStyleOf(t, out)
	assertContains(t, base,
		"body{margin:0;padding:12px 16px;font:14px/1.55 system-ui,-apple-system,'Segoe UI',Roboto,sans-serif;",
		"overflow-wrap:anywhere",
		"img{max-width:100%;height:auto}",
		"blockquote{margin:8px 0;padding-left:12px;border-left:2px solid",
		"pre{white-space:pre-wrap}",
		"a{color:",
		"[hidden]{display:none!important}",
		".orbit-fold{display:block;height:22px;",
		"border-radius:999px",
	)
	baseAt := strings.Index(out, base)
	mailAt := strings.Index(out, "<style>body{color:red;font-family:Georgia}</style>")
	if baseAt < 0 || mailAt < 0 || !(baseAt < mailAt && mailAt < strings.Index(out, "</head>")) {
		t.Error(out)
	}
}

func TestMailWithoutColoursIsPlainAndFollowsTheTheme(t *testing.T) {
	for _, html := range []string{
		"<p>Hello <b>there</b></p><blockquote>quote</blockquote>",
		"<div class=\"x\"><font face=\"Arial\">Hi</font></div>",
		// the only CSS is dropped by the filter
		"<style>@import url(https://evil.test/a.css);</style><p>x</p>",
		// layout and font styles set no colour (a Gmail reply)
		"<style>p{margin:0}</style><p>x</p>",
		"<p style=\"padding:4px\">x</p>",
		"<div dir=\"ltr\" style=\"font-family:monospace\">it is working</div><div class=\"gmail_quote\">" +
			"<blockquote class=\"gmail_quote\" style=\"margin:0px 0px 0px 0.8ex;border-left:1px solid rgb(204,204,204);" +
			"padding-left:1ex\">asdfg</blockquote></div>",
		"<p style=\"background-color:transparent;color:inherit !important\">x</p>",
		// colours, but the mail has a dark design
		"<meta name=\"color-scheme\" content=\"light dark\"><p style=\"color:#333\">x</p>",
		"<meta name=\"supported-color-schemes\" content=\"light dark\"><table bgcolor=\"#fff\"><tr><td>x</td></tr></table>",
		"<style>:root{color-scheme:light dark}p{color:#333}</style><p>x</p>",
		"<style>p{color:#333}@media (prefers-color-scheme: dark){p{color:#eee}}</style><p>x</p>",
	} {
		out := renderMail(html).HTML
		if !strings.HasPrefix(out, "<!DOCTYPE html><html data-orbit-plain><head>") {
			t.Errorf("%s: %s", html, out)
			continue
		}
		assertContains(t, baseStyleOf(t, out),
			"html[data-theme=dark] body{color:",
			"html[data-theme=dark]{background-color:#0a0a0a;background-image:linear-gradient(var(--orbit-bg,#0a0a0a),"+
				"var(--orbit-bg,#0a0a0a));color-scheme:dark}",
		)
	}
	for _, html := range []string{
		"<style>p{color:#333}</style><p>x</p>",
		"<style>a:hover{text-decoration:none}.box{ BACKGROUND : #fff }</style><p>x</p>",
		"<p style=\"color:#333\">x</p>",
		"<p style=\"margin:0;background:linear-gradient(#fff,#eee)\">x</p>",
		"<table bgcolor=\"#ffffff\"><tr><td>x</td></tr></table>",
		"<font color=\"#333\">x</font>",
		// a light-only colour scheme is no dark design
		"<meta name=\"color-scheme\" content=\"light\"><p style=\"color:#333\">x</p>",
		// the words only in the text
		"<p style=\"color:#333\">color-scheme: dark</p>",
	} {
		out := renderMail(html).HTML
		if !strings.HasPrefix(out, "<!DOCTYPE html><html><head>") {
			t.Errorf("%s: %s", html, out)
			continue
		}
		// no dark colours for mail that brings its own
		if strings.Contains(baseStyleOf(t, out), "data-theme") {
			t.Errorf("%s: %s", html, out)
		}
	}
}

func TestTextDocumentIsPlainWithTheSansFont(t *testing.T) {
	out := RenderTextDocument("Hello", viewNonce)
	if !strings.HasPrefix(out, "<!DOCTYPE html><html data-orbit-plain><head>") {
		t.Fatal(out)
	}
	assertContains(t, baseStyleOf(t, out), "html[data-theme=dark]")
	assertContains(t, out, "</style><style>pre{margin:0;font:inherit}</style></head>")
	if strings.Contains(out, "monospace") {
		t.Error(out)
	}
	if got := textBody("Hello"); got != "<pre>Hello</pre>" {
		t.Error(got)
	}
}

func TestTextDocumentFoldsTheTrailingQuote(t *testing.T) {
	long := strings.Repeat("x", 199) + ":"
	for _, c := range []struct{ text, want string }{
		{
			"Thanks!\n\nOn Mon, Ann <ann@x.test> wrote:\n> hi <b>\n>\n> & bye\n\n",
			"<pre>Thanks!<div class=\"orbit-quote-text\">On Mon, Ann &lt;ann@x.test&gt; wrote:\n" +
				"&gt; hi &lt;b&gt;\n&gt;\n&gt; &amp; bye</div></pre>",
		},
		// any language, a blank line between the intro and the quote
		{
			"Merci\nLe lun., Ann a écrit :\n\n> salut\n",
			"<pre>Merci<div class=\"orbit-quote-text\">Le lun., Ann a écrit :\n\n&gt; salut</div></pre>",
		},
		// no intro line: only the `>` lines fold
		{"Yes.\n  > a\n> b", "<pre>Yes.<div class=\"orbit-quote-text\">  &gt; a\n&gt; b</div></pre>"},
		// a line of 200 characters is not an intro
		{"Hi\n" + long + "\n> a", "<pre>Hi\n" + long + "<div class=\"orbit-quote-text\">&gt; a</div></pre>"},
	} {
		if got := textBody(c.text); got != c.want {
			t.Errorf("%q\n got: %q\nwant: %q", c.text, got, c.want)
		}
	}
}

func TestTextDocumentDoesNotFoldWithoutATrailingQuoteOrOtherText(t *testing.T) {
	for _, text := range []string{
		"> a\n> b",
		"\n  \nOn Mon, Ann wrote:\n> a\n",
		"> quoted\nmy answer below the quote",
		"no quote at all:",
		"",
	} {
		if body := textBody(text); strings.Contains(body, "orbit-quote-text") {
			t.Errorf("%q: %s", text, body)
		}
	}
}

func TestTextDocumentQuoteCannotBreakOutOfTheFold(t *testing.T) {
	got := textBody("hi\n> </div></pre><script>alert(1)</script>\n> <div class=\"orbit-quote-text\">")
	want := "<pre>hi<div class=\"orbit-quote-text\">&gt; &lt;/div&gt;&lt;/pre&gt;&lt;script&gt;alert(1)&lt;/script&gt;\n" +
		"&gt; &lt;div class=\"orbit-quote-text\"&gt;</div></pre>"
	if got != want {
		t.Errorf("\n got: %q\nwant: %q", got, want)
	}
}

func TestMailCannotAddAScriptWithTheNonce(t *testing.T) {
	html := "<script nonce=\"" + viewNonce + "\">alert(1)</script><p nonce=\"" + viewNonce + "\">x</p>" +
		"<scr<script>ipt>alert(2)</script><noscript><script nonce=\"" + viewNonce + "\">alert(3)</script></noscript>"
	out := renderMail(html).HTML
	if strings.Count(out, "<script") != 1 || strings.Count(out, "nonce") != 1 {
		t.Error(out)
	}
	if strings.Contains(out, "alert(1)") || strings.Contains(out, "alert(3)") {
		t.Error(out)
	}
}

func TestABadNonceCannotBreakOutOfTheAttribute(t *testing.T) {
	opts := viewOptions(false)
	opts.Nonce = "abc\"><img src=x onerror=alert(1)>"
	out := RenderDocument("<p>x</p>", opts).HTML
	assertContains(t, out, "<script nonce=\"abcimgsrc=xonerror=alert1\">")
	if strings.Contains(out, "<img") {
		t.Error(out)
	}
	// the charset and the nonce attribute; the base style sheet and the script have none
	if n := strings.Count(out, "\""); n != 4 {
		t.Errorf("%d quotes in %s", n, out)
	}
}

func TestTextDocumentEscapesTheBody(t *testing.T) {
	out := RenderTextDocument("a <b>bold</b> & <script>alert(1)</script>", viewNonce)
	assertContains(t, out, "<pre>a &lt;b&gt;bold&lt;/b&gt; &amp; &lt;script&gt;alert(1)&lt;/script&gt;</pre>")
	frameScriptOf(t, out)
	if n := strings.Count(out, "<script"); n != 1 {
		t.Errorf("%d scripts in %s", n, out)
	}
}

// ---------------------------------------------------------------- spec §11 attack strings

func TestScriptsAreRemoved(t *testing.T) {
	assertAbsent(t, "<script>alert(1)</script><SCRIPT SRC=//evil.test/x.js></SCRIPT><p>ok</p>",
		"<script", "alert(1)", "evil.test")
}

func TestEventHandlersAreRemoved(t *testing.T) {
	assertAbsent(t,
		"<img src=x onerror=alert(1)><p onclick=\"alert(2)\" ONMOUSEOVER=alert(3)>x</p><body onload=alert(4)>",
		"onerror", "onclick", "onmouseover", "onload", "alert(")
}

func TestJavascriptLinksAreRemoved(t *testing.T) {
	assertAbsent(t,
		"<a href=\"javascript:alert(1)\">a</a><a href=\" JaVaScRiPt:alert(2)\">b</a>"+
			"<a href=\"java&#x09;script:alert(3)\">c</a><a href=\"data:text/html,<script>alert(4)</script>\">d</a>"+
			"<a href=\"vbscript:x\">e</a>",
		"javascript", "alert(", "data:", "vbscript")
}

func TestCSSURLIsRemovedInStyleElements(t *testing.T) {
	out := mailPart(t,
		"<style>.a{color:red;background:url(https://evil.test/1.png)}"+
			".b{background-image:URL( \"https://evil.test/2.png\" )}"+
			".c{background:u\\rl(https://evil.test/3.png)}"+
			".d{background:\\75 rl(https://evil.test/4.png)}"+
			".e{background:ur/**/l(https://evil.test/5.png)}"+
			".f{background:image-set(\"https://evil.test/6.png\" 1x)}"+
			".g{width:expression(alert(1))}"+
			".h{behavior:url(x.htc);-moz-binding:url(x.xml#y)}"+
			".i{background:src(\"https://evil.test/7.png\")}</style><p class=a>x</p>")
	assertContains(t, out, ".a{color:red;")
	for _, needle := range []string{"evil.test", "url", "expression", "behavior", "binding", "image-set", "src("} {
		if strings.Contains(asciiLower(out), needle) {
			t.Errorf("%q survived in %s", needle, out)
		}
	}
}

func TestCSSURLIsRemovedInStyleAttributes(t *testing.T) {
	out := mailPart(t,
		"<p style=\"color:blue;background:url(https://evil.test/1.png)\">a</p>"+
			"<p style=\"background:u&#114;l(https://evil.test/2.png)\">b</p>"+
			"<p style=\"background:u\\rl(https://evil.test/3.png)\">c</p>"+
			"<p style=\"background:image-set('https://evil.test/4.png' 1x)\">d</p>")
	assertContains(t, out, "style=\"color:blue;")
	if strings.Contains(out, "evil.test") || strings.Contains(asciiLower(out), "url") {
		t.Error(out)
	}
}

func TestCSSImportAndFontFaceAreRemoved(t *testing.T) {
	out := mailPart(t,
		"<style>@import url(https://evil.test/a.css);@IMPORT \"https://evil.test/b.css\";"+
			"@\\69mport 'https://evil.test/c.css';"+
			"@font-face{font-family:x;src:url(https://evil.test/f.woff)}"+
			"@media (max-width:600px){.m{color:green}}"+
			"p{color:red}</style><p>x</p>")
	assertContains(t, out, "p{color:red}", "@media (max-width:600px){.m{color:green}}")
	for _, needle := range []string{"evil.test", "@import", "@font-face", "font-family:x"} {
		if strings.Contains(asciiLower(out), needle) {
			t.Errorf("%q survived in %s", needle, out)
		}
	}
}

func TestStyleElementCannotCloseItselfAfterFiltering(t *testing.T) {
	out := mailPart(t, "<style>a{}<\\/style><script>alert(1)</script><!-- --></style><p>x</p>")
	if strings.Count(out, "</style>") != 1 || strings.Contains(out, "<script") {
		t.Error(out)
	}
}

func TestMetaRefreshBaseAndLinkAreRemoved(t *testing.T) {
	assertAbsent(t,
		"<meta http-equiv=\"refresh\" content=\"0;url=https://evil.test\"><base href=\"https://evil.test/\">"+
			"<link rel=stylesheet href=\"https://evil.test/a.css\"><p>x</p>",
		"<meta http-equiv", "refresh", "<base", "<link", "evil.test")
}

func TestFormsAndEmbeddedContentAreRemoved(t *testing.T) {
	assertAbsent(t,
		"<form action=\"https://evil.test/post\"><input name=p type=password><button formaction=x>Go</button>"+
			"<textarea>t</textarea><select><option>o</option></select></form>"+
			"<iframe src=\"https://evil.test/f\"></iframe><object data=\"https://evil.test/o\"></object>"+
			"<embed src=\"https://evil.test/e\">",
		"<form", "<input", "<button", "<textarea", "<select", "<iframe", "<object", "<embed", "evil.test")
}

func TestSVGAndMathAreRemoved(t *testing.T) {
	assertAbsent(t,
		"<svg><script>alert(1)</script><a xlink:href=\"javascript:alert(2)\"><text>t</text></a>"+
			"<style><img src=x onerror=alert(3)></style></svg>"+
			"<math><mtext><table><mglyph><style><img src=x onerror=alert(4)></style></mglyph></table></mtext></math>",
		"<svg", "<math", "<script", "javascript", "onerror", "alert(")
}

func TestSrcsetAndBackgroundAttributesAreRemoved(t *testing.T) {
	assertAbsent(t,
		"<img src=\"cid:logo@example.com\" srcset=\"https://evil.test/a.png 2x\">"+
			"<picture><source srcset=\"https://evil.test/b.png\"></picture>"+
			"<table background=\"https://evil.test/c.png\"><tr><td background=\"https://evil.test/d.png\">x</td></tr></table>"+
			"<body background=\"https://evil.test/e.png\">",
		"srcset", "background", "evil.test", "<source")
}

// ---------------------------------------------------------------- images and links

func TestCidImagesAreRewritten(t *testing.T) {
	out := mailPart(t,
		"<img src=\"cid:logo@example.com\" alt=Logo><img src=\"CID:logo%40example.com\"><img src=\"cid:unknown@x\">")
	if strings.Count(out, "src=\"https://orbit.test/att/1?inline=1\"") != 2 || strings.Contains(out, "cid:") ||
		strings.Count(out, "<img") != 3 {
		t.Error(out)
	}
}

func TestRemoteImagesAreRemovedAndCountedWithoutAProxy(t *testing.T) {
	rendered := renderMail("<img src=\"https://tracker.test/p.gif\"><img src=\"http://tracker.test/q.gif\">" +
		"<img src=\"//tracker.test/r.gif\"><img src=\"/local.png\"><img src=\"cid:logo@example.com\">")
	if strings.Contains(rendered.HTML, "tracker.test") || strings.Contains(rendered.HTML, "local.png") {
		t.Error(rendered.HTML)
	}
	if rendered.BlockedRemoteImages != 3 {
		t.Errorf("%d blocked images", rendered.BlockedRemoteImages)
	}
	// the frame script posts the server's count: an image without a source that loading would not bring back (the
	// relative one) does not count
	if !strings.HasPrefix(rendered.HTML, "<!DOCTYPE html><html data-orbit-plain data-orbit-blocked=\"3\"><head>") {
		t.Error(rendered.HTML)
	}
}

func TestRemoteImagesGoThroughTheProxy(t *testing.T) {
	rendered := RenderDocument("<img src=\"https://tracker.test/p.gif\"><img src=\"cid:logo@example.com\">",
		viewOptions(true))
	assertContains(t, rendered.HTML, "src=\"https://orbit.test/image?u=26&amp;sig=s\"")
	if strings.Contains(rendered.HTML, "tracker.test") || strings.Contains(rendered.HTML, "data-orbit-blocked") ||
		rendered.BlockedRemoteImages != 0 {
		t.Error(rendered.HTML)
	}
}

func TestDataImagesKeepOnlyAllowedTypes(t *testing.T) {
	out := mailPart(t, "<img src=\"data:image/png;base64,iVBORw0KGgo=\"><img src=\"data:image/svg+xml;base64,PHN2Zz4=\">"+
		"<img src=\"data:text/html;base64,PHNjcmlwdD4=\">")
	assertContains(t, out, "src=\"data:image/png;base64,iVBORw0KGgo=\"")
	if strings.Contains(out, "svg") || strings.Contains(out, "text/html") {
		t.Error(out)
	}
}

func TestLinksOpenInANewTabWithoutReferrer(t *testing.T) {
	out := mailPart(t,
		"<a href=\"https://example.com/a\" target=\"_self\" rel=\"opener\">a</a><a href=\"mailto:ann@example.com\">m</a>"+
			"<a href=\"/relative\">r</a>")
	assertContains(t, out, "href=\"https://example.com/a\"", "href=\"mailto:ann@example.com\"")
	if strings.Contains(out, "relative\"") || strings.Contains(out, "_self") || strings.Contains(out, "\"opener\"") {
		t.Error(out)
	}
	if strings.Count(out, "target=\"_blank\"") != 3 || strings.Count(out, "rel=\"noopener noreferrer\"") != 3 {
		t.Error(out)
	}
}

func TestCommonMailLayoutSurvives(t *testing.T) {
	out := mailPart(t,
		"<table width=\"600\" cellpadding=\"0\" cellspacing=\"0\" border=\"0\" bgcolor=\"#ffffff\" align=\"center\">"+
			"<tr><td valign=\"top\" class=\"hero\" style=\"padding:8px\"><font color=\"#333\" face=\"Arial\">Hi</font></td></tr></table>")
	assertContains(t, out,
		"width=\"600\"",
		"cellpadding=\"0\"",
		"bgcolor=\"#ffffff\"",
		"valign=\"top\"",
		"class=\"hero\"",
		"style=\"padding:8px\"",
		"<font color=\"#333\" face=\"Arial\">",
	)
}

func TestHeadTitleDoesNotLeakIntoTheBody(t *testing.T) {
	out := mailPart(t, "<html><head><title>Secret title</title></head><body><p>Body</p></body></html>")
	if strings.Contains(out, "Secret title") {
		t.Error(out)
	}
	assertContains(t, out, "<p>Body</p>")
}

// ---------------------------------------------------------------- CSP

func TestCspHeaderIsExact(t *testing.T) {
	got := CspHeader(viewNonce, "https://orbit.test", "https://app.orbit.test")
	want := "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox; default-src 'none'; " +
		"script-src 'nonce-r4nd0mN0nce'; img-src https://orbit.test data:; style-src 'unsafe-inline'; " +
		"font-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors https://app.orbit.test"
	if got != want {
		t.Errorf("\n got: %q\nwant: %q", got, want)
	}
}

func TestCspHeaderRefusesDirectiveInjection(t *testing.T) {
	csp := CspHeader("n;x", "https://a.test; script-src *", "https://b.test, *")
	if strings.Count(csp, ";") != 8 || strings.Contains(csp, ",") || !strings.Contains(csp, "script-src 'nonce-nx'") {
		t.Error(csp)
	}
}

func TestCspHeaderWithoutImageSourcesAllowsOnlyData(t *testing.T) {
	assertContains(t, CspHeader(viewNonce, "", "'self'"), "; img-src data:; ")
}

// ---------------------------------------------------------------- filterCSS

func TestFilterCSS(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		// plain CSS stays
		{"p{color:red}", "p{color:red}"},
		{"@media (max-width:600px){.a{color:red;margin:0}}", "@media (max-width:600px){.a{color:red;margin:0}}"},
		// forbidden declarations and blocks go
		{"a{color:red;background:url(x)}", "a{color:red;}"},
		{"@font-face{src:url(x)}p{color:red}", "p{color:red}"},
		{"@import 'x';p{}", "p{}"},
		{"@media print{@font-face{a:b}}q{}", "@media print{}q{}"},
		// escapes are decoded before the check
		{"a{b:\\75 rl(x)}", "a{}"},
		{"a{b:u\\rl(x)}", "a{}"},
		{"a{content:'\\3c/style>'}", "a{content:'/style>'}"},
		{"a{b:ur/**/l(x)}", "a{}"},
		// a browser reads `/*/**/` as one comment, as the filter does
		{"a{b:ur/*/**/*/l(x)}", "a{b:ur*/l(x)}"},
		// open blocks are closed, stray braces ignored
		{"}a{color:red", "a{color:red}"},
		{"@font-face{src:x", ""},
		{"@media x{@font-face{src:x", "@media x{}"},
	} {
		if got := filterCSS(c.in); got != c.want {
			t.Errorf("filterCSS(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
