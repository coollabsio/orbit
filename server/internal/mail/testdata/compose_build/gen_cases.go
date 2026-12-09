//go:build ignore

// gen_cases writes cases.json, the inputs of the BuildMessage golden corpus:
//
//	go run ./server/internal/mail/testdata/compose_build/gen_cases.go
//
// Then rebuild the goldens with the Rust generator (see compose_build_golden_test.go).
package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type addr struct {
	Name    *string `json:"name"`
	Address string  `json:"address"`
}

type file struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	BytesB64    string `json:"bytes_b64"`
	Kind        string `json:"kind"`
	ContentID   string `json:"content_id,omitempty"`
}

type composed struct {
	MessageID    string      `json:"message_id"`
	Date         int64       `json:"date"`
	From         addr        `json:"from"`
	To           []addr      `json:"to"`
	Cc           []addr      `json:"cc"`
	ReplyTo      *addr       `json:"reply_to"`
	Subject      string      `json:"subject"`
	InReplyTo    *string     `json:"in_reply_to"`
	References   []string    `json:"references"`
	HTML         string      `json:"html"`
	Text         string      `json:"text"`
	Files        []file      `json:"files"`
	ExtraHeaders [][2]string `json:"extra_headers"`
}

type testCase struct {
	Name     string   `json:"name"`
	Composed composed `json:"composed"`
}

func str(s string) *string { return &s }

func named(name, address string) addr { return addr{Name: str(name), Address: address} }
func bare(address string) addr        { return addr{Address: address} }

func base() composed {
	return composed{
		MessageID:    "<m1@orbit.test>",
		Date:         1_794_000_000,
		From:         named("Ann", "ann@orbit.test"),
		To:           []addr{bare("bob@example.com")},
		Cc:           []addr{},
		Subject:      "Hello",
		References:   []string{},
		HTML:         "<p>Hi <b>there</b></p>",
		Text:         "Hi there",
		Files:        []file{},
		ExtraHeaders: [][2]string{},
	}
}

func mkfile(name, contentType string, data []byte, kind string) file {
	return file{Filename: name, ContentType: contentType, BytesB64: base64.StdEncoding.EncodeToString(data), Kind: kind}
}

func inline(name, contentType string, data []byte, cid string) file {
	f := mkfile(name, contentType, data, "inline")
	f.ContentID = cid
	return f
}

// pseudo is a deterministic byte source (xorshift).
func pseudo(n int, seed uint64) []byte {
	out := make([]byte, n)
	x := seed | 1
	for i := range out {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		out[i] = byte(x)
	}
	return out
}

func allBytes() []byte {
	b := make([]byte, 256)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

var png = []byte{1, 2, 3, 4}

func main() {
	var cases []testCase
	add := func(name string, edit func(c *composed)) {
		c := base()
		edit(&c)
		// Empty lists, not null: the Rust side reads them as Vec.
		c.To = append([]addr{}, c.To...)
		c.Cc = append([]addr{}, c.Cc...)
		c.References = append([]string{}, c.References...)
		c.Files = append([]file{}, c.Files...)
		c.ExtraHeaders = append([][2]string{}, c.ExtraHeaders...)
		cases = append(cases, testCase{name, c})
	}

	// The inputs of crates/mail/tests/compose.rs.
	add("rs_base", func(c *composed) {})
	add("rs_reply_headers", func(c *composed) { c.InReplyTo = str("<p@x>"); c.References = []string{"<a@x>"} })
	add("rs_inline_image", func(c *composed) { c.Files = append(c.Files, inline("logo.png", "image/png", png, "img1")) })
	add("rs_forward_rfc822", func(c *composed) {
		c.Files = append(c.Files, mkfile("Original.eml", "message/rfc822", []byte("From: a@b.c\r\nSubject: Old\r\n\r\nbody\r\n"), "message"))
	})
	add("rs_attachment", func(c *composed) { c.Files = append(c.Files, mkfile("a.png", "image/png", png, "attachment")) })
	add("rs_non_ascii", func(c *composed) {
		c.From = named("Zoë", "zoe@orbit.test")
		c.Subject = "日本語"
		c.Files = append(c.Files, mkfile("日本語.pdf", "image/png", png, "attachment"))
	})
	add("rs_err_subject_crlf", func(c *composed) { c.Subject = "a\r\nBcc: x@y" })
	add("rs_err_extra_lf", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-A", "v\nBcc: x@y"}} })
	add("rs_err_to_name_crlf", func(c *composed) { c.To = []addr{named("a\r\nBcc: x", "b@c.d")} })
	add("rs_bcc_only", func(c *composed) { c.To = nil; c.Cc = nil })
	add("rs_extra_list_unsubscribe", func(c *composed) {
		c.ExtraHeaders = [][2]string{{"List-Unsubscribe", "<mailto:u@orbit.test>"}}
	})
	for _, name := range []string{"Bcc", "message-id", "DKIM-Signature", "Return-Path", "from", "TO", "cc", "SUBJECT",
		"date", "in-reply-to", "References", "reply-to", "Mime-Version", "content-type", "CONTENT-TRANSFER-ENCODING", "sender"} {
		add("rs_reserved_"+name, func(c *composed) { c.ExtraHeaders = [][2]string{{name, "x"}} })
	}
	for i, bad := range []string{"nobody", "@example.com", "bob@", "a@b@c", "a b@c.d", "<a@b.c>", "a,b@c.d", "a@b.c ", "a@b>", ""} {
		add(fmt.Sprintf("rs_bad_to_%d", i), func(c *composed) { c.To = []addr{bare(bad)} })
	}

	// Display names, in From and in a To list.
	names := []string{
		"", "Ann", `Ann "The" Smith`, "Doe, John", `back\slash`, "(paren) name", "O'Brien", "a.b", "Zoë",
		"José García", "😀 Emoji Fan", "日本語の名前", "Привет, мир", "name=with?equals", "trailing space ",
		"  ", " leading", "multiple   spaces", strings.Repeat("x", 60), strings.Repeat("Long Name ", 10),
		strings.Repeat("Ünïcödé ", 10), strings.Repeat("日本", 30), strings.Repeat("é", 40), "abc_def",
		`quote"only`, `\\`, "semi;colon:<angle>@at", strings.Repeat("Word ", 14) + "End",
		strings.Repeat("a", 75), strings.Repeat("ab ", 30), "Ann 😀", "naïve café résumé",
		strings.Repeat("ü", 30) + " " + strings.Repeat("a", 30), "Ann Lee", "x​y",
		`"quoted"`, strings.Repeat(`"`, 40), "a" + strings.Repeat(" ", 70) + "b",
	}
	for i, name := range names {
		add(fmt.Sprintf("name_from_%02d", i), func(c *composed) { c.From = named(name, "sender@orbit.test") })
		add(fmt.Sprintf("name_to_%02d", i), func(c *composed) {
			c.To = []addr{named("First", "first@example.com"), named(name, "second.person@example.com"), bare("third@example.com")}
		})
	}
	for n := 50; n <= 74; n += 2 {
		add(fmt.Sprintf("name_len_%d", n), func(c *composed) { c.From = named(strings.Repeat("n", n), "ann@orbit.test") })
		add(fmt.Sprintf("name_words_len_%d", n), func(c *composed) {
			c.To = []addr{named(strings.Repeat("ab ", n/3)+"z", "bob@example.com")}
		})
	}
	add("from_null_name", func(c *composed) { c.From = addr{Address: "ann@orbit.test"} })
	add("from_long_bare_address", func(c *composed) { c.From = bare(strings.Repeat("l", 70) + "@orbit.test") })
	add("from_bare_address_at_limit", func(c *composed) { c.From = bare(strings.Repeat("l", 59) + "@orbit.test") })
	add("from_bare_address_over_limit", func(c *composed) { c.From = bare(strings.Repeat("l", 60) + "@orbit.test") })

	// Subjects.
	subjects := []string{
		"", "Hello", strings.Repeat("a", 69), strings.Repeat("a", 70), strings.Repeat("a", 71), strings.Repeat("a", 77),
		strings.Repeat("a", 78), strings.Repeat("a", 79), strings.Repeat("word ", 40) + "end", strings.Repeat("x", 200),
		strings.Repeat("?=", 40), "Re: " + strings.Repeat("x", 80), "ends with space ", "  leading", "double  space",
		"日本語", strings.Repeat("日本語", 30), strings.Repeat("Ünïcödé Sübjéct with words ", 3), strings.Repeat("😀", 20),
		"Mixed ASCII " + strings.Repeat("ascii ", 10) + "ü", "a=b?c_d", strings.Repeat("a_b=c ", 20), "Größe",
		strings.Repeat("a", 76) + " ", strings.Repeat("x", 998), strings.Repeat("?", 76), strings.Repeat("é", 10),
		strings.Repeat("é", 25), strings.Repeat("aé", 40), "Re: Fwd: Re: " + strings.Repeat("Ü", 5) + " status update for the week",
		strings.Repeat("ab ", 23) + "abc", strings.Repeat("ab ", 23) + "abcd", strings.Repeat("ab ", 23) + "abcde",
		strings.Repeat(" ", 10), "x y", "€100 – special offer “quoted” ‘single’", strings.Repeat("a", 66) + "é",
		strings.Repeat("ab", 33) + " " + strings.Repeat("é", 30),
	}
	for i, s := range subjects {
		add(fmt.Sprintf("subject_%02d", i), func(c *composed) { c.Subject = s })
	}

	// Recipients.
	add("to_three", func(c *composed) {
		c.To = []addr{bare("a@example.com"), named("Bee", "b@example.com"), named("Sea, Esq.", "c@example.com")}
	})
	add("to_thirty_mixed", func(c *composed) {
		c.To = nil
		for i := 0; i < 30; i++ {
			switch i % 4 {
			case 0:
				c.To = append(c.To, bare(fmt.Sprintf("user%d@example.com", i)))
			case 1:
				c.To = append(c.To, named(fmt.Sprintf("User %d", i), fmt.Sprintf("user%d@example.com", i)))
			case 2:
				c.To = append(c.To, named(fmt.Sprintf("Üser %d", i), fmt.Sprintf("user%d@example.com", i)))
			default:
				c.To = append(c.To, named(fmt.Sprintf("Last, First %d", i), fmt.Sprintf("user%d@example.com", i)))
			}
		}
	})
	add("cc_ten", func(c *composed) {
		for i := 0; i < 10; i++ {
			c.Cc = append(c.Cc, named(fmt.Sprintf("Copy %d", i), fmt.Sprintf("copy%d@example.org", i)))
		}
	})
	add("cc_only", func(c *composed) { c.To = nil; c.Cc = []addr{bare("c@example.com"), named("Dee", "d@example.com")} })
	add("reply_to_named", func(c *composed) { r := named("Support Team", "support@orbit.test"); c.ReplyTo = &r })
	add("reply_to_bare", func(c *composed) { r := bare("support@orbit.test"); c.ReplyTo = &r })
	add("reply_to_unicode", func(c *composed) { r := named("Équipe d'assistance", "support@orbit.test"); c.ReplyTo = &r })
	add("to_long_addresses", func(c *composed) {
		c.To = []addr{bare(strings.Repeat("l", 60) + "@example.com"), named("Long", strings.Repeat("m", 70)+"@example.com")}
	})
	add("to_single_bare_long", func(c *composed) { c.To = []addr{bare(strings.Repeat("q", 80) + "@example.com")} })
	add("to_unicode_address", func(c *composed) { c.To = []addr{bare("jörg@exämple.com")} })

	// Message IDs.
	add("in_reply_to_spaces", func(c *composed) { c.InReplyTo = str("  <p@x>  ") })
	add("in_reply_to_double_brackets", func(c *composed) { c.InReplyTo = str("<<p@x>>") })
	add("in_reply_to_no_brackets", func(c *composed) { c.InReplyTo = str("p@x") })
	add("in_reply_to_long", func(c *composed) { c.InReplyTo = str("<" + strings.Repeat("i", 120) + "@example.com>") })
	add("message_id_long", func(c *composed) { c.MessageID = "<" + strings.Repeat("m", 100) + "@orbit.test>" })
	add("message_id_nbsp_inside", func(c *composed) { c.MessageID = "<a b@orbit.test>" })
	for _, n := range []int{1, 2, 5, 20, 40} {
		add(fmt.Sprintf("references_%d", n), func(c *composed) {
			for i := 0; i < n; i++ {
				c.References = append(c.References, fmt.Sprintf("<ref-%d-%s@mail.example.com>", i, strings.Repeat("r", i%7*5)))
			}
		})
	}
	add("references_long_ids", func(c *composed) {
		c.References = []string{"<" + strings.Repeat("a", 90) + "@x>", "<b@x>", "<" + strings.Repeat("c", 70) + "@x>"}
	})

	// Extra headers.
	add("extra_long_words", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-Long", strings.Repeat("lorem ipsum ", 100)}} })
	add("extra_long_no_space", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-NoSpace", strings.Repeat("x", 200)}} })
	add("extra_empty_value", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-Empty", ""}} })
	add("extra_unicode_value", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-Unicode", "héllo wörld 日本"}} })
	add("extra_lower_name", func(c *composed) { c.ExtraHeaders = [][2]string{{"x-lower", "v"}} })
	add("extra_long_name", func(c *composed) {
		c.ExtraHeaders = [][2]string{{"X-" + strings.Repeat("N", 88), "value with some words in it"}}
	})
	add("extra_name_76", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-" + strings.Repeat("N", 74), "v"}} })
	add("extra_name_76_empty", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-" + strings.Repeat("N", 74), ""}} })
	add("extra_name_80_words", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-" + strings.Repeat("N", 78), "a b c"}} })
	add("extra_spaces", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-Spaces", "  lead and trail  "}} })
	add("extra_space_runs", func(c *composed) {
		c.ExtraHeaders = [][2]string{{"X-Multi", strings.Repeat("a   b    c ", 12)}}
	})
	add("extra_several", func(c *composed) {
		c.ExtraHeaders = [][2]string{{"List-Id", "<list.orbit.test>"}, {"Auto-Submitted", "auto-generated"}, {"X-Orbit", "1"}}
	})
	for _, n := range []int{68, 69, 70, 71} {
		add(fmt.Sprintf("extra_exact_%d", n), func(c *composed) {
			c.ExtraHeaders = [][2]string{{"X-Exact", strings.Repeat("e", n-10) + " " + strings.Repeat("f", 9)}}
		})
	}
	add("to_undisclosed_with_extra", func(c *composed) {
		c.To = nil
		c.ExtraHeaders = [][2]string{{"X-A", "b"}}
	})

	// Bodies: the same set for the text and the HTML part.
	bodies := []string{
		"", "Hello", "line\r\nline\r\n", "lf\nonly\n", "cr\ronly\r", "a\r\nb\nc\rd", strings.Repeat("a", 76),
		strings.Repeat("a", 77), strings.Repeat("a", 78), strings.Repeat("a", 100), strings.Repeat("b", 1000),
		strings.Repeat("word ", 400), "From me\n.dot\nFrom you\r\n.\r\n", "trail  \nb\t\nc \r\nd", "ends with space ",
		"ends with tab\t", "Grüße aus Köln\n", strings.Repeat("日本語のテキスト。", 30), strings.Repeat("=", 50),
		"\x00\x01\x02\x1b[31mred\x1b[0m\x7f", strings.Repeat("plain ascii text line\r\n", 60) + "é at the end",
		strings.Repeat("a=b ", 300) + "ü", strings.Repeat("x", 74) + "=" + strings.Repeat("y", 10),
		strings.Repeat("é", 100), strings.Repeat("ab é\n", 50), strings.Repeat("x", 80) + "\n" + strings.Repeat("y", 77) + "\r\n",
		strings.Repeat("y", 77) + "\n", "\n", "\r\n", " ", "\t", strings.Repeat("z", 2000) + "\n",
		strings.Repeat("Grüß ", 300), "a\nb\n" + strings.Repeat("c", 78), strings.Repeat("=\n", 40),
		strings.Repeat("line with trailing space \r\n", 3), "\r", strings.Repeat("a", 74) + "ü" + strings.Repeat("b", 74),
		strings.Repeat("a", 73) + "€€", strings.Repeat(" ", 30),
	}
	for i, b := range bodies {
		add(fmt.Sprintf("text_%02d", i), func(c *composed) { c.Text = b })
		add(fmt.Sprintf("html_%02d", i), func(c *composed) { c.HTML = b })
	}

	// Attachments.
	attachments := []file{
		mkfile("all.bin", "application/octet-stream", allBytes(), "attachment"),
		mkfile("empty.bin", "application/octet-stream", nil, "attachment"),
		mkfile("one.bin", "application/octet-stream", []byte{0xff}, "attachment"),
		mkfile("57.bin", "application/octet-stream", pseudo(57, 1), "attachment"),
		mkfile("58.bin", "application/octet-stream", pseudo(58, 2), "attachment"),
		mkfile("big.bin", "application/octet-stream", pseudo(5000, 3), "attachment"),
		mkfile("crlf.txt", "text/plain", []byte("hello\r\nworld\r\n"), "attachment"),
		mkfile("lf.txt", "text/plain", []byte("hello\nworld\n"), "attachment"),
		mkfile("long.txt", "text/plain", []byte(strings.Repeat("long line ", 20)+"\r\n"), "attachment"),
		mkfile("utf8.txt", "text/plain", []byte("Grüße\r\naus Köln\r\n"), "attachment"),
		mkfile("utf8-heavy.txt", "text/plain", []byte(strings.Repeat("日本語", 40)), "attachment"),
		mkfile("trail.txt", "text/plain", []byte("ends with space "), "attachment"),
		mkfile("trail-tab.txt", "text/plain", []byte("a=b\tc\r\nends with tab\t"), "attachment"),
		mkfile("data.csv", "text/csv", []byte("a,b,c\r\n1,2,=SUM(A1)\r\n"), "attachment"),
		mkfile("cr.txt", "text/plain", []byte("a\rb\rc"), "attachment"),
		mkfile("empty.txt", "text/plain", nil, "attachment"),
		mkfile("upper.txt", "Text/Plain", []byte("hello\r\n"), "attachment"),
		mkfile("latin1.txt", "text/plain; charset=iso-8859-1", []byte("caf\xe9\r\n"), "attachment"),
		mkfile("odd.bin", "application/x-ü", png, "attachment"),
		mkfile("longtype.bin", "application/vnd."+strings.Repeat("very-long-", 10)+"type", png, "attachment"),
		mkfile("notype.bin", "", png, "attachment"),
		mkfile("", "application/octet-stream", png, "attachment"),
		mkfile("my fíle.txt", "text/plain", []byte("x"), "attachment"),
		mkfile(strings.Repeat("long file name ", 7)+".txt", "application/pdf", png, "attachment"),
		mkfile(strings.Repeat("n", 120)+".pdf", "application/pdf", png, "attachment"),
		mkfile(strings.Repeat("ü", 40)+".pdf", "application/pdf", png, "attachment"),
		mkfile(strings.Repeat("日本語", 20)+".pdf", "application/pdf", png, "attachment"),
		mkfile(`quote"back\.txt`, "text/plain", []byte("q"), "attachment"),
		mkfile("semi;colon=equals.txt", "text/plain", []byte("s"), "attachment"),
		mkfile("%percent's (1).txt", "text/plain", []byte("p"), "attachment"),
		mkfile("😀 report.pdf", "application/pdf", png, "attachment"),
		mkfile(strings.Repeat("x", 43)+".a", "application/pdf", png, "attachment"),
		mkfile(strings.Repeat("x", 44)+".a", "application/pdf", png, "attachment"),
		mkfile(strings.Repeat("é", 16)+".a", "application/pdf", png, "attachment"),
		mkfile(strings.Repeat("é", 17)+".a", "application/pdf", png, "attachment"),
		mkfile("Original.eml", "message/rfc822", []byte("Subject: ascii\r\n\r\nbody\r\n"), "message"),
		mkfile("Original.eml", "message/rfc822", []byte("Subject: Grüße\r\n\r\nKöln\r\n"), "message"),
		mkfile("Raw.eml", "message/rfc822", []byte("Subject: x\r\n\r\n\xff\xfe binary\r\n"), "message"),
		mkfile("Empty.eml", "message/rfc822", nil, "message"),
		mkfile("Wéird näme.eml", "message/rfc822", []byte("Subject: x\n\nlf only\n"), "message"),
		mkfile("as-text.eml", "text/plain", []byte("Subject: x\n\nlf only\n"), "message"),
	}
	for i, f := range attachments {
		add(fmt.Sprintf("file_%02d", i), func(c *composed) { c.Files = []file{f} })
	}

	// Inline files.
	inlines := []file{
		inline("logo.png", "image/png", png, "img1"),
		inline("logo.png", "image/png", png, "<img1>"),
		inline("logo.png", "image/png", png, "  <logo@orbit>  "),
		inline("logo.png", "image/png", png, strings.Repeat("c", 100)+"@orbit.test"),
		inline("logo.png", "image/png", png, "ïmg@x"),
		inline("note.txt", "text/plain", []byte("inline text\nwith lf\n"), "note"),
		inline("note.txt", "text/plain", []byte(strings.Repeat("Grüße ", 30)), "note2"),
		inline("page.html", "text/html", []byte("<p>x</p>"), "page"),
		inline("日本語.png", "image/png", pseudo(300, 9), "big"),
	}
	for i, f := range inlines {
		add(fmt.Sprintf("inline_%02d", i), func(c *composed) { c.Files = []file{f} })
	}

	// Nesting.
	add("nest_inline_and_attachment", func(c *composed) {
		c.Files = []file{mkfile("a.pdf", "application/pdf", png, "attachment"), inline("i.png", "image/png", png, "i1")}
	})
	add("nest_inline_and_message", func(c *composed) {
		c.Files = []file{inline("i.png", "image/png", png, "i1"), mkfile("m.eml", "message/rfc822", []byte("Subject: m\r\n\r\nb\r\n"), "message")}
	})
	add("nest_many", func(c *composed) {
		c.Files = []file{
			mkfile("a.pdf", "application/pdf", pseudo(100, 4), "attachment"),
			inline("i1.png", "image/png", png, "i1"),
			mkfile("b.txt", "text/plain", []byte("b\r\n"), "attachment"),
			inline("i2.png", "image/png", png, "<i2@orbit>"),
			mkfile("c.eml", "message/rfc822", []byte("Subject: c\r\n\r\nc\r\n"), "message"),
		}
	})
	add("nest_full_message", func(c *composed) {
		r := named("Ann", "ann@orbit.test")
		c.ReplyTo = &r
		c.Cc = []addr{named("Cé", "c@example.com")}
		c.InReplyTo = str("<parent@x>")
		c.References = []string{"<root@x>", "<parent@x>"}
		c.Subject = "Re: Grüße"
		c.ExtraHeaders = [][2]string{{"List-Unsubscribe", "<mailto:u@orbit.test>"}}
		c.Text = "Hallo,\n\ngrüße aus Köln.\n"
		c.HTML = "<p>Hallo,</p><p>grüße aus Köln.</p><img src=\"cid:i1\">"
		c.Files = []file{inline("i.png", "image/png", png, "i1"), mkfile("a.pdf", "application/pdf", png, "attachment")}
	})

	// Length sweeps around the fold limits.
	for n := 55; n <= 85; n += 2 {
		add(fmt.Sprintf("sweep_subject_q_%d", n), func(c *composed) { c.Subject = strings.Repeat("a", n) + "é" })
		add(fmt.Sprintf("sweep_subject_words_q_%d", n), func(c *composed) { c.Subject = strings.Repeat("wo ", n/3) + "é tail" })
		add(fmt.Sprintf("sweep_name_q_%d", n), func(c *composed) {
			c.To = []addr{named("Jörg "+strings.Repeat("x", n-30), "j@example.com"), named(strings.Repeat("y", n), "y@example.com"), bare("z@example.com")}
		})
		add(fmt.Sprintf("sweep_name_ascii_%d", n), func(c *composed) {
			c.Cc = []addr{named(strings.Repeat("ab ", n/3), "a@example.com"), named(strings.Repeat("q", n)+" r", "q@example.com")}
		})
		add(fmt.Sprintf("sweep_filename_ascii_%d", n), func(c *composed) {
			c.Files = []file{mkfile(strings.Repeat("ab ", n/3)+".txt", "application/pdf", png, "attachment")}
		})
		add(fmt.Sprintf("sweep_filename_utf8_%d", n), func(c *composed) {
			c.Files = []file{mkfile(strings.Repeat("a", n-40)+"é"+strings.Repeat("ü", n/8), "application/pdf", png, "attachment")}
		})
		add(fmt.Sprintf("sweep_body_qp_%d", n), func(c *composed) {
			c.Text = strings.Repeat("a", n) + "é" + strings.Repeat("=", n%7) + " \n" + strings.Repeat("b", n+10) + "\t"
		})
		add(fmt.Sprintf("sweep_refs_%d", n), func(c *composed) {
			c.References = []string{"<" + strings.Repeat("r", n-5) + "@x>", "<" + strings.Repeat("s", n/2) + "@x>", "<t@x>"}
		})
	}

	// Dates.
	for _, d := range []int64{0, -1, 951_782_400, 4_102_444_799, 253_402_300_800, -62_135_596_800, -62_167_219_200,
		-62_198_755_200, 1_700_000_000, 1_000_000_000_000} {
		add(fmt.Sprintf("date_%d", d), func(c *composed) { c.Date = d })
	}

	// Errors.
	for i, s := range []string{"tab\there", "del\x7f", "nel\u0085", "nul\x00", "c1\u009f", "esc\x1b"} {
		add(fmt.Sprintf("err_subject_%d", i), func(c *composed) { c.Subject = s })
	}
	for i, id := range []string{"", "<>", "<a b@x>", "<a<b@x>", "  ", "<a@x>\r\n", "<<>>", "a>b@x"} {
		add(fmt.Sprintf("err_message_id_%d", i), func(c *composed) { c.MessageID = id })
	}
	add("err_from_address", func(c *composed) { c.From = bare("nobody") })
	add("err_from_name", func(c *composed) { c.From = named("A\tB", "a@b.c") })
	add("err_from_address_control", func(c *composed) { c.From = bare("a\x01@b.c") })
	add("err_to_address_control", func(c *composed) { c.To = []addr{bare("ok@x.y"), bare("a@b\x7f")} })
	add("err_cc_address", func(c *composed) { c.Cc = []addr{bare("ok@x.y"), bare("bad")} })
	add("err_cc_name", func(c *composed) { c.Cc = []addr{named("x\ny", "c@d.e")} })
	add("err_reply_to", func(c *composed) { r := bare("a@b@c"); c.ReplyTo = &r })
	add("err_in_reply_to_empty", func(c *composed) { c.InReplyTo = str("") })
	add("err_in_reply_to_space", func(c *composed) { c.InReplyTo = str("<a b@x>") })
	add("err_references", func(c *composed) { c.References = []string{"<ok@x>", "<>"} })
	for i, name := range []string{"", "X A", "X:A", "Xé", "X\x7f", "X\tA"} {
		add(fmt.Sprintf("err_extra_name_%d", i), func(c *composed) { c.ExtraHeaders = [][2]string{{name, "v"}} })
	}
	add("err_extra_value_tab", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-A", "a\tb"}} })
	add("err_extra_value_nel", func(c *composed) { c.ExtraHeaders = [][2]string{{"X-A", "a\u0085b"}} })
	add("err_filename", func(c *composed) { c.Files = []file{mkfile("a\nb", "image/png", png, "attachment")} })
	add("err_content_type", func(c *composed) { c.Files = []file{mkfile("a", "image/png\r\n", png, "attachment")} })
	for i, cid := range []string{"", "<>", "a b", "a\tb", "<<"} {
		add(fmt.Sprintf("err_content_id_%d", i), func(c *composed) { c.Files = []file{inline("a.png", "image/png", png, cid)} })
	}
	add("err_inline_filename_first", func(c *composed) { c.Files = []file{inline("a\x00", "image/png", png, "")} })
	add("err_order_subject_first", func(c *composed) { c.Subject = "\t"; c.MessageID = "" })
	add("err_order_extra_before_file", func(c *composed) {
		c.ExtraHeaders = [][2]string{{"Bcc", "x"}}
		c.Files = []file{mkfile("a\n", "x", nil, "attachment")}
	})
	add("err_order_to_before_cc", func(c *composed) { c.To = []addr{bare("bad")}; c.Cc = []addr{named("\n", "c@d.e")} })
	add("err_second_file", func(c *composed) {
		c.Files = []file{mkfile("ok", "image/png", png, "attachment"), inline("i", "image/png", png, "")}
	})

	_, self, _, _ := runtime.Caller(0)
	out, err := json.MarshalIndent(cases, "", "  ")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(self), "cases.json"), append(out, '\n'), 0o644); err != nil {
		panic(err)
	}
	fmt.Println(len(cases), "cases")
}
