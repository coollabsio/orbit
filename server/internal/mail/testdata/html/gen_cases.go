//go:build ignore

// Writes cases.json (the inputs of the HTML golden corpus) and misc.json.
//
//	go run ./server/internal/mail/testdata/html/gen_cases.go
//
// Sources: hand-written cases below (the inputs of crates/mail/tests/html.rs and compose.rs, plus adversarial
// HTML), the documents in docs/, generated URL, CSS and entity matrices, and every #data section of the html5lib
// tree-construction tests that ship with golang.org/x/net (MIT licence).
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const dir = "server/internal/mail/testdata/html"

type tcase struct {
	Name string `json:"name"`
	HTML string `json:"html"`
}

var crafted = []string{
	// crates/mail/tests/html.rs
	"<p>Hello</p>",
	"<style>body{color:red;font-family:Georgia}</style><p>x</p>",
	"<p>Hello <b>there</b></p><blockquote>quote</blockquote>",
	"<div class=\"x\"><font face=\"Arial\">Hi</font></div>",
	"<style>@import url(https://evil.test/a.css);</style><p>x</p>",
	"<style>p{margin:0}</style><p>x</p>",
	"<p style=\"padding:4px\">x</p>",
	"<div dir=\"ltr\" style=\"font-family:monospace\">it is working</div><div class=\"gmail_quote\"><blockquote class=\"gmail_quote\" style=\"margin:0px 0px 0px 0.8ex;border-left:1px solid rgb(204,204,204);padding-left:1ex\">asdfg</blockquote></div>",
	"<p style=\"background-color:transparent;color:inherit !important\">x</p>",
	"<meta name=\"color-scheme\" content=\"light dark\"><p style=\"color:#333\">x</p>",
	"<meta name=\"supported-color-schemes\" content=\"light dark\"><table bgcolor=\"#fff\"><tr><td>x</td></tr></table>",
	"<style>:root{color-scheme:light dark}p{color:#333}</style><p>x</p>",
	"<style>p{color:#333}@media (prefers-color-scheme: dark){p{color:#eee}}</style><p>x</p>",
	"<style>p{color:#333}</style><p>x</p>",
	"<style>a:hover{text-decoration:none}.box{ BACKGROUND : #fff }</style><p>x</p>",
	"<p style=\"color:#333\">x</p>",
	"<p style=\"margin:0;background:linear-gradient(#fff,#eee)\">x</p>",
	"<table bgcolor=\"#ffffff\"><tr><td>x</td></tr></table>",
	"<font color=\"#333\">x</font>",
	"<meta name=\"color-scheme\" content=\"light\"><p style=\"color:#333\">x</p>",
	"<p style=\"color:#333\">color-scheme: dark</p>",
	"Hello",
	"Thanks!\n\nOn Mon, Ann <ann@x.test> wrote:\n> hi <b>\n>\n> & bye\n\n",
	"Merci\nLe lun., Ann a écrit :\n\n> salut\n",
	"Yes.\n  > a\n> b",
	"Hi\n" + strings.Repeat("x", 199) + ":\n> a",
	"Hi\n" + strings.Repeat("x", 198) + ":\n> a",
	"Hi\n" + strings.Repeat("é", 198) + ":\n> a",
	"> a\n> b",
	"\n  \nOn Mon, Ann wrote:\n> a\n",
	"> quoted\nmy answer below the quote",
	"no quote at all:",
	"",
	"hi\n> </div></pre><script>alert(1)</script>\n> <div class=\"orbit-quote-text\">",
	"a <b>bold</b> & <script>alert(1)</script>",
	"<script nonce=\"r4nd0mN0nce\">alert(1)</script><p nonce=\"r4nd0mN0nce\">x</p><scr<script>ipt>alert(2)</script><noscript><script nonce=\"r4nd0mN0nce\">alert(3)</script></noscript>",
	"<script>alert(1)</script><SCRIPT SRC=//evil.test/x.js></SCRIPT><p>ok</p>",
	"<img src=x onerror=alert(1)><p onclick=\"alert(2)\" ONMOUSEOVER=alert(3)>x</p><body onload=alert(4)>",
	"<a href=\"javascript:alert(1)\">a</a><a href=\" JaVaScRiPt:alert(2)\">b</a><a href=\"java&#x09;script:alert(3)\">c</a><a href=\"data:text/html,<script>alert(4)</script>\">d</a><a href=\"vbscript:x\">e</a>",
	"<style>.a{color:red;background:url(https://evil.test/1.png)}.b{background-image:URL( \"https://evil.test/2.png\" )}.c{background:u\\rl(https://evil.test/3.png)}.d{background:\\75 rl(https://evil.test/4.png)}.e{background:ur/**/l(https://evil.test/5.png)}.f{background:image-set(\"https://evil.test/6.png\" 1x)}.g{width:expression(alert(1))}.h{behavior:url(x.htc);-moz-binding:url(x.xml#y)}.i{background:src(\"https://evil.test/7.png\")}</style><p class=a>x</p>",
	"<p style=\"color:blue;background:url(https://evil.test/1.png)\">a</p><p style=\"background:u&#114;l(https://evil.test/2.png)\">b</p><p style=\"background:u\\rl(https://evil.test/3.png)\">c</p><p style=\"background:image-set('https://evil.test/4.png' 1x)\">d</p>",
	"<style>@import url(https://evil.test/a.css);@IMPORT \"https://evil.test/b.css\";@\\69mport 'https://evil.test/c.css';@font-face{font-family:x;src:url(https://evil.test/f.woff)}@media (max-width:600px){.m{color:green}}p{color:red}</style><p>x</p>",
	"<style>a{}<\\/style><script>alert(1)</script><!-- --></style><p>x</p>",
	"<meta http-equiv=\"refresh\" content=\"0;url=https://evil.test\"><base href=\"https://evil.test/\"><link rel=stylesheet href=\"https://evil.test/a.css\"><p>x</p>",
	"<form action=\"https://evil.test/post\"><input name=p type=password><button formaction=x>Go</button><textarea>t</textarea><select><option>o</option></select></form><iframe src=\"https://evil.test/f\"></iframe><object data=\"https://evil.test/o\"></object><embed src=\"https://evil.test/e\">",
	"<svg><script>alert(1)</script><a xlink:href=\"javascript:alert(2)\"><text>t</text></a><style><img src=x onerror=alert(3)></style></svg><math><mtext><table><mglyph><style><img src=x onerror=alert(4)></style></mglyph></table></mtext></math>",
	"<img src=\"cid:logo@example.com\" srcset=\"https://evil.test/a.png 2x\"><picture><source srcset=\"https://evil.test/b.png\"></picture><table background=\"https://evil.test/c.png\"><tr><td background=\"https://evil.test/d.png\">x</td></tr></table><body background=\"https://evil.test/e.png\">",
	"<img src=\"cid:logo@example.com\" alt=Logo><img src=\"CID:logo%40example.com\"><img src=\"cid:unknown@x\">",
	"<img src=\"https://tracker.test/p.gif\"><img src=\"http://tracker.test/q.gif\"><img src=\"//tracker.test/r.gif\"><img src=\"/local.png\"><img src=\"cid:logo@example.com\">",
	"<img src=\"https://tracker.test/p.gif\"><img src=\"cid:logo@example.com\">",
	"<img src=\"data:image/png;base64,iVBORw0KGgo=\"><img src=\"data:image/svg+xml;base64,PHN2Zz4=\"><img src=\"data:text/html;base64,PHNjcmlwdD4=\">",
	"<a href=\"https://example.com/a\" target=\"_self\" rel=\"opener\">a</a><a href=\"mailto:ann@example.com\">m</a><a href=\"/relative\">r</a>",
	"<table width=\"600\" cellpadding=\"0\" cellspacing=\"0\" border=\"0\" bgcolor=\"#ffffff\" align=\"center\"><tr><td valign=\"top\" class=\"hero\" style=\"padding:8px\"><font color=\"#333\" face=\"Arial\">Hi</font></td></tr></table>",
	"<html><head><title>Secret title</title></head><body><p>Body</p></body></html>",
	// crates/mail/tests/compose.rs
	"<p>Hi <b>there</b></p>",
	"<p onclick=\"x()\" style=\"color:red\">Hi</p><img src=\"cid:logo@orbit\"><script>alert(1)</script><a href=\"javascript:x()\">bad</a><img src=\"https://a.test/i.png\">",
	"<p>Hi <b>there</b></p><ul><li>a</li></ul>",
	"a<br>b &amp; c&nbsp;&lt;d&gt;",
	"<style>x{}</style>Hi",
	// fixtures
	"<html><body><p>HTML <b>version</b> of the reply.</p></body></html>",
	// ammonia doc examples
	"<b><img src='' onerror=alert('hax')>I'm not trying to XSS you</b>",
	"<!-- comments will be stripped -->This is an <a href=.>Ammonia</a> example using <a href=struct.Builder.html#method.new onclick=xss>the <code onmouseover=xss>new()</code> function</a>.",
	"XSS<script>attack</script>",
	"<my-tag>test</my-tag> <span>mess</span>",
	"Some <style></style>HTML here",
	"<a>one link</a> and <a>one more</a>",
	// mXSS and namespace confusion
	"<svg><iframe><a title=\"</iframe><img src onerror=alert(1)>\">test",
	"<math><mi><svg><a title=\"</svg><img src onerror=alert(1)>\">x</a></svg></mi></math>",
	"<svg></p><style><a id=\"</style><img src=1 onerror=alert(1)>\">",
	"<svg><p><style><a id=\"</style><img src=1 onerror=alert(1)>\">",
	"<math><mtext><table><mglyph><style><!--</style><img title=\"--&gt;&lt;img src=1 onerror=alert(1)&gt;\">",
	"<form><math><mtext></form><form><mglyph><style></math><img src onerror=alert(1)>",
	"<math><annotation-xml encoding=\"text/html\"><style><img src=x onerror=alert(1)></style></annotation-xml></math>",
	"<math><annotation-xml encoding=\"text/html\"><p>html in math</p><b>bold</b></annotation-xml></math>",
	"<math><annotation-xml><svg><a>svg in math</a></svg></annotation-xml></math>",
	"<math><mi><b>bold mi</b></mi><mo><span>op</span></mo><mn>1</mn></math>",
	"<svg><foreignObject><p>para in fo</p><b>bold</b><a href=\"https://x.test\">l</a></foreignObject></svg>",
	"<svg><desc><b>desc</b></desc><title><i>title</i></title></svg>",
	"<noscript><p title=\"</noscript><img src=x onerror=alert(1)>\"></noscript>",
	"<noscript><style></noscript><img src=x onerror=alert(1)></style></noscript>",
	"<noembed><img src=x onerror=alert(1)></noembed>",
	"<noframes><img src=x onerror=alert(1)></noframes>",
	"<xmp><img src=x onerror=alert(1)></xmp>",
	"<plaintext><img src=x onerror=alert(1)><b>bold",
	"<textarea><img src=x onerror=alert(1)></textarea>",
	"<title><img src=x onerror=alert(1)></title><p>after</p>",
	"<template><img src=x onerror=alert(1)><p>tpl</p></template><p>after</p>",
	"<template><template><b>nested</b></template></template>x",
	"<div><template>a<b>b</b></template>c</div>",
	"<table><template><tr><td>x</td></tr></template></table>",
	"<![CDATA[<img src=x onerror=alert(1)>]]>",
	"<svg><![CDATA[<img src=x onerror=alert(1)>]]></svg>",
	"<math><![CDATA[x<y]]></math>",
	"<!-- unclosed comment <img src=x onerror=alert(1)>",
	"<!--> <img src=x onerror=alert(1)> -->",
	"<!---> <b>x</b> -->",
	"<!-- a -- b --!> <b>x</b>",
	"<? xml processing ?><b>x</b>",
	"<!DOCTYPE html><b>x</b>",
	"</p><p>x</br></b>",
	"<a href=\"https://a.test\"><a href=\"https://b.test\">nested</a></a>",
	"<b><i>misnested</b></i> text",
	"<p><b>1<p>2</b>3",
	"<table><tr><td>a</td></tr><b>foster</b><tr><td>b</td></tr></table>",
	"<table>text<td>x</td></table>",
	"<table><caption>cap</caption><colgroup><col span=2 align=left width=10></colgroup><thead><tr><th scope=col abbr=x>h</th></tr></thead><tfoot><tr><td>f</td></tr></tfoot><tbody><tr><td colspan=2 rowspan=1 headers=h>d</td></tr></tbody></table>",
	"<ul><li>one<li>two<ol start=3><li>three</ol></ul>",
	"<dl><dt>t<dd>d<dt>t2</dl>",
	"<h1>a<h2>b</h2></h1>",
	"<pre>\nfirst line kept?\n  indented</pre>",
	"<pre>\n\nleading newline</pre>",
	"<textarea>\nx</textarea>",
	"<listing>\nx</listing>",
	"<image src=\"https://x.test/i.png\">",
	"<isindex prompt=\"x\">",
	"<select><option>o<b>bold in option</b></option><optgroup label=g><option>p</option></optgroup></select>",
	"<select><button><selectedcontent></selectedcontent></button><option><b>rich</b> option</option></select>",
	"<select><div>div in select</div><img src=x></select>",
	"<frameset><frame src=x></frameset>",
	"<body><frameset>",
	"<html><body bgcolor=red><p>x</p></body></html><p>after html</p>",
	"<head><style>p{color:red}</style></head><p>x</p>",
	"<style>p{color:red}</style><style>q{color:blue}</style><p>x</p>",
	"<p>x</p><style>late{color:red}</style>",
	"<svg><style>svgstyle{color:red}</style></svg>",
	"<math><style>mathstyle{x:y}</style></math>",
	"<div><style>a{b:c}</style>t</div>",
	"<style><style>nested</style></style>",
	"<style>a{content:\"</style>\"}</style>",
	"<style>/* </style> */ p{color:red}</style>",
	"<style>a{color:red}</sty le>b{color:blue}</style>",
	"<STYLE>P{COLOR:RED}</STYLE>",
	"<style media=\"screen\" type=\"text/css\">p{x:y}</style>",
	"<style>\x00p{color:red}</style>",
	"<style>p{color:red}\u2028</style>",
	"<style>&lt;b&gt;</style>",
	"<script>document.write('<style>p{}</style>')</script>",
	"<title><style>t{}</style></title>",
	"<noscript><style>ns{color:red}</style></noscript>",
	"<textarea><style>ta{}</style></textarea>",
	"<xmp><style>xmp{}</style></xmp>",
	"<iframe><style>if{}</style></iframe>",
	"<style>" + strings.Repeat("a{b:c}", 50000) + "</style>",
	"<p style=\"" + strings.Repeat("color:red;", 30000) + "\">x</p>",
	// attributes, quoting and escaping
	"<p title='single \"double\" &amp; <lt> >gt'>x</p>",
	"<p title=\"a&nbsp;b\u00a0c\">x&nbsp;y\u00a0z</p>",
	"<p title=unquoted&amp;x=1>x</p>",
	"<a href=\"https://x.test/?a=1&b=2&amp;c=3&copy=4&copy;\">l</a>",
	"<a href=\"https://x.test/?a=1&not;b\">l</a><a href=\"https://x.test/?a=1&notit;b\">m</a><a href=\"https://x.test/?a&notin=1\">n</a>",
	"<p>&notit; &notin; &amp &lt &gt &copy &AMP; &AElig &aelig; &#0; &#x0; &#128; &#x80; &#150; &#xD800; &#x110000; &#9999999999; &#x1F600; &#;</p>",
	"<p>a &am b &unknown; c &#x zz &#12a</p>",
	"<p lang=en title=t dir=rtl class=c style=\"color:red\" id=i data-x=y aria-label=l role=r>x</p>",
	"<p LANG=EN TITLE=T>caps</p>",
	"<p title=a title=b>dup</p>",
	"<p title>empty attr</p>",
	"<p title=\"\">empty value</p>",
	"<p =x>weird</p><p \"a\"=b>q</p><p a<b=c>lt</p>",
	"<p title=\"line\nbreak\r\nCRLF\rCR\">x</p>",
	"text\r\nCRLF\rCR\nLF",
	"<p>\x00nul\x00 in text</p><p title=\"\x00\">nul attr</p>",
	"<p>\x01\x02\x7f\u0085\ufffe\uffff controls</p>",
	"<p>\u200b\u200e\u202e rtl override \ufeff</p>",
	"<font color=red face=Arial size=3 style=\"x\" onclick=y>font</font><center>centered</center>",
	"<img src=\"cid:logo@example.com\" border=0 hspace=1 vspace=2 align=left alt=a height=1 width=2 usemap=#m ismap>",
	"<table width=1 border=1 cellpadding=1 cellspacing=1 bgcolor=red align=center summary=s style=\"x:y\" background=b><tr bgcolor=red align=left valign=top char=. charoff=1><td width=1 height=2 bgcolor=red align=left valign=top nowrap colspan=2>x</td><th width=1 height=2 bgcolor=red align=left valign=top nowrap scope=row>h</th></tr></table>",
	"<div align=center>d</div><p align=right>p</p><span align=left>s</span>",
	"<map name=m><area href=\"https://x.test\" shape=rect coords=0,0,1,1></map>after map",
	"<a href=\"https://x.test\" target=_top>t</a><a href=\"https://x.test\" target=\"_blank\" rel=\"noopener\">t2</a><a>no href</a><a name=anchor>named</a>",
	"<a href=\"https://x.test\" hreflang=en type=text/html download ping=\"https://evil.test\">a</a>",
	"<blockquote cite=\"https://x.test\">q</blockquote><q cite=\"javascript:x\">q</q><del cite=\"/rel\" datetime=2020>d</del><ins cite=\"https://x.test\">i</ins>",
	"<abbr title=t>a</abbr><acronym>b</acronym><bdi>c</bdi><bdo dir=rtl>d</bdo><cite>e</cite><code>f</code><data value=1>g</data><dfn>h</dfn><em>i</em><kbd>j</kbd><mark>k</mark><s>l</s><samp>m</samp><small>n</small><strike>o</strike><strong>p</strong><sub>q</sub><sup>r</sup><time datetime=x>s</time><tt>t</tt><u>u</u><var>v</var><wbr>w",
	"<article><aside><header><footer><nav><hgroup><h1>h</h1></hgroup></nav></footer></header></aside></article><figure><figcaption>c</figcaption></figure><details open><summary>s</summary>d</details>",
	"<ruby>漢<rp>(</rp><rt>kan</rt><rtc>x</rtc><rp>)</rp></ruby>",
	"<hr align=left size=1 width=2 noshade><br clear=all>",
	"<main>m</main><section>s</section><search>q</search><dialog open>d</dialog><menu><li>x</menu><address>a</address>",
	"<video poster=\"https://x.test/p.png\" src=\"https://x.test/v.mp4\"><track src=x></video><audio src=x controls></audio>",
	"<object data=\"https://evil.test\"><param name=x value=y><embed src=x></object>",
	"<applet code=x>applet</applet><marquee>marquee</marquee><blink>blink</blink><bgsound src=x><keygen><basefont><spacer>",
	"<input type=image src=\"https://x.test/i.png\"><button>b</button><label>l</label><fieldset><legend>lg</legend></fieldset><output>o</output><progress>p</progress><meter>m</meter><datalist><option>d</datalist>",
	"<canvas>fallback</canvas><slot>s</slot><portal src=x></portal><custom-element attr=x>c</custom-element>",
	"<circle>html circle</circle><text>html text</text><desc>desc</desc><set>set</set><view>v</view><symbol>s</symbol><mi>mi</mi><mtext>mt</mtext><span>span</span>",
	"<font><a><title>x</title></a></font>",
	// URL handling
	"<a href=\"http://\">empty host</a><a href=\"https://\">e2</a><a href=\"http:///x\">e3</a><a href=\"http://exa mple.com\">space</a><a href=\"http://exa%20mple.com\">pct</a>",
	"<a href=\"http://example.com:99999\">port</a><a href=\"http://example.com:abc\">port2</a><a href=\"http://example.com:\">port3</a><a href=\"http://example.com:080\">port4</a>",
	"<a href=\"http://1.2.3.256\">v4</a><a href=\"http://1.2.3\">v4b</a><a href=\"http://0x7f.1\">v4c</a><a href=\"http://999999999999\">v4d</a><a href=\"http://foo.09\">v4e</a><a href=\"http://foo.0x\">v4f</a><a href=\"http://1.2.3.4.5\">v4g</a><a href=\"http://foo.1.2\">v4h</a>",
	"<a href=\"http://[::1]\">v6</a><a href=\"http://[::1\">v6b</a><a href=\"http://[1:2:3:4:5:6:7:8:9]\">v6c</a><a href=\"http://[::ffff:1.2.3.4]\">v6d</a><a href=\"http://[g::1]\">v6e</a>",
	"<a href=\"http://bücher.de\">idn</a><a href=\"http://xn--bcher-kva.de\">puny</a><a href=\"http://xn--a.de\">badpuny</a><a href=\"http://xn--.de\">p2</a><a href=\"http://a\u200db.de\">zwj</a><a href=\"http://ＥＸＡＭＰＬＥ.com\">fullwidth</a><a href=\"http://exa\u00admple.com\">shy</a>",
	"<a href=\"http://user:pass@example.com\">userinfo</a><a href=\"http://@example.com\">at</a><a href=\"http://a@b@example.com\">2at</a><a href=\"http://user@\">noh</a>",
	"<a href=\"mailto:a@b.c?subject=x\">m</a><a href=\"MAILTO:a@b.c\">M</a><a href=\"mailto://host:abc\">mport</a><a href=\"mailto://a b\">msp</a><a href=\"mailto:\">empty</a>",
	"<a href=\"tel:+1\">tel</a><a href=\"ftp://x.test\">ftp</a><a href=\"sms:1\">sms</a><a href=\"irc://x\">irc</a><a href=\"file:///etc/passwd\">file</a><a href=\"ws://x\">ws</a><a href=\"cid:x\">cid</a><a href=\"data:,x\">data</a>",
	"<a href=\"\">empty</a><a href=\"#frag\">frag</a><a href=\"?q\">query</a><a href=\"//x.test/p\">schemerel</a><a href=\"x.html\">rel</a><a href=\"1http:x\">digit</a><a href=\" \">space</a>",
	"<a href=\"\tjava\nscript\r:alert(1)\">tabs</a><a href=\"\x01javascript:alert(1)\">c0</a><a href=\"javascript&colon;alert(1)\">colon</a><a href=\"jav&#x41;script:alert(1)\">ent</a><a href=\"&#106;&#97;&#118;&#97;&#115;&#99;&#114;&#105;&#112;&#116;&#58;alert(1)\">dec</a>",
	"<a href=\" https://x.test/ \">spaces</a><a href=\"\u00a0https://x.test\">nbsp</a><a href=\"https://x.test/\u00a0\">nbsp2</a><a href=\"HTTPS://X.TEST\">upper</a>",
	"<a href=\"https://x.test/<script>\">lt</a><a href='https://x.test/\"q\"'>quote</a><a href=\"https://x.test/a b\">sp</a>",
	"<a href=\"http:\\\\x.test\">backslash</a><a href=\"http:/x.test\">oneslash</a><a href=\"http:x.test\">noslash</a><a href=\"https:////x.test\">many</a>",
	"<a href=\"http://x.test:80/\">p80</a><a href=\"http://%41.test\">pcthost</a><a href=\"http://%zz.test\">badpct</a><a href=\"http://x.test%2F\">pctslash</a><a href=\"http://a<b\">ltb</a><a href=\"http://a^b\">caret</a><a href=\"http://a|b\">pipe</a>",
	"<img src=\"cid:\"><img src=\"cid:%\"><img src=\"cid:%4\"><img src=\"cid:%41%42\"><img src=\"cid:%e2%82%ac\"><img src=\"cid:%ff\"><img src=\"cid:missing@x\"><img src=\" cid:logo@example.com \"><img src=\"Cid:a\">",
	"<img src=\"data:image/png,x\"><img src=\"data:IMAGE/PNG;base64,x\"><img src=\"data: image/png;base64,x\"><img src=\"data:image/jpeg;x\"><img src=\"data:image/gif\"><img src=\"data:image/webp;base64,x\"><img src=\"data:image/avif,x\"><img src=\"data:image/bmp,x\"><img src=\"data:;base64,x\"><img src=\"data:\">",
	"<img src=\"https://x.test/a.png?x=1&y=2\"><img src=\"HTTP://X.TEST/B.PNG\"><img src=\"//x.test/c.png\"><img src=\"///x.test/d.png\"><img src=\"https:x.test/e.png\"><img src=\"ftp://x.test/f.png\"><img src=\"x.png\"><img src=\"\"><img src><img>",
	"<img src=\"https://exa mple.com/x.png\"><img src=\"http://[::1\"><img src=\"https://x.test:99999/a.png\">",
	"<img src=\"javascript:alert(1)\"><img src=\"vbscript:x\"><img src=\"jar:x\">",
	"<img SRC=\"https://x.test/a.png\" SrcSet=\"x 1x\" LOWSRC=\"https://x.test/l.png\" dynsrc=x>",
	"<a href=\"https://x.test\" style=\"color:red\">styled link</a><img src=\"https://x.test/i.png\" style=\"background:url(x)\">",
	"<p style=\"\">empty style</p><p style=\"   \">blank style</p><p style=\"/* only comment */\">comment style</p><p style=\"color:red;/*\">open comment</p>",
	"<p style=\"color:\\72 ed\">esc</p><p style=\"color:red\\\">trailing backslash</p><p style=\"a:\\0\">zero</p><p style=\"a:\\110000\">big</p><p style=\"a:\\d800\">surrogate</p><p style=\"a:\\41\tb\">tab</p>",
	"<p style=\"color:red;}x{background:blue\">brace</p><p style=\"{color:red}\">block</p><p style=\"}}}color:red\">close</p><p style=\"@media x{color:red\">media</p>",
	"<p style=\"background:#fff!IMPORTANT\">imp</p><p style=\"Color : CurrentColor\">cc</p><p style=\"color:\">empty</p><p style=\"-webkit-text-fill-color:red\">fill</p><p style=\"background-image:none\">none</p><p style=\"border-color:red\">border</p>",
	"<p style=\"width:expression(alert(1))\">expr</p><p style=\"x:java\nscript:y\">js</p><p style=\"behavior:url(x)\">b</p><p style=\"x:ATTR(y)\">attr</p><p style=\"x:cross-fade(a,b)\">cf</p><p style=\"binding:x\">bind</p><p style=\"x : u r l ( y )\">spaced</p>",
	"<p style=\"color:red;color:blue\">twice</p><p style=\"&lt;b&gt;\">lt</p><p style=\"a:<b>\">angle</p><p style=\"a:b\u0001c\">ctl</p>",
	"<style>/*/**/*/p{color:red}</style><style>ur/*x*/l(a)</style><style>@media print{@font-face{a:b}}q{}</style><style>}a{color:red</style><style>@font-face{src:x</style><style>@media x{@font-face{src:x</style>",
	"<style>a{content:'\\3c/style>'}</style><style>a{b:\\75 rl(x)}</style><style>@\\69mport x;</style><style>a{b:\\\n c}</style>",
	"<style>\n\n  p { color : red }  \n\n</style><style>   </style><style></style><p>x</p>",
	"<style>p{color:red}</style>" + strings.Repeat("<style>a{}</style>", 3),
	"<p><style>p{color:red}</style></p><table><style>t{}</style><tr><td>x</td></tr></table>",
	"<meta name=color-scheme content=dark><p>x</p>",
	"<META NAME=\"COLOR-SCHEME\" CONTENT=\"DARK\"><p style=\"color:red\">x</p>",
	"<meta content=\"dark\" name=\"color-scheme\"><font color=red>x</font>",
	"<meta name=x content=y>color-scheme dark<meta><font color=red>x</font>",
	"<p>&lt;meta name=color-scheme content=dark&gt;</p><font color=red>x</font>",
	"<style>body{color-scheme : dark}</style><font color=red>x</font>",
	"<style>@media(prefers-color-scheme:dark){a{b:c}}</style><font color=red>x</font>",
	"<style>a{color-scheme:light}</style><font color=red>x</font>",
	"<td bgcolor=red>x</td>",
	"<table><tr><td bgcolor=\"\">x</td></tr></table>",
	"<p color=red>p color attr</p><font color=\"\">empty font colour</font>",
	"<span style=\"color: transparent\">t</span><span style=\"background: none\">n</span><span style=\"background: INHERIT !important\">i</span>",
	// text conversion edge cases
	"<p>one</p><p>two</p><div>three<div>four</div></div><h1>h</h1><h6>h6</h6><blockquote>bq</blockquote><pre>pre</pre><table><tr><td>a</td><td>b</td></tr><tr><td>c</td></tr></table>",
	"<ul><li>a<li>b</ul><ol><li>c</li><li>d</li></ol>text<li>e",
	"<head><title>t</title></head>body <script>s</script><style>st</style><SCRIPT>S</SCRIPT>end",
	"<script>unterminated",
	"a < b > c",
	"<b",
	"a\u00a0\u00a0b\t\tc\n\nd   e",
	"&#x26;lt; &#38;amp; &#60;b&#62; &#X41; &#65 &#xZZ; &#99999999; &#xD800;",
	"&amp;amp; &;lt; &verylongentityname; &nbsp&nbsp;",
	"<br/><br /><BR>",
	"<li>first</li>",
	"<p>   leading and trailing   </p>",
	"<div>\n  <p>\n    nested\n  </p>\n</div>",
	"<p>a<br>\n<br>\n<br>b</p>",
	"<img alt=\"x\">only an image",
	"<a href=\"https://x.test\">link text</a> after",
	"< p>not a tag</ p>",
	"<p>emoji 😀 and CJK 漢字 and RTL שלום</p>",
	"<p>tab\there</p>",
	"\ufeffBOM at start",
	strings.Repeat("<div>", 600) + "deep" + strings.Repeat("</div>", 600),
	strings.Repeat("<b>", 300) + "bold",
	strings.Repeat("<a href=\"https://x.test\">", 50) + "nested a",
	strings.Repeat("<table><tr><td>", 40) + "t",
	"<blockquote>" + strings.Repeat("<blockquote>", 30) + "deep quote",
	// SVG animations: removed, but ammonia runs the attribute filter over the values they would set
	"<svg><rect><animate attributeName=\"style\" values=\"color:red;x\"></animate></rect></svg><p>x</p>",
	"<svg><animate attributeName=\"bgcolor\" from=\"red\" to=\"blue\"></animate></svg><p>x</p>",
	"<img id=t src=\"cid:logo@example.com\"><svg><animate href=\"#t\" attributeName=\"src\" values=\"https://tracker.test/a.png;//t.test/b.png\"></animate></svg>",
	"<img id=t><img id=t><svg><set href=\"#t\" attributeName=\"src\" to=\"https://tracker.test/a.png\"></set></svg>",
	"<font id=f><svg><animateColor xlink:href=\"#f\" attributeName=\"color\" from=\"red\"></animateColor></svg></font>",
	"<svg><animateMotion attributeName=\"style\" values=\"background:#fff\" href=\"x\"></animateMotion></svg>",
	"<div><svg><animateTransform attributeName=\"style\" from=\"color:#333\"></animateTransform></svg></div>",
	"<svg><animate style=\"color:red\" bgcolor=x></animate></svg>",
	"<marquee bgcolor=red>m</marquee><blink style=\"color:blue\">b</blink><iframe src=\"https://tracker.test/x.png\"></iframe>",
	"<image src=\"https://tracker.test/i.png\"><svg><image src=\"https://tracker.test/s.png\" href=x></image></svg>",
	// customizable select
	"<select><option selected><b>one</b></option><button><selectedcontent></selectedcontent></button></select>",
	"<select><button><selectedcontent></selectedcontent></button><option selected><img src=\"https://t.test/o.png\">opt</option></select>",
	"<div><select><option>a<option selected>b<i>c</i></select></div>",
	// newline after pre, listing and textarea; self-closing after unquoted values
	"<pre></>\nx</pre>",
	"<pre>&#10x</pre>",
	"<pre>&#10;x</pre>",
	"<pre>&NewLine;x</pre>",
	"<pre>&#x0A;x</pre>",
	"<pre>&#x000a;x</pre>",
	"<pre>&#0010;x</pre>",
	"<pre>\nx</pre>",
	"<pre>&#13;x</pre>",
	"<textarea>&#10x</textarea>",
	"<svg><g =x/><text>t</text></svg><b>b</b>",
	"<svg><g a=/><text>t</text></svg>",
	"<svg><g a=\"x\"/><text>t</text></svg><b>b</b>",
	"<svg><g a/ ><text>t</text></svg>",
	"<listing></x>\ny</listing>",
	"<textarea>\nx</textarea>",
	"<textarea>\r\nx</textarea>",
	"<textarea>&#10;x</textarea>",
	"<textarea></x>\ny</textarea>",
	"<textarea>\n\nx</textarea>",
	"<pre>\n\nx</pre>",
	"<pre>\x00\nx</pre>",
	"<pre><!---->\nx</pre>",
	"<pre><!DOCTYPE x>\nx</pre>",
	"<pre>&#10</pre>",
	"<pre>&#10;</pre>",
	"<pre>\n</pre>",
	"<pre/>\nx",
	"<listing>&NewLine;x</listing>",
	"<pre>&newline;x</pre>",
	// quote and forward escaping
	"\"quoted\" & <tagged> 'apos'",
	"line1\nline2\n\nline4",
	"   \n\t  ",
	"<p></p>",
}

// urlMatrix crosses link and image attributes with URL shapes.
func urlMatrix() []string {
	urls := []string{
		"https://x.test/a", "http://x.test/a", "HTTPS://X.TEST", "//x.test/a", "/abs", "rel/path", "../up", "#f", "?q=1", "",
		"mailto:a@x.test", "cid:logo@example.com", "cid:missing@x", "data:image/png;base64,AA==", "data:text/html,x",
		"javascript:alert(1)", "JaVaScRiPt:alert(1)", " javascript:alert(1)", "java\tscript:alert(1)", "java&#x0A;script:alert(1)",
		"java&#0;script:alert(1)", "&#x6A;avascript:alert(1)", "javascript&#58;alert(1)", "vbscript:x", "livescript:x",
		"tel:123", "ftp://x.test", "sms:1", "xmpp:a@b", "webcal://x.test", "urn:isbn:1", "about:blank", "blob:https://x.test/1",
		"http://", "http://x.test:65536", "http://[::1]:8080/a", "http://1.2.3.4/", "http://256.1.1.1/", "https://x.test/%zz",
		"https://x.test/a\"b", "https://x.test/a'b", "https://x.test/a<b>", "https://x.test/a&amp;b", "https://x.test/a&b",
		"\u00a0https://x.test", "https://x.test\u3000", "https://例え.テスト/", "https://xn--r8jz45g.xn--zckzah/", "http://x_y.test",
	}
	var out []string
	for i, u := range urls {
		quoted := strings.ReplaceAll(u, "\"", "&quot;")
		out = append(out, fmt.Sprintf("<a href=\"%s\">a%d</a><img src=\"%s\" alt=i%d><blockquote cite=\"%s\">q</blockquote><a href=\"%s\" target=x rel=y title=t>b</a>", quoted, i, quoted, i, quoted, quoted))
	}
	return out
}

// cssMatrix puts CSS snippets into a style element and a style attribute.
func cssMatrix() []string {
	css := []string{
		"color:red", "color:red;background:url(x)", "background:URL(x)", "background:u\\rl(x)", "background:\\75rl(x)",
		"background:ur\\l(x)", "a:\\000075rl(x)", "a:\\0000075rl(x)", "a:\\75\nrl(x)", "background:u/**/rl(x)",
		"background:image(x)", "background:-webkit-image-set(x 1x)", "a:src(x)", "a:attr(x)", "width:expression(1)",
		"width:EXPRESSION(1)", "x:javascript:y", "-moz-binding:x", "behavior:x", "@import 'x'", "@namespace x",
		"@font-face{a:b}", "@media screen{p{color:red}}", "@supports (display:grid){p{color:red}}", "p{color:red}}}",
		"}}{{", "a{b:c", "a{b:url(x)", "@media x{a{b:url(x)}c{d:e}}", "a;b;c", ";;;", "color:red !important",
		"/* a */color:red/* b */", "/* unclosed", "a:b/*", "*/color:red", "a:'\\'url(x)'", "a:\"url(x)\"",
		"a:\\", "a:\\\\", "a:\\\r\nb", "a:\\\fb", "a:\\g", "a:\\ffffff", "a:\\10ffff", "a:\\110000", "a:\\0", "a:\\d800",
		"a:\\41 \\42", "a:\\41  b", "a:<b", "a:b\x7fc", "a:b\u0085c", "color:#fff", "background:#000",
		"background-color:rgba(0,0,0,0)", "color:INITIAL", "color:unset", "color:", "COLOR:RED", " color : red ",
		"font:12px/1 Arial", "-webkit-text-fill-color:currentcolor", "background:none!important", "background: transparent !important",
	}
	var out []string
	for _, c := range css {
		attr := strings.NewReplacer("&", "&amp;", "\"", "&quot;").Replace(c)
		out = append(out, "<style>"+c+"</style><p style=\""+attr+"\">x</p>")
	}
	return out
}

// html5lib returns every #data section of the html5lib tree-construction tests.
func html5lib() []tcase {
	out, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		panic(err)
	}
	root := filepath.Join(strings.TrimSpace(string(out)), "golang.org/x/net@v0.62.0/html/testdata/html5lib-tests/tree-construction")
	files, err := filepath.Glob(filepath.Join(root, "*.dat"))
	if err != nil || len(files) == 0 {
		panic(fmt.Sprintf("no html5lib tests in %s", root))
	}
	sort.Strings(files)
	var cases []tcase
	for _, file := range files {
		f, err := os.Open(file)
		if err != nil {
			panic(err)
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		var data []string
		inData := false
		index := 0
		flush := func() {
			if data != nil {
				cases = append(cases, tcase{
					Name: fmt.Sprintf("html5lib/%s/%03d", strings.TrimSuffix(filepath.Base(file), ".dat"), index),
					HTML: strings.Join(data, "\n"),
				})
				index++
			}
			data = nil
		}
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case line == "#data":
				flush()
				inData = true
				data = []string{}
			case strings.HasPrefix(line, "#") && inData:
				inData = false
			case inData:
				data = append(data, line)
			}
		}
		flush()
		f.Close()
	}
	return cases
}

func main() {
	var cases []tcase
	for i, html := range crafted {
		cases = append(cases, tcase{Name: fmt.Sprintf("crafted/%03d", i), HTML: html})
	}
	for i, html := range urlMatrix() {
		cases = append(cases, tcase{Name: fmt.Sprintf("url/%03d", i), HTML: html})
	}
	for i, html := range cssMatrix() {
		cases = append(cases, tcase{Name: fmt.Sprintf("css/%03d", i), HTML: html})
	}
	docs, _ := filepath.Glob(filepath.Join(dir, "docs", "*.html"))
	sort.Strings(docs)
	for _, doc := range docs {
		data, err := os.ReadFile(doc)
		if err != nil {
			panic(err)
		}
		cases = append(cases, tcase{Name: "docs/" + filepath.Base(doc), HTML: string(data)})
	}
	cases = append(cases, html5lib()...)
	count := 1500
	if env := os.Getenv("FUZZ_CASES"); env != "" {
		count, _ = strconv.Atoi(env)
	}
	seed := uint64(1)
	if env := os.Getenv("FUZZ_SEED"); env != "" {
		seed, _ = strconv.ParseUint(env, 10, 64)
	}
	for i, html := range fuzz(count, seed) {
		cases = append(cases, tcase{Name: fmt.Sprintf("fuzz/%d/%04d", seed, i), HTML: html})
	}
	for i, html := range fuzzTokens(count/2, seed) {
		cases = append(cases, tcase{Name: fmt.Sprintf("tok/%d/%04d", seed, i), HTML: html})
	}
	for i, html := range fuzzAttributes(count/2, seed) {
		cases = append(cases, tcase{Name: fmt.Sprintf("attr/%d/%04d", seed, i), HTML: html})
	}
	out := "cases.json"
	if env := os.Getenv("CASES_OUT"); env != "" {
		out = env
	}
	write(out, cases)

	write("misc.json", map[string]any{
		"csp": [][3]string{
			{"r4nd0mN0nce", "https://orbit.test", "https://app.orbit.test"},
			{"n;x", "https://a.test; script-src *", "https://b.test, *"},
			{"r4nd0mN0nce", "", "'self'"},
			{"", "  ", ""},
			{"a b\"c'd<e>", "https://a.test\thttps://b.test\nhttps://c.test\r\x00https://d.test\x7f", "https://x.test\u0085y"},
			{"ÄÖÜ+/=-_", "https://a.test,,https://b.test;;", " 'self'  https://x.test "},
		},
		"dates":  []int64{0, -1, 1, 86399, 86400, 1_794_000_000, 951_782_400, 4_107_542_400, -62_135_596_800, 253_402_300_799, -86_400 * 365 * 2000},
		"nonces": []string{"r4nd0mN0nce", "abc\"><img src=x onerror=alert(1)>", "", "é漢字", "a+b/c=d-e_f"},
	})
}

// fuzz builds random tag soup from the parts that matter to the sanitizer: tags of every insertion mode and
// namespace, allowed and forbidden attributes, URLs, CSS, entities, comments and broken markup.
func fuzz(count int, seed uint64) []string {
	rng := rand.New(rand.NewPCG(seed, 0x6f72626974))
	tags := strings.Fields("a b i p div span font center table tr td th tbody thead tfoot caption col colgroup ul ol li " +
		"dl dt dd img br hr wbr area map form input button select option optgroup selectedcontent textarea script style " +
		"title noscript iframe xmp noembed noframes plaintext template svg math mi mo mn ms mtext mglyph malignmark " +
		"annotation-xml foreignObject desc animate set animateColor html head body frameset frame meta link base pre " +
		"listing h1 h2 blockquote nobr s u em strong code rt rp ruby details summary dialog object embed param video " +
		"source image isindex marquee applet keygen custom-x search main q del ins abbr bdo data time sub sup")
	attrs := strings.Fields("href src style class id title lang dir bgcolor color face size width height align valign " +
		"target rel onclick onerror srcset attributeName values from to encoding xlink:href action data cite alt " +
		"border nowrap colspan rowspan start type name hreflang summary scope")
	values := []string{
		"https://x.test/a?b=1&c=2", "http://x.test", "//x.test/i.png", "/rel", "cid:logo@example.com", "cid:a%40b",
		"cid:missing", "data:image/png;base64,AA==", "data:text/html,<b>", "javascript:alert(1)", "java&#9;script:x",
		" JAVASCRIPT:x", "mailto:a@x.test", "tel:1", "http://", "http://[::1", "http://a b", "#x", "?", "",
		"color:red", "background:url(x)", "color:transparent", "x:expression(1)", "a{b:c}", "@import 'x'",
		"text/html", "application/xhtml+xml", "fill", "style", "bgcolor", "src", "href", "red", "#fff", "_blank",
		"noopener", "a\"b", "a'b", "a&amp;b", "a&b", "&quot;", "\u00a0", "x y z", "<script>", "</style>", "`",
	}
	texts := []string{
		"text", " ", "\n", "\t", "\r\n", "&amp;", "&lt;", "&gt;", "&nbsp;", "\u00a0", "&copy", "&notit;", "&#0;",
		"&#x80;", "&#xD800;", "&#128512;", "<", ">", "&", "\"", "'", "=", "/", "<!-- c -->", "<!--", "-->", "--!>",
		"<![CDATA[x]]>", "]]>", "<!DOCTYPE html>", "<?pi?>", "</", "</>", "<>", "< b>", "\x00", "\u2028", "😀",
		"漢字", "On Mon, Ann wrote:", "> quoted", "color-scheme: dark", "url(x)", "<meta name=color-scheme content=dark>",
	}
	pick := func(list []string) string { return list[rng.IntN(len(list))] }
	var out []string
	for range count {
		var b strings.Builder
		for range 3 + rng.IntN(30) {
			switch rng.IntN(10) {
			case 0, 1, 2, 3:
				tag := pick(tags)
				if rng.IntN(8) == 0 {
					tag = strings.ToUpper(tag)
				}
				b.WriteString("<" + tag)
				for range rng.IntN(4) {
					b.WriteString(" " + pick(attrs))
					switch rng.IntN(5) {
					case 0:
					case 1:
						b.WriteString("=" + strings.NewReplacer(" ", "", ">", "", "\"", "", "'", "").Replace(pick(values)))
					case 2:
						b.WriteString("='" + strings.ReplaceAll(pick(values), "'", "&#39;") + "'")
					default:
						b.WriteString("=\"" + strings.ReplaceAll(pick(values), "\"", "&quot;") + "\"")
					}
				}
				if rng.IntN(10) == 0 {
					b.WriteString("/")
				}
				b.WriteString(">")
			case 4, 5:
				b.WriteString("</" + pick(tags) + ">")
			default:
				b.WriteString(pick(texts))
			}
		}
		out = append(out, b.String())
	}
	return out
}

// fuzzTokens builds random strings from markup fragments, for the tokenizer: raw text elements, comments, CDATA,
// character references with and without semicolons, NULs, line breaks and broken tags.
func fuzzTokens(count int, seed uint64) []string {
	rng := rand.New(rand.NewPCG(seed, 0x746f6b656e))
	parts := []string{
		"<", ">", "/", "!", "-", "--", "?", "&", "#", ";", "x", "a", "b", "=", "\"", "'", " ", "\t", "\n", "\r",
		"\r\n", "\x00", "\f", "<style>", "</style>", "</style", "<STYLE>", "<script>", "</script>", "<textarea>",
		"</textarea>", "<title>", "</title>", "<xmp>", "</xmp>", "<plaintext>", "<noscript>", "</noscript>",
		"<iframe>", "</iframe>", "<noembed>", "<noframes>", "<!--", "-->", "--!>", "<!-->", "<![CDATA[", "]]>",
		"&amp", "&amp;", "&lt;", "&#", "&#x", "&#X", "1", "0", "9", "f", "A", "D800", "110000", "&notin", "&not",
		"&nbsp", "&NewLine;", "<svg>", "</svg>", "<math>", "<mtext>", "<b>", "</b>", "<p>", "<pre>", "<listing>",
		"<table>", "<td>", "<tr>", "<img src=", "<a href=", " style=", " title=", " href=", "</a>", "\u00a0",
		"é", "😀", "<!DOCTYPE html>", "<?x", "</ x>", "</>", "<3", "<a/b>", "<a\tb=c>", "<font color=", "url(",
	}
	var out []string
	for range count {
		var b strings.Builder
		for range 5 + rng.IntN(55) {
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		out = append(out, b.String())
	}
	return out
}

// fuzzAttributes builds tags whose attribute names and values are random strings of markup characters and
// character references (named with and without semicolons, numeric, legacy), in elements whose attributes stay.
func fuzzAttributes(count int, seed uint64) []string {
	rng := rand.New(rand.NewPCG(seed, 0x61747472))
	tags := []string{"a", "p", "img", "td", "font", "blockquote", "table", "div", "span", "q", "ol", "title", "textarea", "svg", "math"}
	names := []string{"title", "href", "src", "alt", "lang", "dir", "class", "style", "color", "cite", "start", "width", "bgcolor", "align", "xlink:href", "xml:lang", "xmlns", "xmlns:xlink", "definitionurl", "viewbox"}
	parts := []string{
		"a", "B", "1", " ", "\t", "\n", "\r", "\x00", "\"", "'", "=", "<", ">", "/", "`", "&", "#", ";", "x",
		"&amp", "&amp;", "&AMP", "&lt", "&gt;", "&quot", "&copy", "&copy=", "&copyx", "&not", "&notit;", "&notin;",
		"&nbsp", "&nbsp;", "&#", "&#x", "&#0;", "&#9;", "&#10;", "&#13;", "&#128;", "&#x9F;", "&#xD800;", "&#xFFFE;",
		"&#x10FFFF;", "&#x110000;", "&#99999999999;", "&#65", "&#x41", "&ampx", "&lang;", "&rang;", "&NotEqualTilde;",
		"\u00a0", "é", "😀", "javascript:", "https://x.test/", "cid:", "data:image/png,", "url(", "color:red", "--", "-->",
	}
	piece := func(n int) string {
		var b strings.Builder
		for range n {
			b.WriteString(parts[rng.IntN(len(parts))])
		}
		return b.String()
	}
	var out []string
	for range count {
		var b strings.Builder
		for range 1 + rng.IntN(4) {
			tag := tags[rng.IntN(len(tags))]
			b.WriteString("<" + tag)
			for range 1 + rng.IntN(3) {
				name := names[rng.IntN(len(names))]
				if rng.IntN(5) == 0 {
					name += piece(1)
				}
				b.WriteString(" " + name)
				switch rng.IntN(4) {
				case 0:
					b.WriteString("=" + piece(1+rng.IntN(4)))
				case 1:
					b.WriteString("='" + piece(1+rng.IntN(6)) + "'")
				default:
					b.WriteString("=\"" + piece(1+rng.IntN(6)) + "\"")
				}
			}
			b.WriteString(">" + piece(rng.IntN(4)))
		}
		out = append(out, b.String())
	}
	return out
}

func write(name string, value any) {
	data, err := json.MarshalIndent(value, "", " ")
	if err != nil {
		panic(err)
	}
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, name)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		panic(err)
	}
	fmt.Fprintf(os.Stderr, "wrote %s\n", name)
}
