//go:build ignore

// Command gen_corpus writes the input corpus of the crates/mail parity tests into this directory:
// the *.eml messages (fixture_, test_, seed_, crafted_) and the JSON case files. It reads the Rust
// fixtures, tests and dev mail seed so their messages stay byte-identical. Safe to run again: it
// rewrites every file it owns and deletes owned *.eml files it no longer makes.
//
//	go run server/internal/mail/testdata/parse/gen_corpus.go
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

var outDir, repoRoot string

func main() {
	_, self, _, _ := runtime.Caller(0)
	outDir = filepath.Dir(self)
	repoRoot = filepath.Clean(filepath.Join(outDir, "..", "..", "..", "..", ".."))

	c := &corpus{files: map[string][]byte{}, counts: map[string]int{}}
	fixtures(c)
	tests(c)
	seeds(c)
	crafted(c)

	c.json("vacation_cases.json", vacationCases())
	c.json("envelope_cases.json", envelopeCases())
	c.json("bounce_cases.json", bounceCases())
	c.json("strings_cases.json", stringsCases())

	c.flush()
}

// ---------------------------------------------------------------- output

type corpus struct {
	files  map[string][]byte
	counts map[string]int
}

func (c *corpus) put(name string, data []byte) {
	if _, dup := c.files[name]; dup {
		panic("duplicate file " + name)
	}
	c.files[name] = data
}

// add writes a crafted message; every bare "\n" becomes "\r\n".
func (c *corpus) add(topic, slug, raw string) { c.addRaw(topic, slug, crlf(raw)) }

// addRaw writes a crafted message with its exact bytes.
func (c *corpus) addRaw(topic, slug, raw string) {
	c.counts[topic]++
	c.put(fmt.Sprintf("crafted_%s_%03d_%s.eml", topic, c.counts[topic], slugify(slug)), []byte(raw))
}

func (c *corpus) json(name string, value any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(value); err != nil {
		panic(err)
	}
	c.put(name, buf.Bytes())
}

var ownedPrefixes = []string{"fixture_", "test_", "seed_", "crafted_"}

func (c *corpus) flush() {
	entries, err := os.ReadDir(outDir)
	check(err)
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".eml") || c.files[name] != nil {
			continue
		}
		for _, prefix := range ownedPrefixes {
			if strings.HasPrefix(name, prefix) {
				check(os.Remove(filepath.Join(outDir, name)))
			}
		}
	}
	names := make([]string, 0, len(c.files))
	for name := range c.files {
		names = append(names, name)
	}
	sort.Strings(names)
	counts := map[string]int{}
	for _, name := range names {
		path := filepath.Join(outDir, name)
		if old, err := os.ReadFile(path); err != nil || !bytes.Equal(old, c.files[name]) {
			check(os.WriteFile(path, c.files[name], 0o644))
		}
		prefix, _, _ := strings.Cut(name, "_")
		if strings.HasSuffix(name, ".json") {
			prefix = "json"
		}
		counts[prefix]++
	}
	fmt.Printf("wrote %d files to %s: %v\n", len(names), outDir, counts)
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func slugify(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "x"
	}
	return out
}

func crlf(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' && (i == 0 || s[i-1] != '\r') {
			b.WriteByte('\r')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ---------------------------------------------------------------- copies of the Rust inputs

func fixtures(c *corpus) {
	paths, err := filepath.Glob(filepath.Join(repoRoot, "crates/mail/tests/fixtures/*.eml"))
	check(err)
	if len(paths) == 0 {
		panic("no fixtures found under " + repoRoot)
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		check(err)
		c.put("fixture_"+strings.TrimSuffix(filepath.Base(path), ".eml")+".eml", data)
	}
}

// tests writes the messages the Rust tests build: byte literals (`let raw = b"…";`) are read from the
// test sources, the code-built ones are ported below.
func tests(c *corpus) {
	literal := regexp.MustCompile(`(?s)let raw = b"((?:[^"\\]|\\.)*)";`)
	function := regexp.MustCompile(`fn (\w+)\(`)
	found := 0
	for _, file := range []string{"parse.rs", "bounce.rs", "vacation.rs"} {
		src, err := os.ReadFile(filepath.Join(repoRoot, "crates/mail/tests", file))
		check(err)
		for _, m := range literal.FindAllSubmatchIndex(src, -1) {
			fns := function.FindAllSubmatch(src[:m[0]], -1)
			name := string(fns[len(fns)-1][1])
			c.put("test_"+name+".eml", []byte(unescapeRust(string(src[m[2]:m[3]]))))
			found++
		}
	}
	if found != 3 {
		panic(fmt.Sprintf("expected 3 inline byte literals in the Rust tests, found %d", found))
	}

	c.put("test_empty_input.eml", []byte{})
	c.put("test_parts_bomb_100.eml", partsBomb(100))
	c.put("test_parts_bomb_600.eml", partsBomb(600))
	c.put("test_depth_bomb_10.eml", depthBomb(10))
	c.put("test_depth_bomb_30.eml", depthBomb(30))
	c.put("test_header_count_1001.eml", manyHeaders(1001))
	c.put("test_header_bytes_300k.eml", largeHeader())
	c.put("test_references_1000.eml", references(1000))
}

// partsBomb is `parts_bomb` of tests/parse.rs.
func partsBomb(parts int) []byte {
	var b strings.Builder
	b.WriteString("From: a@sender.example\r\nTo: b@orbit.example\r\nSubject: bomb\r\n" +
		"Content-Type: multipart/mixed; boundary=\"b\"\r\n\r\n")
	for i := 0; i < parts; i++ {
		fmt.Fprintf(&b, "--b\r\nContent-Type: text/plain\r\n\r\npart %d\r\n", i)
	}
	b.WriteString("--b--\r\n")
	return []byte(b.String())
}

// depthBomb is `depth_bomb` of tests/parse.rs.
func depthBomb(levels int) []byte {
	var b strings.Builder
	b.WriteString("From: a@sender.example\r\nTo: b@orbit.example\r\nSubject: deep\r\n")
	for l := 0; l < levels; l++ {
		fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=\"l%d\"\r\n\r\n--l%d\r\n", l, l)
	}
	b.WriteString("Content-Type: text/plain\r\n\r\ndeep text\r\n")
	for l := levels - 1; l >= 0; l-- {
		fmt.Fprintf(&b, "--l%d--\r\n", l)
	}
	return []byte(b.String())
}

// manyHeaders is the first message of `header_count_and_size_are_capped`: From plus count-1 fillers
// gives count fields; the Rust test uses From plus 1001 fillers.
func manyHeaders(fillers int) []byte {
	var b strings.Builder
	b.WriteString("From: a@sender.example\r\n")
	for i := 0; i < fillers; i++ {
		fmt.Fprintf(&b, "X-Filler-%d: value\r\n", i)
	}
	b.WriteString("\r\nbody\r\n")
	return []byte(b.String())
}

// largeHeader is the second message of `header_count_and_size_are_capped`.
func largeHeader() []byte {
	var b strings.Builder
	b.WriteString("From: a@sender.example\r\nX-Big: ")
	for i := 0; i < 300*1024/64; i++ {
		b.WriteString(strings.Repeat("x", 62))
		b.WriteString("\r\n ")
	}
	b.WriteString("end\r\n\r\nbody\r\n")
	return []byte(b.String())
}

// references is the message of `references_with_1000_ids_are_capped_at_100`.
func references(n int) []byte {
	var b strings.Builder
	b.WriteString("From: a@sender.example\r\nTo: b@orbit.example\r\nSubject: Re: long thread\r\nReferences:")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, " <id-%d@sender.example>\r\n", i)
	}
	fmt.Fprintf(&b, "In-Reply-To: <id-%d@sender.example>\r\n\r\nbody\r\n", n-1)
	return []byte(b.String())
}

// seeds writes the dev mail seed's messages as `deliver` hands them to the intake: `{rcpt}`
// replaced by the mailbox address, then every "\n" replaced by "\r\n".
func seeds(c *corpus) {
	src, err := os.ReadFile(filepath.Join(repoRoot, "apps/server/src/dev_mail_seed.rs"))
	check(err)
	message := regexp.MustCompile(`(?s)\(\s*"([^"]+)",\s*"((?:[^"\\]|\\.)*)"\s*\.to_owned\(\)`)
	n := 0
	for _, box := range []struct{ fn, rcpt string }{
		{"developer_messages", "dev@orbit.test"},
		{"member_messages", "member@orbit.test"},
		{"support_messages", "support@orbit.test"},
	} {
		start := bytes.Index(src, []byte("fn "+box.fn+"()"))
		if start < 0 {
			panic("seed function not found: " + box.fn)
		}
		body := src[start:]
		if next := bytes.Index(body[1:], []byte("\nfn ")); next >= 0 {
			body = body[:next+1]
		}
		matches := message.FindAllSubmatch(body, -1)
		if len(matches) == 0 {
			panic("no seed messages in " + box.fn)
		}
		for _, m := range matches {
			raw := unescapeRust(string(m[2]))
			raw = strings.ReplaceAll(raw, "{rcpt}", box.rcpt)
			raw = strings.ReplaceAll(raw, "\n", "\r\n")
			subject := regexp.MustCompile(`(?m)^Subject: (.*)\r$`).FindStringSubmatch(raw)
			n++
			c.put(fmt.Sprintf("seed_%d_%s.eml", n, slugify(box.rcpt[:strings.IndexByte(box.rcpt, '@')]+" "+subject[1])), []byte(raw))
		}
	}
}

// unescapeRust decodes the body of a Rust string or byte string literal.
func unescapeRust(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '0':
			b.WriteByte(0)
		case '\\', '"', '\'':
			b.WriteByte(s[i])
		case 'x':
			v, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
			check(err)
			b.WriteByte(byte(v))
			i += 2
		case 'u':
			end := strings.IndexByte(s[i:], '}')
			v, err := strconv.ParseUint(s[i+2:i+end], 16, 32)
			check(err)
			b.WriteRune(rune(v))
			i += end
		case '\n', '\r':
			// Line continuation: skip the newline and the next line's leading whitespace.
			for i+1 < len(s) && strings.IndexByte(" \t\r\n", s[i+1]) >= 0 {
				i++
			}
		default:
			panic(fmt.Sprintf("unknown Rust escape \\%c", s[i]))
		}
	}
	return b.String()
}

// ---------------------------------------------------------------- encoding helpers

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// b64lines is base64 in 76-character lines, each ending in "\n".
func b64lines(s string) string {
	enc := b64(s)
	var b strings.Builder
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\n")
	return b.String()
}

func bword(charset, text string) string { return "=?" + charset + "?B?" + b64(text) + "?=" }
func qword(charset, text string) string { return "=?" + charset + "?Q?" + qenc(text) + "?=" }

func qenc(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
			b.WriteByte(ch)
		case ch == ' ':
			b.WriteByte('_')
		default:
			fmt.Fprintf(&b, "=%02X", ch)
		}
	}
	return b.String()
}

// qp is quoted-printable body encoding with soft breaks at 76 columns; "\n" stays a line break.
func qp(s string) string {
	var b strings.Builder
	col := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		var piece string
		switch {
		case ch == '\n':
			b.WriteByte('\n')
			col = 0
			continue
		case ch == '=' || ch < 32 || ch > 126:
			piece = fmt.Sprintf("=%02X", ch)
		default:
			piece = string(ch)
		}
		if col+len(piece) > 75 {
			b.WriteString("=\n")
			col = 0
		}
		b.WriteString(piece)
		col += len(piece)
	}
	return b.String()
}

func utf16le(s string, bom bool) string { return encode16(s, bom, false) }
func utf16be(s string, bom bool) string { return encode16(s, bom, true) }

func encode16(s string, bom, big bool) string {
	units := utf16.Encode([]rune(s))
	if bom {
		units = append([]uint16{0xFEFF}, units...)
	}
	var b strings.Builder
	for _, u := range units {
		if big {
			b.WriteByte(byte(u >> 8))
			b.WriteByte(byte(u))
		} else {
			b.WriteByte(byte(u))
			b.WriteByte(byte(u >> 8))
		}
	}
	return b.String()
}

// h is a plain header block with the given subject, ending before the MIME headers.
func h(subject string) string {
	return "From: Ann <ann@sender.example>\nTo: Bob <bob@orbit.example>\nSubject: " + subject +
		"\nDate: Thu, 22 Oct 2026 09:30:00 +0000\nMessage-ID: <case@sender.example>\nMIME-Version: 1.0\n"
}

// hf is h without From, To and Subject, for cases that set those themselves.
const hf = "Date: Thu, 22 Oct 2026 09:30:00 +0000\nMessage-ID: <case@sender.example>\nMIME-Version: 1.0\n"

func textMsg(subject, body string) string {
	return h(subject) + "Content-Type: text/plain; charset=utf-8\n\n" + body
}

// ---------------------------------------------------------------- crafted messages

func crafted(c *corpus) {
	charsets(c)
	charsetsExhaustive(c)
	encodedWords(c)
	rfc2231(c)
	multiparts(c)
	nestedMessages(c)
	boundaries(c)
	quotedPrintable(c)
	base64Bodies(c)
	lineEndings(c)
	headers(c)
	limits(c)
	addresses(c)
	dates(c)
	messageIDs(c)
	attachments(c)
	htmlBodies(c)
	whitespaceText(c)
	subjects(c)
	dsns(c)
}

const latinSample = "caf\xe9 cr\xe8me \xc0\xc9\xd6\xdc\xe4\xf1\xdf \xa4\xa9\xbf\xb5 \x80\x8a\x93\x94\x9f \xa0\xff"

func charsets(c *corpus) {
	single := []string{
		"iso-8859-1", "iso-8859-2", "iso-8859-3", "iso-8859-4", "iso-8859-5", "iso-8859-6", "iso-8859-7",
		"iso-8859-8", "iso-8859-8-i", "iso-8859-9", "iso-8859-10", "iso-8859-11", "iso-8859-12", "iso-8859-13",
		"iso-8859-14", "iso-8859-15", "iso-8859-16",
		"windows-1250", "windows-1251", "windows-1252", "windows-1253", "windows-1254", "windows-1255",
		"windows-1256", "windows-1257", "windows-1258",
		"koi8-r", "koi8-u", "macintosh", "x-mac-cyrillic", "x-mac-roman", "ibm850", "ibm866", "cp866",
		"ibm437", "tis-620", "windows-874",
		"latin1", "Latin1", "LATIN1", "l2", "cp1252", "cp1251", "iso_8859-1", "ISO8859-1", "csISOLatin1",
		"us-ascii", "US-ASCII", "ascii", "utf8", "UTF-8", "utf-8", "x-unknown", "x-user-defined",
		"unknown-8bit", "binary", "default", "utf-32",
	}
	for _, cs := range single {
		c.add("charset", cs+" 8bit bword",
			"From: Ann <ann@sender.example>\nTo: Bob <bob@orbit.example>\nSubject: "+bword(cs, latinSample)+"\n"+hf+
				"Content-Type: text/plain; charset="+cs+"\nContent-Transfer-Encoding: 8bit\n\n"+latinSample+"\nline two\n")
		c.add("charset", cs+" qp qword",
			"From: "+qword(cs, "Fr\xe4nk \xd8st")+" <frank@sender.example>\nTo: Bob <bob@orbit.example>\nSubject: "+qword(cs, latinSample)+"\n"+hf+
				"Content-Type: text/plain; charset=\""+cs+"\"\nContent-Transfer-Encoding: quoted-printable\n\n"+qp(latinSample+"\nline two\n"))
	}

	// Charset parameter forms.
	for _, param := range []string{"charset=\"\"", "charset=", "charset", "", "charset=\" utf-8 \"", "charset=utf-8;", "charset=utf-8; charset=iso-8859-1", "CHARSET=ISO-8859-1", "charset='iso-8859-1'"} {
		c.add("charset", "param "+param, h("param")+"Content-Type: text/plain; "+param+"\n\n"+latinSample+"\n")
	}
	c.add("charset", "empty charset in word", h("=??Q?caf=E9?= and =??B?"+b64("caf\xe9")+"?=")+"\nbody\n")

	type multi struct {
		names   []string
		valid   string
		invalid []string
	}
	families := []multi{
		{[]string{"shift_jis", "Shift_JIS", "sjis", "x-sjis", "windows-31j", "cp932"},
			"\x93\xfa\x96\x7b\x8c\xea\x82\xcc\x8c\x8f\x96\xbc \xb1\xb2 abc",
			[]string{"abc\x93", "\x93\x20abc", "\xff\xfe\xfd", "\xa0\x80", "\x82"}},
		{[]string{"euc-jp", "EUC-JP", "x-euc-jp"},
			"\xc6\xfc\xcb\xdc\xb8\xec \x8f\xb0\xa1 \x8e\xb1 abc",
			[]string{"abc\xc6", "\xc6\x20abc", "\x8f\xb0", "\x8e", "\xff\xff"}},
		{[]string{"iso-2022-jp", "ISO-2022-JP", "csISO2022JP"},
			"\x1b$BF|K\\8l\x1b(B abc",
			[]string{"\x1b$BF|K", "\x1b$Zabc", "abc\xe9", "\x1b$BF\x1b(B", "\x1b"}},
		{[]string{"euc-kr", "ks_c_5601-1987", "cp949"},
			"\xc7\xd1\xb1\xb9\xbe\xee abc",
			[]string{"abc\xc7", "\xc7\x0b", "\xff\xfe", "\x80"}},
		{[]string{"gb2312", "GB2312", "gbk", "x-gbk", "gb18030", "GB18030"},
			"\xd6\xd0\xce\xc4 \x81\x30\x81\x30 \x80 abc",
			[]string{"abc\xd6", "\x81\x30", "\x81\x30\x81", "\xd6\x20", "\xff", "\x84\x31\xa4\x39\x90\x30\x81\x30"}},
		{[]string{"big5", "Big5", "big5-hkscs", "x-big5"},
			"\xa4\xa4\xa4\xe5 abc",
			[]string{"abc\xa4", "\xa4\x20", "\xff\xff", "\x80"}},
		{[]string{"utf-7", "UTF-7", "unicode-1-1-utf-7"},
			"Hi Mom -+Jjo--! +ZeVnLIqe- a+-b",
			[]string{"+ZeVn", "+!abc", "+Z\x80-", "abc+", "\xe9"}},
		{[]string{"utf-8", "UTF8"},
			"Gr\xc3\xbc\xc3\x9fe \xe6\x97\xa5\xe6\x9c\xac \xf0\x9f\x98\x80",
			[]string{"abc\xc3", "\xc3\x28", "\xc0\xaf", "\xed\xa0\x80", "\xf4\x90\x80\x80", "\xff", "\xef\xbb\xbfbom"}},
	}
	for _, f := range families {
		for _, cs := range f.names {
			c.add("charset", cs+" valid",
				"From: Ann <ann@sender.example>\nTo: Bob <bob@orbit.example>\nSubject: "+bword(cs, f.valid)+"\n"+hf+
					"Content-Type: text/plain; charset="+cs+"\nContent-Transfer-Encoding: base64\n\n"+b64lines(f.valid))
		}
		cs := f.names[0]
		c.add("charset", cs+" 8bit and qword",
			"From: "+qword(cs, f.valid)+" <x@sender.example>\nTo: Bob <bob@orbit.example>\nSubject: "+qword(cs, f.valid)+"\n"+hf+
				"Content-Type: text/plain; charset="+cs+"\n\n"+f.valid+"\n")
		for i, bad := range f.invalid {
			c.add("charset_invalid", fmt.Sprintf("%s %d", cs, i),
				"From: Ann <ann@sender.example>\nTo: Bob <bob@orbit.example>\nSubject: "+bword(cs, bad)+" tail\n"+hf+
					"Content-Type: text/plain; charset="+cs+"\nContent-Transfer-Encoding: 8bit\n\nbefore "+bad)
		}
	}

	sample := "Hi \u00e9 \u65e5\u672c \U0001F600"
	for _, v := range []struct{ cs, body string }{
		{"utf-16", utf16le(sample, true)},
		{"utf-16", utf16be(sample, true)},
		{"utf-16", utf16be(sample, false)},
		{"utf-16", utf16le(sample, false)},
		{"UTF-16LE", utf16le(sample, false)},
		{"utf-16le", utf16le(sample, true)},
		{"utf-16be", utf16be(sample, false)},
		{"UTF-16BE", utf16be(sample, true)},
		{"utf-16", utf16le(sample, true) + "\x41"},
		{"utf-16le", utf16le(sample, false) + "\x3d"},
		{"utf-16be", utf16be(sample, false)[:len(utf16be(sample, false))-2]},
		{"utf-16le", "\x3d\xd8\x41\x00"},
		{"utf-16be", "\xdc\x00\x00\x41"},
		{"utf-16", ""},
		{"utf-16", "\xff"},
	} {
		c.add("charset_utf16", v.cs+" base64",
			"From: "+bword(v.cs, v.body)+" <x@sender.example>\nTo: Bob <bob@orbit.example>\nSubject: "+bword(v.cs, v.body)+"\n"+hf+
				"Content-Type: text/plain; charset="+v.cs+"\nContent-Transfer-Encoding: base64\n\n"+b64lines(v.body))
	}
	c.add("charset_utf16", "8bit body", h("utf16 8bit")+"Content-Type: text/plain; charset=utf-16le\n\n"+utf16le(sample, false))
	c.add("charset_utf16", "html utf16", h("utf16 html")+"Content-Type: text/html; charset=utf-16\nContent-Transfer-Encoding: base64\n\n"+b64lines(utf16le("<p>Hi <b>there</b> \u00e9</p>", true)))
}

// charsetsExhaustive decodes every byte (single-byte charsets) and every lead/trail pair (multi-byte charsets),
// one pair per line, so the Go decoders are checked against encoding_rs over the whole byte space.
func charsetsExhaustive(c *corpus) {
	body := func(cs, data string) string {
		return h("exhaustive "+cs) + "Content-Type: text/plain; charset=" + cs + "\nContent-Transfer-Encoding: base64\n\n" + b64lines(data)
	}
	var all strings.Builder
	for b := 0; b < 256; b++ {
		all.WriteByte(byte(b))
	}
	for _, cs := range []string{"windows-874", "ibm866", "x-mac-cyrillic", "x-user-defined", "iso-8859-2",
		"iso-8859-3", "iso-8859-4", "iso-8859-5", "iso-8859-6", "iso-8859-7", "iso-8859-8", "iso-8859-9",
		"iso-8859-10", "iso-8859-13", "iso-8859-14", "iso-8859-15", "iso-8859-16", "ibm850", "koi8-r", "koi8-u",
		"tis-620", "windows-1250", "windows-1251", "windows-1252", "windows-1253", "windows-1254", "windows-1255",
		"windows-1256", "windows-1257", "windows-1258", "macintosh", "utf-7", "replacement", "unknown-x"} {
		c.add("charset_exhaustive", cs+" all bytes", body(cs, "A"+all.String()))
	}
	for _, cs := range []string{"shift_jis", "euc-jp", "euc-kr", "gbk", "gb18030", "big5"} {
		var pairs strings.Builder
		for lead := 0x80; lead < 0x100; lead++ {
			for trail := 0; trail < 0x100; trail++ {
				pairs.WriteByte(byte(lead))
				pairs.WriteByte(byte(trail))
				pairs.WriteByte('\n')
			}
		}
		c.add("charset_exhaustive", cs+" all pairs", body(cs, pairs.String()))
	}
	// EUC-JP JIS X 0212 (0x8F lead) and half-width katakana (0x8E lead).
	var eucjp strings.Builder
	for second := 0xA0; second < 0x100; second++ {
		for third := 0xA0; third < 0x100; third++ {
			eucjp.WriteString("\x8f" + string([]byte{byte(second), byte(third)}) + "\n")
		}
		eucjp.WriteString("\x8e" + string([]byte{byte(second)}) + "\n")
	}
	c.add("charset_exhaustive", "euc-jp jis0212", body("euc-jp", eucjp.String()))
	// GB18030 four-byte sequences, sampled.
	var gb strings.Builder
	for _, first := range []int{0x81, 0x82, 0x83, 0x84, 0x85, 0x8E, 0x8F, 0x90, 0x95, 0xA0, 0xE3, 0xFD, 0xFE} {
		for second := 0x30; second <= 0x39; second++ {
			for _, third := range []int{0x81, 0x82, 0x83, 0x8A, 0x9A, 0xA0, 0xC0, 0xD2, 0xE0, 0xFE} {
				for _, fourth := range []int{0x30, 0x35, 0x39} {
					gb.WriteString(string([]byte{byte(first), byte(second), byte(third), byte(fourth), '\n'}))
				}
				gb.WriteString(string([]byte{byte(first), byte(second), byte(third), 'x', '\n'}))
			}
			gb.WriteString(string([]byte{byte(first), byte(second), 'x', '\n'}))
		}
	}
	c.add("charset_exhaustive", "gb18030 four byte", body("gb18030", gb.String()))
	// ISO-2022-JP: every JIS X 0208 pair, then every byte in every escape state, then broken escapes.
	var jis strings.Builder
	jis.WriteString("\x1b$B")
	for lead := 0x21; lead <= 0x7E; lead++ {
		for trail := 0x21; trail <= 0x7E; trail++ {
			jis.WriteString(string([]byte{byte(lead), byte(trail)}))
		}
	}
	jis.WriteString("\x1b(B\n")
	for _, escape := range []string{"\x1b(B", "\x1b(J", "\x1b(I", "\x1b$@", "\x1b$B"} {
		for b := 0; b < 0x100; b++ {
			jis.WriteString(escape + string([]byte{byte(b), 0x30, byte(b)}) + "\x1b(B\n")
		}
	}
	for _, broken := range []string{"\x1b", "\x1b$", "\x1b(", "\x1b$A", "\x1b(Z", "\x1b\x1b(B", "\x1b$B\x1b(B",
		"\x1b(B\x1b(B", "\x1b$B\x30", "\x1b$B\x30\x1b", "\x1b$Bx", "\x1b(I\x0e", "\x0e\x0f"} {
		jis.WriteString("a" + broken + "b\x1b(B\n")
	}
	c.add("charset_exhaustive", "iso-2022-jp states", body("iso-2022-jp", jis.String()))
	for _, broken := range []string{"\x1b", "\x1b$", "\x1b$B\x30", "\x1b$B\x30\x30\x1b"} {
		c.add("charset_exhaustive", "iso-2022-jp ends in escape", body("iso-2022-jp", "a"+broken))
	}
	// encoding_rs sniffs a byte order mark before every one of its decoders.
	for _, cs := range []string{"shift_jis", "gb18030", "windows-874", "replacement", "iso-2022-jp"} {
		for _, bom := range []string{"\xef\xbb\xbf", "\xfe\xff", "\xff\xfe", "\xef\xbb", "\xfe", "\xff"} {
			c.add("charset_exhaustive", cs+" bom", body(cs, bom+"A\x00\xd8\x00\xdc\x00\xd8B\xe2\x82"))
		}
	}
}

func encodedWords(c *corpus) {
	add := func(slug, subject string) {
		c.add("encword", slug, h(subject)+"Content-Type: text/plain\n\nbody\n")
	}
	add("q underscores", "=?utf-8?Q?Gr=C3=BC=C3=9Fe_aus_K=C3=B6ln?=")
	add("b", "=?UTF-8?B?R3LDvMOfZSBhdXMgS8O2bG4=?=")
	add("lowercase q", "=?utf-8?q?caf=c3=a9?=")
	add("lowercase b", "=?utf-8?b?Y2Fmw6k=?=")
	add("adjacent with space", "=?utf-8?q?a?= =?utf-8?q?b?=")
	add("adjacent folded", "=?utf-8?q?first?=\n =?utf-8?q?_second?=")
	add("adjacent folded tab", "=?utf-8?q?first?=\n\t=?utf-8?q?second?=")
	add("adjacent no space", "=?utf-8?q?a?==?utf-8?q?b?=")
	add("adjacent many spaces", "=?utf-8?q?a?=     =?utf-8?q?b?=")
	add("mixed with text", "Hello =?utf-8?q?W=C3=B6rld?= again")
	add("text glued before", "Hello=?utf-8?q?W=C3=B6rld?=")
	add("text glued after", "=?utf-8?q?W=C3=B6rld?=again")
	add("text then word then text no spaces", "a=?utf-8?q?b?=c")
	add("unterminated", "=?utf-8?q?abc")
	add("unterminated with text after", "=?utf-8?q?abc def ghi")
	add("missing encoding", "=?utf-8??abc?=")
	add("unknown encoding", "=?utf-8?x?abc?=")
	add("invalid base64", "=?utf-8?b?!!!?=")
	add("base64 no padding", "=?utf-8?b?w7Y?=")
	add("base64 extra padding", "=?utf-8?b?w7Y====?=")
	add("charset with language", "=?utf-8*de?q?Gr=C3=BC=C3=9Fe?=")
	add("charset with empty language", "=?utf-8*?q?abc?=")
	add("unknown charset", "=?x-foo?q?caf=E9?=")
	add("q with literal space", "=?utf-8?q?a b?=")
	add("q with question mark", "=?utf-8?q?a?b?=")
	add("encoded question equals", "=?utf-8?q?a=3F=3Db?=")
	add("long word", "=?utf-8?q?"+strings.Repeat("=C3=A9", 40)+"?=")
	add("split multibyte across words", "=?utf-8?q?=E6=97?= =?utf-8?q?=A5=E6=9C=AC?=")
	add("split multibyte base64 words", "=?utf-8?b?5pc=?= =?utf-8?b?peacrA==?=")
	add("mixed charsets", "=?iso-8859-1?q?caf=E9?= =?utf-8?q?_=E6=97=A5?= =?koi8-r?b?8NLJ18XU?=")
	add("iso-2022-jp b", "=?ISO-2022-JP?B?GyRCRnxLXDhsGyhC?=")
	add("only encoded whitespace", "=?utf-8?q?_?= =?utf-8?b?IA==?=")
	add("bad q escape", "=?utf-8?q?=ZZabc=4?=")
	add("q equals at end", "=?utf-8?q?abc=?=")
	add("empty text", "=?utf-8?q??=")
	add("nested markers", "=?utf-8?q?=?utf-8?q?x?=?=")
	add("word inside parentheses", "(=?utf-8?q?caf=C3=A9?=)")
	add("word inside quotes", "\"=?utf-8?q?caf=C3=A9?=\"")
	add("word folded mid", "=?utf-8?q?ab\n cd?=")
	add("ten words", strings.Repeat("=?utf-8?q?w=C3=A9?= ", 10))

	from := func(slug, value string) {
		c.add("encword_address", slug, "From: "+value+"\nTo: Bob <bob@orbit.example>\nSubject: addr\n"+hf+"\nbody\n")
	}
	from("display name q", "=?utf-8?q?J=C3=B6rg_M=C3=BCller?= <jorg@sender.example>")
	from("inside quoted string", "\"=?utf-8?q?J=C3=B6rg?=\" <jorg@sender.example>")
	from("inside comment", "jorg@sender.example (=?utf-8?q?J=C3=B6rg?=)")
	from("with comma", "=?utf-8?q?Doe,_John?= <john@sender.example>")
	from("quoted plus word", "\"Dr.\" =?utf-8?q?J=C3=B6rg?= <jorg@sender.example>")
	from("encoded angle brackets", "=?utf-8?q?=3Cevil=40x=3E?= <real@sender.example>")
	from("encoded address only", "=?utf-8?q?jorg=40sender.example?=")
	from("adjacent words in name", "=?utf-8?q?J=C3=B6rg?= =?utf-8?q?_M=C3=BCller?= <jorg@sender.example>")
	from("latin1 name", "=?iso-8859-1?q?Fran=E7ois?= <f@sender.example>")
	c.add("encword_address", "group name", "From: ann@sender.example\nTo: =?utf-8?q?T=C3=A9am?=: a@orbit.example, b@orbit.example;\nSubject: group\n"+hf+"\nbody\n")
	c.add("encword_param", "filename q", h("param")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nhi\n--b\nContent-Type: application/pdf\nContent-Disposition: attachment; filename=\"=?utf-8?q?r=C3=A9sum=C3=A9.pdf?=\"\nContent-Transfer-Encoding: base64\n\n"+b64lines("%PDF-1.4 x")+"--b--\n")
	c.add("encword_param", "filename b unquoted", h("param")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nhi\n--b\nContent-Type: application/octet-stream\nContent-Disposition: attachment; filename==?utf-8?b?w6l0w6kudHh0?=\n\ndata\n--b--\n")
	c.add("encword_param", "name in content type", h("param")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nhi\n--b\nContent-Type: application/octet-stream; name=\"=?iso-8859-1?q?caf=E9.bin?=\"\n\ndata\n--b--\n")
	c.add("encword_param", "charset as encoded word", h("param")+"Content-Type: text/plain; charset=\"=?utf-8?q?utf-8?=\"\n\nbody\n")
	c.add("encword_param", "boundary as encoded word", h("param")+"Content-Type: multipart/mixed; boundary=\"=?utf-8?q?b?=\"\n\n--=?utf-8?q?b?=\nContent-Type: text/plain\n\ninside\n--=?utf-8?q?b?=--\n")
}

func rfc2231(c *corpus) {
	part := func(slug, disposition, ctype string) {
		c.add("rfc2231", slug, h("2231")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nbody\n--b\nContent-Type: "+ctype+"\nContent-Disposition: "+disposition+"\nContent-Transfer-Encoding: base64\n\n"+b64lines("data bytes")+"--b--\n")
	}
	oct := "application/octet-stream"
	part("extended utf8", "attachment; filename*=utf-8''%C3%A9t%C3%A9.pdf", oct)
	part("continuations quoted", "attachment; filename*0=\"part1-\"; filename*1=\"part2.pdf\"", oct)
	part("continuations extended", "attachment; filename*0*=utf-8''%C3%A9; filename*1*=%C3%A9.txt", oct)
	part("continuations mixed", "attachment; filename*0*=utf-8''%C3%A9-; filename*1=\"plain.txt\"", oct)
	part("out of order", "attachment; filename*1=\"second.txt\"; filename*0=\"first-\"", oct)
	part("latin1 with language", "attachment; filename*=iso-8859-1'fr'caf%E9.txt", oct)
	part("missing charset", "attachment; filename*=''caf%C3%A9.txt", oct)
	part("bad percent escapes", "attachment; filename*=utf-8''caf%ZZ%4.txt%", oct)
	part("both filename and extended", "attachment; filename=\"plain.txt\"; filename*=utf-8''%C3%A9.txt", oct)
	part("gap in continuations", "attachment; filename*0=\"a\"; filename*2=\"c.txt\"", oct)
	part("only star one", "attachment; filename*1=\"orphan.txt\"", oct)
	part("unknown charset", "attachment; filename*=x-foo''abc%41.txt", oct)
	part("no quotes marks", "attachment; filename*=caf%C3%A9.txt", oct)
	part("name continuation in content type", "attachment", "application/pdf; name*0=\"long-\"; name*1=\"name.pdf\"")
	part("name extended in content type", "inline", "image/png; name*=utf-8''%E5%9B%BE.png")
	part("many continuations", "attachment; "+func() string {
		var p []string
		for i := 0; i < 20; i++ {
			p = append(p, fmt.Sprintf("filename*%d=\"p%02d\"", i, i))
		}
		return strings.Join(p, "; ")
	}(), oct)
	c.add("rfc2231", "boundary continuation", h("2231")+"Content-Type: multipart/mixed; boundary*0=\"bo\"; boundary*1=\"und\"\n\n--bound\nContent-Type: text/plain\n\nboundary from continuations\n--bound--\n")
	c.add("rfc2231", "charset extended", h("2231")+"Content-Type: text/plain; charset*=us-ascii'en'iso-8859-1\n\n"+latinSample+"\n")
}

func multiparts(c *corpus) {
	alt := func(text, html string) string {
		return "Content-Type: multipart/alternative; boundary=alt\n\n--alt\nContent-Type: text/plain; charset=utf-8\n\n" + text + "\n--alt\nContent-Type: text/html; charset=utf-8\n\n" + html + "\n--alt--\n"
	}
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89"
	c.add("multipart", "alternative", h("alt")+alt("Plain text.", "<p>Html <b>text</b>.</p>"))
	c.add("multipart", "alternative html first", h("alt")+"Content-Type: multipart/alternative; boundary=alt\n\n--alt\nContent-Type: text/html\n\n<p>Html first</p>\n--alt\nContent-Type: text/plain\n\nText second\n--alt--\n")
	c.add("multipart", "alternative html only", h("alt")+"Content-Type: multipart/alternative; boundary=alt\n\n--alt\nContent-Type: text/html\n\n<p>Only html</p>\n--alt--\n")
	c.add("multipart", "alternative three", h("alt")+"Content-Type: multipart/alternative; boundary=alt\n\n--alt\nContent-Type: text/plain\n\nplain\n--alt\nContent-Type: text/enriched\n\n<bold>enriched</bold>\n--alt\nContent-Type: text/html\n\n<b>html</b>\n--alt--\n")
	c.add("multipart", "mixed text and attachment", h("mixed")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nSee attached.\n--m\nContent-Type: application/pdf; name=a.pdf\nContent-Disposition: attachment; filename=a.pdf\nContent-Transfer-Encoding: base64\n\n"+b64lines("%PDF-1.4\n%%EOF\n")+"--m--\n")
	c.add("multipart", "mixed two text parts", h("mixed")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nFirst part.\n--m\nContent-Type: text/plain\n\nSecond part.\n--m--\n")
	c.add("multipart", "mixed text image text", h("mixed")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nBefore image.\n--m\nContent-Type: image/png\nContent-Disposition: inline\nContent-Transfer-Encoding: base64\n\n"+b64lines(png)+"--m\nContent-Type: text/plain\n\nAfter image.\n--m--\n")
	c.add("multipart", "related cid", h("related")+"Content-Type: multipart/related; boundary=r; type=\"text/html\"; start=\"<html@x>\"\n\n--r\nContent-Type: text/html\nContent-ID: <html@x>\n\n<p><img src=\"cid:logo@x\"> logo</p>\n--r\nContent-Type: image/png\nContent-ID: <logo@x>\nContent-Transfer-Encoding: base64\n\n"+b64lines(png)+"--r--\n")
	c.add("multipart", "digest default type", h("digest")+"Content-Type: multipart/digest; boundary=d\n\n--d\n\nFrom: one@sender.example\nSubject: first digest entry\n\nFirst body.\n--d\n\nFrom: two@sender.example\nSubject: second digest entry\n\nSecond body.\n--d--\n")
	c.add("multipart", "digest with explicit text", h("digest")+"Content-Type: multipart/digest; boundary=d\n\n--d\nContent-Type: text/plain\n\nTable of contents.\n--d\n\nFrom: one@sender.example\nSubject: entry\n\nEntry body.\n--d--\n")
	c.add("multipart", "digest inside mixed", h("digest")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nIntro.\n--m\nContent-Type: multipart/digest; boundary=d\n\n--d\n\nFrom: one@sender.example\nSubject: entry\n\nEntry body.\n--d--\n--m--\n")
	c.add("multipart", "nested three levels", h("nested")+"Content-Type: multipart/mixed; boundary=l1\n\n--l1\nContent-Type: multipart/alternative; boundary=l2\n\n--l2\nContent-Type: text/plain\n\nlevel three text\n--l2\nContent-Type: multipart/related; boundary=l3\n\n--l3\nContent-Type: text/html\n\n<p>level three html <img src=\"cid:i@x\"></p>\n--l3\nContent-Type: image/gif\nContent-ID: <i@x>\nContent-Transfer-Encoding: base64\n\n"+b64lines("GIF89a\x01\x00\x01\x00\x00\x00\x00;")+"--l3--\n--l2--\n--l1\nContent-Type: text/csv; name=data.csv\nContent-Disposition: attachment\n\na,b\n1,2\n--l1--\n")
	c.add("multipart", "nested four levels", h("nested")+"Content-Type: multipart/mixed; boundary=l1\n\n--l1\nContent-Type: multipart/mixed; boundary=l2\n\n--l2\nContent-Type: multipart/alternative; boundary=l3\n\n--l3\nContent-Type: multipart/related; boundary=l4\n\n--l4\nContent-Type: text/plain\n\ndeepest text\n--l4--\n--l3--\n--l2--\n--l1--\n")
	c.add("multipart", "no parts", h("empty")+"Content-Type: multipart/mixed; boundary=m\n\npreamble only\n--m--\nepilogue\n")
	c.add("multipart", "empty part", h("empty part")+"Content-Type: multipart/mixed; boundary=m\n\n--m\n\n--m\nContent-Type: text/plain\n\nafter empty\n--m--\n")
	c.add("multipart", "part with headers only", h("headers only")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n--m\nContent-Type: text/plain\n\nsecond\n--m--\n")
	c.add("multipart", "part without headers", h("no headers")+"Content-Type: multipart/mixed; boundary=m\n\n--m\n\ntext with default type\n--m--\n")
	c.add("multipart", "signed", h("signed")+"Content-Type: multipart/signed; micalg=pgp-sha256; protocol=\"application/pgp-signature\"; boundary=s\n\n--s\nContent-Type: text/plain\n\nSigned text.\n--s\nContent-Type: application/pgp-signature; name=signature.asc\nContent-Disposition: attachment; filename=signature.asc\n\n-----BEGIN PGP SIGNATURE-----\nabc\n-----END PGP SIGNATURE-----\n--s--\n")
	c.add("multipart", "encrypted", h("encrypted")+"Content-Type: multipart/encrypted; protocol=\"application/pgp-encrypted\"; boundary=e\n\n--e\nContent-Type: application/pgp-encrypted\n\nVersion: 1\n--e\nContent-Type: application/octet-stream; name=encrypted.asc\n\n-----BEGIN PGP MESSAGE-----\nabc\n-----END PGP MESSAGE-----\n--e--\n")
	c.add("multipart", "unknown subtype", h("x")+"Content-Type: multipart/x-weird; boundary=w\n\n--w\nContent-Type: text/plain\n\nweird subtype\n--w--\n")
	c.add("multipart", "attachment first", h("order")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: application/zip; name=a.zip\nContent-Disposition: attachment\nContent-Transfer-Encoding: base64\n\n"+b64lines("PK\x03\x04zip")+"--m\nContent-Type: text/plain\n\nText after attachment.\n--m--\n")
	c.add("multipart", "inline text with filename", h("inline text")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nBody.\n--m\nContent-Type: text/plain; name=note.txt\nContent-Disposition: inline; filename=note.txt\n\nNote content.\n--m--\n")
	c.add("multipart", "text attachment", h("text att")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nBody.\n--m\nContent-Type: text/plain\nContent-Disposition: attachment; filename=log.txt\n\nlog line\n--m--\n")
	c.add("multipart", "html attachment", h("html att")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nBody.\n--m\nContent-Type: text/html\nContent-Disposition: attachment; filename=page.html\n\n<p>attached page</p>\n--m--\n")
	c.add("multipart", "alternative nested alternative", h("alt alt")+"Content-Type: multipart/alternative; boundary=a1\n\n--a1\nContent-Type: text/plain\n\nouter plain\n--a1\nContent-Type: multipart/alternative; boundary=a2\n\n--a2\nContent-Type: text/plain\n\ninner plain\n--a2\nContent-Type: text/html\n\n<p>inner html</p>\n--a2--\n--a1--\n")
	c.add("multipart", "alternative with calendar", h("invite")+"Content-Type: multipart/alternative; boundary=a\n\n--a\nContent-Type: text/plain\n\nYou are invited.\n--a\nContent-Type: text/calendar; method=REQUEST; charset=utf-8\n\nBEGIN:VCALENDAR\nMETHOD:REQUEST\nBEGIN:VEVENT\nSUMMARY:Meeting\nEND:VEVENT\nEND:VCALENDAR\n--a--\n")
	c.add("multipart", "mixed text charset missing", h("charset")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\nContent-Transfer-Encoding: 8bit\n\nGr\xc3\xbc\xc3\x9fe raw utf-8\n--m\nContent-Type: text/plain\nContent-Transfer-Encoding: 8bit\n\nGr\xfc\xdfe raw latin1\n--m--\n")
	c.add("multipart", "multipart without mime version", "From: ann@sender.example\nTo: bob@orbit.example\nSubject: no mime version\nContent-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\ninside\n--m--\n")
	c.add("multipart", "uppercase type", h("upper")+"Content-Type: MULTIPART/ALTERNATIVE; BOUNDARY=\"X\"\n\n--X\nContent-Type: TEXT/PLAIN\n\nupper text\n--X\nContent-Type: TEXT/HTML\n\n<P>UPPER HTML</P>\n--X--\n")
}

func nestedMessages(c *corpus) {
	inner := "From: Carol <carol@inner.example>\nTo: Ann <ann@sender.example>\nSubject: Inner subject\nDate: Wed, 21 Oct 2026 08:00:00 +0000\nMessage-ID: <inner@inner.example>\n\nInner body text.\n"
	innerMulti := "From: carol@inner.example\nSubject: Inner multipart\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=inner\n\n--inner\nContent-Type: text/plain\n\nInner text part.\n--inner\nContent-Type: application/pdf; name=inner.pdf\nContent-Disposition: attachment\nContent-Transfer-Encoding: base64\n\n" + b64lines("%PDF-1.4 inner") + "--inner--\n"
	wrap := func(ctype, headers, body string) string {
		return h("Fwd: nested") + "Content-Type: multipart/mixed; boundary=outer\n\n--outer\nContent-Type: text/plain\n\nForwarded below.\n--outer\nContent-Type: " + ctype + "\n" + headers + "\n" + body + "--outer--\n"
	}
	c.add("nested", "rfc822 unencoded", wrap("message/rfc822", "", inner))
	c.add("nested", "rfc822 base64", wrap("message/rfc822", "Content-Transfer-Encoding: base64\n", b64lines(crlf(inner))))
	c.add("nested", "rfc822 quoted printable", wrap("message/rfc822", "Content-Transfer-Encoding: quoted-printable\n", qp(strings.Replace(inner, "Inner body text.", "Inner body caf\xc3\xa9 = text.", 1))))
	c.add("nested", "global unencoded", wrap("message/global", "", strings.Replace(inner, "Inner subject", "Inner Gr\xc3\xbc\xc3\x9fe", 1)))
	c.add("nested", "global base64", wrap("message/global", "Content-Transfer-Encoding: base64\n", b64lines(crlf(inner))))
	c.add("nested", "rfc822 multipart inner", wrap("message/rfc822", "", innerMulti))
	c.add("nested", "rfc822 multipart inner base64", wrap("message/rfc822", "Content-Transfer-Encoding: base64\n", b64lines(crlf(innerMulti))))
	c.add("nested", "rfc822 headers only", wrap("message/rfc822", "", "From: carol@inner.example\nSubject: no body\n"))
	c.add("nested", "rfc822 empty", wrap("message/rfc822", "", ""))
	c.add("nested", "rfc822 inline disposition", wrap("message/rfc822", "Content-Disposition: inline\n", inner))
	c.add("nested", "rfc822 with filename", wrap("message/rfc822; name=\"forwarded.eml\"", "Content-Disposition: attachment; filename=\"forwarded.eml\"\n", inner))
	c.add("nested", "rfc822 at end without final boundary", h("Fwd: open")+"Content-Type: multipart/mixed; boundary=outer\n\n--outer\nContent-Type: text/plain\n\nForwarded below.\n--outer\nContent-Type: message/rfc822\n\n"+inner)
	c.add("nested", "rfc822 in rfc822", wrap("message/rfc822", "", "From: dave@mid.example\nSubject: Middle\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=mid\n\n--mid\nContent-Type: text/plain\n\nMiddle text.\n--mid\nContent-Type: message/rfc822\n\n"+inner+"--mid--\n"))
	c.add("nested", "root is rfc822", "From: ann@sender.example\nTo: bob@orbit.example\nSubject: root nested\nMIME-Version: 1.0\nContent-Type: message/rfc822\n\n"+inner)
	c.add("nested", "root is rfc822 base64", "From: ann@sender.example\nTo: bob@orbit.example\nSubject: root nested b64\nMIME-Version: 1.0\nContent-Type: message/rfc822\nContent-Transfer-Encoding: base64\n\n"+b64lines(crlf(inner)))
	c.add("nested", "same boundary as outer", wrap("message/rfc822", "", "From: carol@inner.example\nSubject: same boundary\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=outer\n\n--outer\nContent-Type: text/plain\n\nconfusing inner\n--outer--\n"))
	c.add("nested", "message partial", wrap("message/partial; id=\"abc@x\"; number=1; total=2", "", inner))
	c.add("nested", "message external body", wrap("message/external-body; access-type=URL; URL=\"http://example.org/x\"", "", "Content-Type: text/plain\n\n"))
	c.add("nested", "text rfc822 headers", wrap("text/rfc822-headers", "", "From: carol@inner.example\nSubject: headers only part\n"))
	c.add("nested", "rfc822 in alternative", h("alt nested")+"Content-Type: multipart/alternative; boundary=a\n\n--a\nContent-Type: text/plain\n\nouter text\n--a\nContent-Type: message/rfc822\n\n"+inner+"--a--\n")
	c.add("nested", "rfc822 with inline image", wrap("message/rfc822", "", "From: carol@inner.example\nSubject: inner image\nMIME-Version: 1.0\nContent-Type: multipart/related; boundary=r\n\n--r\nContent-Type: text/html\n\n<img src=\"cid:in@x\">\n--r\nContent-Type: image/jpeg\nContent-ID: <in@x>\nContent-Transfer-Encoding: base64\n\n"+b64lines("\xff\xd8\xff\xe0\x00\x10JFIF\x00")+"--r--\n"))
	c.add("nested", "rfc822 8bit lf only inner", wrap("message/rfc822", "Content-Transfer-Encoding: 8bit\n", inner))
}

func boundaries(c *corpus) {
	text := "Content-Type: text/plain\n\n"
	c.add("boundary", "missing param", h("b")+"Content-Type: multipart/mixed\n\n--b\n"+text+"text\n--b--\n")
	c.add("boundary", "never appears", h("b")+"Content-Type: multipart/mixed; boundary=declared\n\nJust some text, no delimiter at all.\n")
	c.add("boundary", "missing final", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"first\n--b\n"+text+"second without close\n")
	c.add("boundary", "trailing whitespace", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b  \n"+text+"first\n--b\t\n"+text+"second\n--b--  \n")
	c.add("boundary", "prefix of another", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: multipart/alternative; boundary=bb\n\n--bb\n"+text+"inner one\n--bb\nContent-Type: text/html\n\n<p>inner two</p>\n--bb--\n--b\n"+text+"outer two\n--b--\n")
	c.add("boundary", "outer is prefix extension", h("b")+"Content-Type: multipart/mixed; boundary=bb\n\n--bb\nContent-Type: multipart/alternative; boundary=b\n\n--b\n"+text+"inner one\n--b--\n--bb\n"+text+"outer two\n--bb--\n")
	c.add("boundary", "empty", h("b")+"Content-Type: multipart/mixed; boundary=\"\"\n\n--\n"+text+"empty boundary\n----\n")
	c.add("boundary", "quoted special chars", h("b")+"Content-Type: multipart/mixed; boundary=\"=_Part_0'()+,-./:=? x\"\n\n--=_Part_0'()+,-./:=? x\n"+text+"special\n--=_Part_0'()+,-./:=? x--\n")
	c.add("boundary", "quoted trailing space", h("b")+"Content-Type: multipart/mixed; boundary=\"b \"\n\n--b \n"+text+"space boundary\n--b --\n")
	c.add("boundary", "long", h("b")+"Content-Type: multipart/mixed; boundary=\""+strings.Repeat("x", 100)+"\"\n\n--"+strings.Repeat("x", 100)+"\n"+text+"long boundary\n--"+strings.Repeat("x", 100)+"--\n")
	c.add("boundary", "close before parts", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b--\n--b\n"+text+"after close\n")
	c.add("boundary", "close with garbage", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"text\n--b--garbage\nepilogue\n")
	c.add("boundary", "delimiter with suffix text", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"text\n--bxyz\nnot a delimiter\n--b--\n")
	c.add("boundary", "preamble and epilogue", h("b")+"Content-Type: multipart/mixed; boundary=b\n\nThis is a multi-part message in MIME format.\n\n--b\n"+text+"body\n--b--\n\nEpilogue text here.\n")
	c.add("boundary", "fake boundary in epilogue", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"body\n--b--\n--b\n"+text+"ghost part\n")
	c.add("boundary", "case mismatch", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--B\n"+text+"upper delimiter\n--B--\n")
	c.add("boundary", "unquoted with equals", h("b")+"Content-Type: multipart/mixed; boundary==_abc=\n\n--=_abc=\n"+text+"equals\n--=_abc=--\n")
	c.add("boundary", "two boundary params", h("b")+"Content-Type: multipart/mixed; boundary=one; boundary=two\n\n--one\n"+text+"one\n--one--\n--two\n"+text+"two\n--two--\n")
	c.add("boundary", "nested same boundary", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: multipart/alternative; boundary=b\n\n--b\n"+text+"inner\n--b--\n--b\n"+text+"outer\n--b--\n")
	c.addRaw("boundary", "lf only", strings.ReplaceAll(h("b")+"Content-Type: multipart/alternative; boundary=b\n\n--b\n"+text+"lf text\n--b\nContent-Type: text/html\n\n<p>lf html</p>\n--b--\n", "\r\n", "\n"))
	c.add("boundary", "base64 glued to boundary", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"text\n--b\nContent-Type: application/octet-stream\nContent-Transfer-Encoding: base64\n\nQUJDREVG--b--\n")
	c.add("boundary", "space before boundary", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n --b\n"+text+"indented\n --b--\n")
	c.add("boundary", "boundary in header value", h("b")+"Content-Type: multipart/mixed;\n boundary=\"folded\"\n\n--folded\n"+text+"folded param\n--folded--\n")
	c.add("boundary", "no crlf before close", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"text--b--\n")
	c.add("boundary", "close without newline at eof", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"text\n--b--")
	c.add("boundary", "multipart part ends at eof", h("b")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/html\n\n<p>no close")
}

func quotedPrintable(c *corpus) {
	add := func(slug, ctype, body string) {
		c.add("qp", slug, h("qp")+"Content-Type: "+ctype+"\nContent-Transfer-Encoding: quoted-printable\n\n"+body)
	}
	tp := "text/plain; charset=utf-8"
	add("soft breaks", tp, "This is a long line that is=\n continued on the next line=\n and once more.\n")
	add("equals at end of body", tp, "ends with equals=")
	add("lowercase hex", tp, "caf=c3=a9 cr=c3=a8me\n")
	add("invalid escape", tp, "bad =ZZ escape and =4 and =\x80\n")
	add("trailing whitespace", tp, "line with spaces   \nline with tab\t\nend\n")
	add("soft break with trailing space", tp, "soft = \nbreak with space after equals\n")
	add("long line", tp, strings.Repeat("abcdefghij", 50)+"\n")
	add("encoded crlf", tp, "one=0D=0Atwo=0Athree\n")
	add("nul byte", tp, "before=00after\n")
	add("literal equals", tp, "a = b and a=3Db and =\n")
	add("raw 8bit", tp, "raw caf\xc3\xa9 bytes\n")
	add("lf soft break", tp, "a=\nb\n")
	add("only soft break", tp, "=\n")
	add("equals then crlf at end", tp, "trailing soft=\n")
	add("latin1", "text/plain; charset=iso-8859-1", "Un caf=E9 cr=E8me, s'il vous pla=EEt.\n")
	add("html", "text/html; charset=utf-8", "<p style=3D\"color:red\">Gr=C3=BC=C3=9Fe</p>=\n<p>next</p>\n")
	c.add("qp", "case of encoding", h("qp")+"Content-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: Quoted-Printable\n\ncaf=C3=A9\n")
	c.add("qp", "soft break before boundary", h("qp")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: quoted-printable\n\nends with soft break=\n--b--\n")
	c.add("qp", "qp attachment", h("qp")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nbody\n--b\nContent-Type: application/octet-stream; name=x.bin\nContent-Transfer-Encoding: quoted-printable\n\n=00=01=02=FF=\n=89PNG\n--b--\n")
}

func base64Bodies(c *corpus) {
	add := func(slug, cte, body string) {
		c.add("base64", slug, h("b64")+"Content-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: "+cte+"\n\n"+body)
	}
	add("no padding", "base64", "SGVsbG8gd29ybGQ\n")
	add("wrong padding", "base64", "SGVsbG8gd29ybGQ===\n")
	add("equals mid stream", "base64", "SGVs=bG8gd29ybGQ=\n")
	add("invalid characters", "base64", "SGVs!bG8*gd29y#bGQ=\n")
	add("whitespace inside", "base64", "SGVs bG8g\td29y\n bGQ=\n")
	add("long single line", "base64", b64(strings.Repeat("long base64 line ", 60))+"\n")
	add("76 char lines", "base64", b64lines(strings.Repeat("wrapped base64 text ", 20)))
	add("uppercase cte", "BASE64", b64lines("uppercase cte"))
	add("cte with spaces", " base64 ", b64lines("cte with spaces"))
	add("empty", "base64", "")
	add("garbage after padding", "base64", "SGk=garbage\n")
	add("url safe alphabet", "base64", "-_-_SGk\n")
	add("utf8 text", "base64", b64lines("Gr\xc3\xbc\xc3\x9fe \xe6\x97\xa5\xe6\x9c\xac"))
	add("unknown cte", "x-uuencode", "begin 644 x\n#86)C\n`\nend\n")
	add("binary cte", "binary", "binary body\n")
	add("8bit cte", "8bit", "8bit caf\xc3\xa9\n")
	add("7bit with 8bit bytes", "7bit", "7bit caf\xc3\xa9\n")
	add("cte with comment", "base64 (comment)", b64lines("cte comment"))
	add("only padding", "base64", "====\n")
	add("one char", "base64", "Q\n")
	c.add("base64", "latin1 text", h("b64")+"Content-Type: text/plain; charset=iso-8859-1\nContent-Transfer-Encoding: base64\n\n"+b64lines(latinSample))
	c.add("base64", "html", h("b64")+"Content-Type: text/html; charset=utf-8\nContent-Transfer-Encoding: base64\n\n"+b64lines("<p>Hello <b>base64</b> html</p>"))
	c.add("base64", "attachment directly before boundary", h("b64")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nbody\n--b\nContent-Type: image/png\nContent-Disposition: attachment; filename=p.png\nContent-Transfer-Encoding: base64\n\n"+strings.TrimSuffix(b64lines("\x89PNG\r\n\x1a\nrest"), "\n")+"\n--b--\n")
}

func lineEndings(c *corpus) {
	lf := func(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }
	c.addRaw("lineend", "lf only plain", lf(textMsg("lf only", "line one\nline two\n")))
	c.addRaw("lineend", "lf only multipart", lf(h("lf multipart")+"Content-Type: multipart/mixed; boundary=b\n\n--b\nContent-Type: text/plain\n\nlf part\n--b\nContent-Type: application/pdf; name=a.pdf\nContent-Transfer-Encoding: base64\n\n"+b64lines("%PDF-1.4 lf")+"--b--\n"))
	c.addRaw("lineend", "mixed crlf and lf", "From: ann@sender.example\r\nTo: bob@orbit.example\nSubject: mixed\r\nContent-Type: text/plain\n\r\nline crlf\r\nline lf\nend\r\n")
	c.addRaw("lineend", "bare cr", "From: ann@sender.example\rTo: bob@orbit.example\rSubject: bare cr\r\rbody line\rsecond\r")
	c.addRaw("lineend", "bare cr in body", "From: ann@sender.example\r\nTo: bob@orbit.example\r\nSubject: cr body\r\n\r\nbody\rwith\rcarriage returns\r\n")
	c.addRaw("lineend", "cr cr lf", "From: ann@sender.example\r\r\nTo: bob@orbit.example\r\r\nSubject: crcrlf\r\r\n\r\r\nbody\r\r\n")
	c.addRaw("lineend", "lf headers crlf body", "From: ann@sender.example\nTo: bob@orbit.example\nSubject: lf headers\n\nbody\r\nline two\r\n")
	c.addRaw("lineend", "lf dsn", lf(dsnMsg("multipart/report; report-type=delivery-status; boundary=\"r\"", "Reporting-MTA: dns; mx.example.org\n\nFinal-Recipient: rfc822; lf@example.org\nAction: failed\nStatus: 5.1.1\n")))
	c.addRaw("lineend", "nul bytes", "From: ann@sender.example\r\nTo: bob@orbit.example\r\nSubject: nul\x00byte\r\n\r\nbody\x00with nul\r\n")
	c.addRaw("lineend", "no trailing newline", "From: ann@sender.example\r\nTo: bob@orbit.example\r\nSubject: no newline\r\n\r\nlast line")
	c.addRaw("lineend", "empty header block", "\r\n\r\nbody without headers\r\n")
	c.addRaw("lineend", "only blank line", "\r\n")
	c.addRaw("lineend", "headers only lf no blank", "From: ann@sender.example\nSubject: only headers\n")
	c.addRaw("lineend", "lf alternative html", lf(h("lf alt")+"Content-Type: multipart/alternative; boundary=\"a\"\n\n--a\nContent-Type: text/plain\n\nplain\n--a\nContent-Type: text/html\n\n<p>html</p>\n--a--\n"))
	c.addRaw("lineend", "trailing space before crlf", "From: ann@sender.example   \r\nTo: bob@orbit.example\t\r\nSubject: trailing   \r\n\r\nbody   \r\n")
	c.addRaw("lineend", "lf base64", lf(h("lf b64")+"Content-Type: text/plain\nContent-Transfer-Encoding: base64\n\n"+b64lines("lf base64 body")))
	c.addRaw("lineend", "lf qp soft break", lf(h("lf qp")+"Content-Type: text/plain\nContent-Transfer-Encoding: quoted-printable\n\nsoft=\nbreak\n"))
}

func headers(c *corpus) {
	body := "\nbody\n"
	base := "From: ann@sender.example\nTo: bob@orbit.example\n"
	c.add("header", "fold with tab", base+"Subject: folded\n\twith tab\n"+body)
	c.add("header", "fold with spaces", base+"Subject: folded\n     with spaces\n  and more\n"+body)
	c.add("header", "no value", base+"Subject:\n"+body)
	c.add("header", "only whitespace value", base+"Subject:    \n"+body)
	c.add("header", "no colon line", base+"Subject: before\nThis line has no colon\nX-After: after\n"+body)
	c.add("header", "space before colon", base+"Subject : spaced name\n"+body)
	c.add("header", "tab before colon", base+"Subject\t: tab name\n"+body)
	c.add("header", "subject twice", base+"Subject: first subject\nSubject: second subject\n"+body)
	c.add("header", "from twice", "From: first@sender.example\nFrom: second@sender.example\nTo: bob@orbit.example\nSubject: two from\n"+body)
	c.add("header", "to twice", "From: ann@sender.example\nTo: one@orbit.example\nTo: two@orbit.example\nCc: c1@orbit.example\nCc: c2@orbit.example\nSubject: two to\n"+body)
	c.add("header", "message id twice", base+"Subject: two ids\nMessage-ID: <one@x>\nMessage-ID: <two@x>\n"+body)
	c.add("header", "date twice", base+"Subject: two dates\nDate: Thu, 22 Oct 2026 09:30:00 +0000\nDate: Fri, 23 Oct 2026 09:30:00 +0000\n"+body)
	c.add("header", "eof without blank line", base+"Subject: no blank line\n")
	c.add("header", "eof without newline", base+"Subject: no newline at all")
	c.add("header", "no body", base+"Subject: empty body\n\n")
	c.add("header", "folded encoded subject", base+"Subject: =?utf-8?q?folded?=\n =?utf-8?q?_encoded?=\n plain tail\n"+body)
	c.add("header", "long single line", base+"Subject: "+strings.Repeat("long ", 2000)+"\n"+body)
	c.add("header", "raw utf8 values", "From: J\xc3\xb6rg <j\xc3\xb6rg@sender.example>\nTo: bob@orbit.example\nSubject: Gr\xc3\xbc\xc3\x9fe aus K\xc3\xb6ln\n"+body)
	c.add("header", "raw latin1 values", "From: J\xf6rg <jorg@sender.example>\nTo: bob@orbit.example\nSubject: Gr\xfc\xdfe aus K\xf6ln\n"+body)
	c.add("header", "non ascii header name", base+"X-\xc3\x9c: value\nSubject: odd name\n"+body)
	c.add("header", "leading continuation line", " leading continuation\n"+base+"Subject: after leading\n"+body)
	c.add("header", "mbox from line", "From ann@sender.example Thu Oct 22 09:30:00 2026\n"+base+"Subject: mbox\n"+body)
	c.add("header", "empty name", base+": value without name\nSubject: empty name\n"+body)
	c.add("header", "content type twice", base+"Subject: two ct\nContent-Type: text/html\nContent-Type: text/plain\n\n<p>which type</p>\n")
	c.add("header", "content type no subtype", base+"Subject: no subtype\nContent-Type: text\n"+body)
	c.add("header", "content type garbage", base+"Subject: garbage ct\nContent-Type: ;;;\n"+body)
	c.add("header", "content type uppercase html", base+"Subject: upper ct\nContent-Type: TEXT/HTML; CHARSET=UTF-8\n\n<P>Upper</P>\n")
	c.add("header", "content type only slash", base+"Subject: slash\nContent-Type: /\n"+body)
	c.add("header", "content type image root", base+"Subject: image root\nContent-Type: image/png\nContent-Transfer-Encoding: base64\n\n"+b64lines("\x89PNG\r\n\x1a\nroot"))
	c.add("header", "content type application root", base+"Subject: pdf root\nContent-Type: application/pdf\nContent-Disposition: attachment; filename=root.pdf\n\n%PDF-1.4 root\n")
	c.add("header", "whitespace only continuation", base+"Subject: before\n   \n after empty fold\n"+body)
	c.add("header", "many received", strings.Repeat("Received: from a by b; Thu, 22 Oct 2026 09:30:00 +0000\n", 50)+base+"Subject: received\n"+body)
	c.add("header", "lowercase names", "from: ann@sender.example\nto: bob@orbit.example\nsubject: lowercase names\nmessage-id: <lower@x>\ndate: Thu, 22 Oct 2026 09:30:00 +0000\n"+body)
	c.add("header", "uppercase names", "FROM: ann@sender.example\nTO: bob@orbit.example\nSUBJECT: uppercase names\nMESSAGE-ID: <upper@x>\n"+body)
	c.add("header", "subject leading trailing space", base+"Subject:    spaced subject   \n"+body)
	c.add("header", "subject no space after colon", base+"Subject:nospace\n"+body)
	c.add("header", "subject with control chars", base+"Subject: a\x01b\x7fc\x0bd\n"+body)
	c.add("header", "x header with colon in value", base+"Subject: a: b: c\n"+body)
	c.add("header", "body starts with whitespace", base+"Subject: indent\n\n   indented body\n\tand tab\n")
}

func limits(c *corpus) {
	// Header block whose final "\n" lands at offset `end` (0-based), padded with one folded header.
	headerOf := func(end int, tail string) string {
		prefix := "From: a@sender.example\r\nSubject: big\r\nX-Big: "
		suffix := "end\r\n\r\n"
		fill := end + 1 - len(prefix) - len(suffix)
		var b strings.Builder
		b.WriteString(prefix)
		for fill >= 65 {
			b.WriteString(strings.Repeat("x", 62) + "\r\n ")
			fill -= 65
		}
		b.WriteString(strings.Repeat("y", fill))
		b.WriteString(suffix)
		if b.Len() != end+1 {
			panic("header size")
		}
		return b.String() + tail
	}
	const max = 256 * 1024
	for _, end := range []int{max - 2, max - 1, max, max + 1, max + 2} {
		c.addRaw("limit", fmt.Sprintf("header block ends at %d", end), headerOf(end, "body\r\n"))
	}
	c.addRaw("limit", "header block under limit no tail", headerOf(max-10, ""))
	c.addRaw("limit", "header runs to eof under limit", strings.TrimSuffix(headerOf(max-100, ""), "\r\n"))
	c.addRaw("limit", "header runs to eof over limit", strings.TrimSuffix(headerOf(max+100, ""), "\r\n"))
	c.addRaw("limit", "header one long line over limit", "From: a@sender.example\r\nX-Long: "+strings.Repeat("z", max)+"\r\n\r\nbody\r\n")
	c.addRaw("limit", "small header large body", "From: a@sender.example\r\nSubject: big body\r\n\r\n"+strings.Repeat("body line of text\r\n", 16000))

	c.addRaw("limit", "999 header fields", string(manyHeaders(998)))
	c.addRaw("limit", "1000 header fields", string(manyHeaders(999)))
	c.addRaw("limit", "1001 header fields", string(manyHeaders(1000)))
	folded := func(n int) string {
		var b strings.Builder
		b.WriteString("From: a@sender.example\r\n")
		for i := 0; i < n-1; i++ {
			fmt.Fprintf(&b, "X-F-%d: value\r\n continued\r\n", i)
		}
		b.WriteString("\r\nbody\r\n")
		return b.String()
	}
	c.addRaw("limit", "1000 fields with folds", folded(1000))
	c.addRaw("limit", "1001 fields with folds", folded(1001))
	partHeaders := func(n int) string {
		var b strings.Builder
		b.WriteString("From: a@sender.example\r\nSubject: part headers\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\n")
		for i := 0; i < n-1; i++ {
			fmt.Fprintf(&b, "X-P-%d: v\r\n", i)
		}
		b.WriteString("Content-Type: text/plain\r\n\r\npart text\r\n--b--\r\n")
		return b.String()
	}
	c.addRaw("limit", "part with 1000 headers", partHeaders(1000))
	c.addRaw("limit", "part with 1001 headers", partHeaders(1001))

	for _, n := range []int{19, 20, 21} {
		c.addRaw("limit", fmt.Sprintf("depth bomb %d", n), string(depthBomb(n)))
	}
	nestedDepth := func(levels int) string {
		msg := "From: leaf@x\r\nSubject: leaf\r\n\r\nleaf text\r\n"
		for l := 0; l < levels; l++ {
			msg = fmt.Sprintf("From: l%d@x\r\nSubject: level %d\r\nMIME-Version: 1.0\r\nContent-Type: message/rfc822\r\n\r\n", l, l) + msg
		}
		return msg
	}
	for _, n := range []int{19, 20, 21} {
		c.addRaw("limit", fmt.Sprintf("nested message depth %d", n), nestedDepth(n))
	}
	for _, n := range []int{498, 499, 500} {
		c.addRaw("limit", fmt.Sprintf("parts bomb %d", n), string(partsBomb(n)))
	}
	nestedParts := func(outer, inner int) string {
		var b strings.Builder
		b.WriteString("From: a@sender.example\r\nSubject: nested parts\r\nContent-Type: multipart/mixed; boundary=o\r\n\r\n")
		for i := 0; i < outer; i++ {
			fmt.Fprintf(&b, "--o\r\nContent-Type: message/rfc822\r\n\r\nSubject: inner %d\r\nContent-Type: multipart/mixed; boundary=i\r\n\r\n", i)
			for j := 0; j < inner; j++ {
				fmt.Fprintf(&b, "--i\r\nContent-Type: text/plain\r\n\r\np%d.%d\r\n", i, j)
			}
			b.WriteString("--i--\r\n")
		}
		b.WriteString("--o--\r\n")
		return b.String()
	}
	c.addRaw("limit", "parts across nested messages under", nestedParts(10, 47))
	c.addRaw("limit", "parts across nested messages over", nestedParts(10, 50))
	for _, n := range []int{99, 100, 101} {
		c.addRaw("limit", fmt.Sprintf("references %d", n), string(references(n)))
	}
}

func addresses(c *corpus) {
	to := func(slug, value string) {
		c.add("address", slug, "From: Ann <ann@sender.example>\nTo: "+value+"\nSubject: addr\n"+hf+"\nbody\n")
	}
	to("undisclosed recipients", "Undisclosed recipients:;")
	to("named group with members", "Team: a@orbit.example, Bob <b@orbit.example>;")
	to("group with comments", "Team (the team): a@orbit.example (A), \"B, b\" <b@orbit.example>;")
	to("two groups", "One: a@orbit.example;, Two: b@orbit.example, c@orbit.example;")
	to("group then address", "Empty:;, d@orbit.example")
	to("unterminated group", "Team: a@orbit.example, b@orbit.example")
	to("comment after address", "a@orbit.example (Ann Example)")
	to("comment before address", "(note) a@orbit.example")
	to("nested comment", "a@orbit.example (outer (inner) done)")
	to("quoted local escaped quote", "\"john\\\"doe\"@orbit.example")
	to("quoted local with space", "\"john doe\"@orbit.example")
	to("name without angle brackets", "Ann a@orbit.example")
	to("empty angle", "<>")
	to("name and empty angle", "Nobody <>")
	to("multiple at", "a@b@orbit.example")
	to("uppercase", "ANN@ORBIT.EXAMPLE")
	to("idn", "ann@b\xc3\xbccher.example")
	to("idn uppercase", "Ann <ANN@B\xc3\x9cCHER.EXAMPLE>")
	to("punycode", "ann@xn--bcher-kva.example")
	to("display name comma unquoted", "Doe, John <john@orbit.example>")
	to("display name comma quoted", "\"Doe, John\" <john@orbit.example>")
	to("unterminated quote", "\"Ann <a@orbit.example>")
	to("unterminated angle", "Ann <a@orbit.example")
	to("only name", "Ann Example")
	to("route", "<@relay.example:a@orbit.example>")
	to("trailing dot domain", "a@orbit.example.")
	to("space in local", "a b@orbit.example")
	to("ip literal", "a@[192.0.2.1]")
	to("quoted name with angle", "\"<evil@x>\" <real@orbit.example>")
	to("plus tag", "Ann <ann+news@orbit.example>")
	to("semicolon separators", "a@orbit.example; b@orbit.example")
	to("leading and trailing commas", ", a@orbit.example, , b@orbit.example,")
	to("raw utf8 name", "J\xc3\xb6rg M\xc3\xbcller <jorg@orbit.example>")
	to("name with extra whitespace", "  Ann    Example   <a@orbit.example>")
	to("name with tab", "Ann\tExample <a@orbit.example>")
	to("quoted empty name", "\"\" <a@orbit.example>")
	to("quoted whitespace name", "\"   \" <a@orbit.example>")
	to("angle with spaces", "Ann < a@orbit.example >")
	to("two angles", "Ann <a@orbit.example> <b@orbit.example>")
	to("address without domain", "Ann <ann>")
	to("domain only", "<@orbit.example>")
	to("folded list", "a@orbit.example,\n b@orbit.example,\n\tc@orbit.example")
	to("whitespace only", "   ")
	to("escaped chars in name", "\"Ann \\\\ \\\"Q\\\" Example\" <a@orbit.example>")
	to("comment holding address", "(b@orbit.example) a@orbit.example")
	var many []string
	for i := 0; i < 60; i++ {
		many = append(many, fmt.Sprintf("User %d <u%d@orbit.example>", i, i))
	}
	to("sixty recipients", strings.Join(many, ", "))

	hdr := func(slug, headers string) {
		c.add("address_headers", slug, headers+"Subject: addr\n"+hf+"\nbody\n")
	}
	hdr("sender group", "From: ann@sender.example\nSender: Bots: bot@sender.example;\nTo: bob@orbit.example\n")
	hdr("sender empty", "From: ann@sender.example\nSender:\nTo: bob@orbit.example\n")
	hdr("sender two addresses", "From: ann@sender.example\nSender: a@sender.example, b@sender.example\nTo: bob@orbit.example\n")
	hdr("reply to multiple", "From: ann@sender.example\nReply-To: One <one@sender.example>, two@sender.example, Group: g@sender.example;\nTo: bob@orbit.example\n")
	hdr("reply to empty", "From: ann@sender.example\nReply-To:\nTo: bob@orbit.example\n")
	hdr("reply to invalid", "From: ann@sender.example\nReply-To: not an address\nTo: bob@orbit.example\n")
	hdr("from multiple", "From: First <first@sender.example>, second@sender.example\nTo: bob@orbit.example\n")
	hdr("from group", "From: Senders: a@sender.example, b@sender.example;\nTo: bob@orbit.example\n")
	hdr("from empty group first", "From: Empty:;, real@sender.example\nTo: bob@orbit.example\n")
	hdr("from name only", "From: Just A Name\nTo: bob@orbit.example\n")
	hdr("from empty", "From:\nTo: bob@orbit.example\n")
	hdr("from angle empty then real", "From: <>, real@sender.example\nTo: bob@orbit.example\n")
	hdr("cc and bcc", "From: ann@sender.example\nTo: bob@orbit.example\nCc: Carol <carol@orbit.example>, dave@orbit.example\nBcc: hidden@orbit.example\n")
	hdr("no to", "From: ann@sender.example\n")
	hdr("resent headers", "From: ann@sender.example\nTo: bob@orbit.example\nResent-From: fwd@sender.example\nResent-To: other@orbit.example\n")
	hdr("encoded name and quoted", "From: \"Ann =?utf-8?q?M=C3=BCller?=\" <ann@sender.example>\nTo: bob@orbit.example\n")
	hdr("from uppercase", "From: ANN EXAMPLE <ANN@SENDER.EXAMPLE>\nTo: BOB@ORBIT.EXAMPLE\n")
}

func dates(c *corpus) {
	for _, d := range []string{
		"Thu, 22 Oct 2026 09:30:00 +0200",
		"22 Oct 2026 09:30:00 +0000",
		"Thu, 22 Oct 2026 09:30 +0000",
		"Thu, 22 Oct 26 09:30:00 +0000",
		"Thu, 22 Oct 99 09:30:00 +0000",
		"Thu, 22 Oct 49 09:30:00 +0000",
		"Thu, 22 Oct 50 09:30:00 +0000",
		"Thu, 22 Oct 2026 09:30:00 EST",
		"Thu, 22 Oct 2026 09:30:00 PDT",
		"Thu, 22 Oct 2026 09:30:00 UT",
		"Thu, 22 Oct 2026 09:30:00 GMT",
		"Thu, 22 Oct 2026 09:30:00 Z",
		"Thu, 22 Oct 2026 09:30:00 A",
		"Thu, 22 Oct 2026 09:30:00 CEST",
		"Thu, 22 Oct 2026 09:30:00 -0800",
		"Thu, 22 Oct 2026 09:30:00 -0000",
		"Thu, 22 Oct 2026 09:30:00 +1400",
		"Thu, 22 Oct 2026 09:30:00 +2400",
		"Thu, 22 Oct 2026 09:30:00",
		"Thu, 22 Oct 2026 09:30:00 +0000 (UTC)",
		"Thu (day), 22 Oct 2026 (date) 09:30:00 +0000",
		"Thu, 22 Foo 2026 09:30:00 +0000",
		"Thu, 32 Oct 2026 09:30:00 +0000",
		"Thu, 31 Feb 2026 09:30:00 +0000",
		"Thu, 22 Oct 2026 25:30:00 +0000",
		"Thu, 22 Oct 2026 09:61:00 +0000",
		"Thu, 22 Oct 2026 09:30:60 +0000",
		"Thu, 22 Oct 1899 09:30:00 +0000",
		"Thu, 22 Oct 1970 00:00:00 +0000",
		"Thu, 01 Jan 1970 00:00:00 +0100",
		"Thu, 22 Oct 3001 09:30:00 +0000",
		"Thu, 22 Oct 9999 23:59:59 +0000",
		"garbage date",
		"",
		"2026-10-22T09:30:00Z",
		"Thu Oct 22 09:30:00 2026",
		"thu, 22 oct 2026 09:30:00 +0000",
		"THU, 22 OCT 2026 09:30:00 +0000",
		"Thu,22 Oct 2026 09:30:00 +0000",
		"Thu, 22 October 2026 09:30:00 +0000",
		"Thu, 2 Oct 2026 9:3:0 +0000",
		"Thu, 22 Oct 2026 09:30:00 +00",
		"Thu, 22 Oct 2026 09:30:00 0200",
		"Thu, 22\n Oct 2026 09:30:00 +0000",
		"Fri, 22 Oct 2026 09:30:00 +0000",
		"Thu, 29 Feb 2028 12:00:00 +0000",
		"Thu, 22 Oct 2026 09:30:00.123 +0000",
		"Thu, 22 Oct -2026 09:30:00 +0000",
	} {
		c.add("date", d, "From: ann@sender.example\nTo: bob@orbit.example\nSubject: date\nDate: "+d+"\n\nbody\n")
	}
}

func messageIDs(c *corpus) {
	add := func(slug, headers string) {
		c.add("msgid", slug, "From: ann@sender.example\nTo: bob@orbit.example\nSubject: ids\n"+headers+"\nbody\n")
	}
	add("no brackets", "Message-ID: abc@sender.example\n")
	add("multiple ids", "Message-ID: <one@x> <two@x>\n")
	add("empty", "Message-ID:\n")
	add("empty brackets", "Message-ID: <>\n")
	add("spaces inside brackets", "Message-ID: < spaced @x >\n")
	add("comment", "Message-ID: (comment) <c@x> (after)\n")
	add("lowercase name", "Message-Id: <lower@x>\n")
	add("unclosed bracket", "Message-ID: <open@x\n")
	add("garbage", "Message-ID: !!! not an id ???\n")
	add("in reply to text", "In-Reply-To: Your message of Thu, 22 Oct 2026 <orig@x>\n")
	add("in reply to multiple", "In-Reply-To: <a@x> <b@x>\n")
	add("in reply to no brackets", "In-Reply-To: a@x\n")
	add("in reply to comment garbage", "In-Reply-To: <a@x> (comment) foo\n")
	add("references folded", "References: <r1@x>\n <r2@x>\n\t<r3@x>\n")
	add("references commas", "References: <r1@x>,<r2@x>, <r3@x>\n")
	add("references no brackets", "References: r1@x r2@x\n")
	add("references duplicates", "References: <r1@x> <r1@x> <r2@x> <r1@x>\n")
	add("references unclosed", "References: <r1@x> <r2@x\n")
	add("references empty", "References:\n")
	add("references twice", "References: <r1@x>\nReferences: <r2@x>\n")
	add("references raw utf8", "References: <r\xc3\xa9f@x>\n")
	add("message id raw utf8", "Message-ID: <\xc3\xa9t\xc3\xa9@x>\n")
	add("message id with quotes", "Message-ID: <\"quoted local\"@x>\n")
	add("message id angle in angle", "Message-ID: <<nested>@x>\n")
}

func attachments(c *corpus) {
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01"
	jpeg := "\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01"
	gif := "GIF89a\x01\x00\x01\x00\x80\x00\x00"
	webp := "RIFF\x24\x00\x00\x00WEBPVP8 \x18\x00\x00\x00"
	avif := "\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1miaf"
	svg := "<svg xmlns=\"http://www.w3.org/2000/svg\"><circle r=\"1\"/></svg>"
	pdf := "%PDF-1.4\n%\xe2\xe3\xcf\xd3\n1 0 obj\n<<>>\nendobj\n%%EOF\n"
	tnef := "\x78\x9f\x3e\x22\x01\x00\x01\x06\x90\x08\x00\x04\x00\x00\x00"
	one := func(slug, partHeaders, body string) {
		c.add("attachment", slug, h("att")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\nSee attachment.\n--m\n"+partHeaders+"\n"+body+"--m--\n")
	}
	b := "Content-Transfer-Encoding: base64\n"
	one("inline png with cid", "Content-Type: image/png\nContent-ID: <png@x>\nContent-Disposition: inline\n"+b, b64lines(png))
	one("jpeg cid no brackets", "Content-Type: image/jpeg\nContent-ID: jpeg@x\n"+b, b64lines(jpeg))
	one("gif cid with spaces", "Content-Type: image/gif\nContent-ID:   < gif@x >  \n"+b, b64lines(gif))
	one("webp attachment", "Content-Type: image/webp\nContent-Disposition: attachment; filename=a.webp\n"+b, b64lines(webp))
	one("avif inline no cid", "Content-Type: image/avif\nContent-Disposition: inline; filename=a.avif\n"+b, b64lines(avif))
	one("svg inline", "Content-Type: image/svg+xml\nContent-ID: <svg@x>\n", svg+"\n")
	one("png declared jpeg", "Content-Type: image/jpeg; name=wrong.jpg\n"+b, b64lines(png))
	one("png declared octet stream", "Content-Type: application/octet-stream; name=x.bin\n"+b, b64lines(png))
	one("jpeg declared pdf", "Content-Type: application/pdf; name=x.pdf\n"+b, b64lines(jpeg))
	one("truncated png magic", "Content-Type: image/png; name=t.png\n"+b, b64lines("\x89PNG\r\n"))
	one("cid empty brackets", "Content-Type: image/png\nContent-ID: <>\n"+b, b64lines(png))
	one("cid whitespace", "Content-Type: image/png\nContent-ID:    \n"+b, b64lines(png))
	one("cid with attachment disposition", "Content-Type: image/png\nContent-ID: <att@x>\nContent-Disposition: attachment; filename=logo.png\n"+b, b64lines(png))
	one("disposition missing no cid", "Content-Type: image/png\n"+b, b64lines(png))
	one("disposition unknown type", "Content-Type: application/pdf\nContent-Disposition: foo; filename=f.pdf\n"+b, b64lines(pdf))
	one("disposition params only", "Content-Type: application/pdf\nContent-Disposition: ; filename=p.pdf\n"+b, b64lines(pdf))
	one("disposition uppercase inline", "Content-Type: image/png\nContent-Disposition: INLINE\n"+b, b64lines(png))
	one("filename only", "Content-Type: application/pdf\nContent-Disposition: attachment; filename=\"file.pdf\"\n"+b, b64lines(pdf))
	one("name only", "Content-Type: application/pdf; name=\"name.pdf\"\nContent-Disposition: attachment\n"+b, b64lines(pdf))
	one("filename and name differ", "Content-Type: application/pdf; name=\"name.pdf\"\nContent-Disposition: attachment; filename=\"file.pdf\"\n"+b, b64lines(pdf))
	one("filename with spaces trimmed", "Content-Type: application/pdf\nContent-Disposition: attachment; filename=\"   spaced.pdf   \"\n"+b, b64lines(pdf))
	one("filename empty", "Content-Type: application/pdf\nContent-Disposition: attachment; filename=\"\"\n"+b, b64lines(pdf))
	one("filename whitespace", "Content-Type: application/pdf\nContent-Disposition: attachment; filename=\"   \"\n"+b, b64lines(pdf))
	one("filename with path", "Content-Type: application/pdf\nContent-Disposition: attachment; filename=\"C:\\\\dir\\\\..\\\\evil.pdf\"\n"+b, b64lines(pdf))
	one("filename unquoted with spaces", "Content-Type: application/pdf\nContent-Disposition: attachment; filename=my report.pdf\n"+b, b64lines(pdf))
	one("tnef", "Content-Type: application/ms-tnef; name=\"winmail.dat\"\nContent-Disposition: attachment; filename=\"winmail.dat\"\n"+b, b64lines(tnef))
	one("calendar attachment", "Content-Type: text/calendar; method=REQUEST; name=invite.ics\nContent-Disposition: attachment; filename=invite.ics\n", "BEGIN:VCALENDAR\nEND:VCALENDAR\n")
	one("calendar no disposition", "Content-Type: text/calendar; method=REQUEST\n", "BEGIN:VCALENDAR\nEND:VCALENDAR\n")
	one("enriched", "Content-Type: text/enriched\n", "<bold>enriched</bold> text\n")
	one("pdf", "Content-Type: application/pdf; name=r.pdf\nContent-Disposition: attachment; filename=r.pdf\n"+b, b64lines(pdf))
	one("octet stream no name", "Content-Type: application/octet-stream\n"+b, b64lines("\x00\x01\x02\x03"))
	one("no content type disposition attachment", "Content-Disposition: attachment; filename=x.png\n"+b, b64lines(png))
	one("no content type no disposition", b, b64lines("plain words"))
	one("image no content type png name", "Content-Disposition: inline; filename=img.png\n"+b, b64lines(png))
	one("unencoded binary", "Content-Type: application/octet-stream; name=raw.bin\nContent-Transfer-Encoding: binary\n", "\x00\x01raw\xff\xfe\n")
	one("zero byte attachment", "Content-Type: application/octet-stream; name=empty.bin\nContent-Disposition: attachment; filename=empty.bin\n"+b, "")
	one("vcard", "Content-Type: text/vcard; name=ann.vcf\nContent-Disposition: attachment; filename=ann.vcf\n", "BEGIN:VCARD\nFN:Ann\nEND:VCARD\n")
	one("text x-unknown", "Content-Type: text/x-unknown\n", "unknown text type\n")
	one("audio", "Content-Type: audio/mpeg; name=a.mp3\n"+b, b64lines("ID3\x03\x00"))
	one("message delivery status alone", "Content-Type: message/delivery-status\n", "Reporting-MTA: dns; x\n\nFinal-Recipient: rfc822; a@x\nAction: failed\nStatus: 5.0.0\n")
	one("heic", "Content-Type: image/heic\n"+b, b64lines("\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic"))
	one("riff wave", "Content-Type: audio/wav\n"+b, b64lines("RIFF\x24\x00\x00\x00WAVEfmt "))
	one("avif brand compatible", "Content-Type: application/octet-stream\n"+b, b64lines("\x00\x00\x00\x1cftypmif1\x00\x00\x00\x00mif1avifmiaf"))
}

func htmlBodies(c *corpus) {
	add := func(slug, html string) {
		c.add("html", slug, h("html")+"Content-Type: text/html; charset=utf-8\n\n"+html+"\n")
	}
	add("named entities", "<p>Fish &amp; chips &lt;tag&gt; &quot;q&quot; &apos;a&apos; &nbsp;nbsp &copy; &eacute; &hellip; &mdash;</p>")
	add("numeric entities", "<p>&#65;&#66;&#67; &#233; &#8212; &#128512;</p>")
	add("hex entities", "<p>&#x41;&#X42; &#xe9; &#x1F600; &#xFFFD;</p>")
	add("invalid entities", "<p>&bogus; &#; &#x; &#xZZ; &;</p>")
	add("nul entity", "<p>a&#0;b &#x0;c</p>")
	add("surrogate entities", "<p>&#xD800; &#xDFFF; &#55357;&#56832;</p>")
	add("huge numbers", "<p>&#99999999999; &#x110000; &#4294967296; &#x7FFFFFFF;</p>")
	add("entities without semicolon", "<p>&amp fish &lt tag &copy 2026 &#65 &#x42 end</p>")
	add("script", "<p>before</p><script>var x = '<p>not text</p>';</script><p>after</p>")
	add("style", "<style>p { color: red; }</style><p>styled</p>")
	add("head and title", "<html><head><title>Title text</title><meta charset=\"utf-8\"></head><body><p>body</p></body></html>")
	add("template", "<template><p>hidden template</p></template><p>visible</p>")
	add("comments", "<p>a<!-- hidden comment -->b</p><!-- multi\nline --><p>c</p>")
	add("unclosed comment", "<p>a</p><!-- never closed <p>b</p>")
	add("br and p", "line one<br>line two<br/>line three<BR />line four<p>para</p><p>para two</p>")
	add("table", "<table><tr><th>Name</th><th>Value</th></tr><tr><td>a</td><td>1</td></tr><tr><td>b</td><td>2</td></tr></table>")
	add("nested tags", "<div><div><span><b><i>deep</i></b></span></div><div>sibling</div></div>")
	add("uppercase tags", "<HTML><BODY><P>UPPER <B>BOLD</B></P><SCRIPT>bad()</SCRIPT></BODY></HTML>")
	add("unclosed tags", "<p>one<p>two<div>three<b>four")
	add("lists", "<ul><li>one</li><li>two</li></ul><ol><li>first</li></ol>")
	add("pre", "<pre>  preformatted\n    text  </pre>")
	add("headings", "<h1>Heading</h1><h2>Sub</h2><p>text</p>")
	add("links and images", "<a href=\"https://example.org\">link text</a> <img src=\"x.png\" alt=\"alt text\">")
	add("attribute with gt", "<p title=\"a > b\">attr text</p>")
	add("cdata", "<p><![CDATA[cdata text]]></p>")
	add("noscript textarea", "<noscript>no script</noscript><textarea>area text</textarea>")
	add("blockquote", "<p>reply</p><blockquote>quoted <b>old</b> text</blockquote>")
	add("whitespace runs", "<p>  many    spaces\n\n\tand tabs   </p>")
	add("doctype and xml", "<?xml version=\"1.0\"?><!DOCTYPE html><html><body>doc</body></html>")
	add("lone lt", "<p>a < b and c > d</p>")
	add("empty", "")
	add("whitespace only", "   \n\t  ")
	add("only tags", "<html><body><div></div></body></html>")
	add("script unclosed", "<p>before</p><script>never closed <p>after</p>")
	add("style in body uppercase", "<p>a</p><STYLE>p{}</STYLE><p>b</p>")
	add("hr and wbr", "a<hr>b<wbr>c")
	add("long html", "<p>"+strings.Repeat("word ", 400)+"</p>")
	add("svg inline", "<p>x</p><svg><text>svg text</text></svg><p>y</p>")
	add("raw utf8", "<p>Gr\xc3\xbc\xc3\x9fe \xe6\x97\xa5\xe6\x9c\xac</p>")
	c.add("html", "meta charset differs", h("html")+"Content-Type: text/html; charset=iso-8859-1\n\n<html><head><meta charset=\"utf-8\"></head><body>caf\xe9</body></html>\n")
	c.add("html", "no charset", h("html")+"Content-Type: text/html\n\n<p>caf\xc3\xa9</p>\n")
	c.add("html", "qp html", h("html")+"Content-Type: text/html; charset=utf-8\nContent-Transfer-Encoding: quoted-printable\n\n<p class=3D\"x\">soft=\n break</p>\n")
}

func whitespaceText(c *corpus) {
	c.add("whitespace", "text whitespace only with html", h("ws")+"Content-Type: multipart/alternative; boundary=a\n\n--a\nContent-Type: text/plain\n\n   \n\t\n--a\nContent-Type: text/html\n\n<p>html wins</p>\n--a--\n")
	c.add("whitespace", "text whitespace only", textMsg("ws", "   \n\t\n"))
	c.add("whitespace", "text empty", textMsg("ws", ""))
	c.add("whitespace", "mixed parts some whitespace", h("ws")+"Content-Type: multipart/mixed; boundary=m\n\n--m\nContent-Type: text/plain\n\n  \n--m\nContent-Type: text/plain\n\nreal text\n--m\nContent-Type: text/plain\n\n\t\n--m\nContent-Type: text/plain\n\nmore text\n--m--\n")
	c.add("whitespace", "nbsp only", textMsg("ws", "\xc2\xa0\xc2\xa0\n"))
	c.add("whitespace", "ideographic space only", textMsg("ws", "\xe3\x80\x80\n"))
	c.add("whitespace", "zero width space only", textMsg("ws", "\xe2\x80\x8b\n"))
	c.add("whitespace", "unicode spaces in text", textMsg("ws", "a\xc2\xa0b\xe3\x80\x80c\xe2\x80\xa8d\xc2\x85e\xe2\x80\x89f\n"))
	c.add("whitespace", "html whitespace only no text", h("ws")+"Content-Type: text/html\n\n<p>   </p>\n")
	c.add("whitespace", "long body for snippet", textMsg("ws", strings.Repeat("Gr\xc3\xbc\xc3\x9fe \xe6\x97\xa5\xe6\x9c\xac   word\t", 40)+"\n"))
}

func subjects(c *corpus) {
	for _, s := range []string{
		"Re: Fwd: RE:  Quarterly   numbers",
		"AW: SV: Fw: hi",
		"Re[2]: counter",
		"Re(3): parens",
		"[list] Re: hello",
		"Re: [list] hello",
		"RE : spaced colon",
		"Reply all",
		"Re:",
		"  ",
		"=?utf-8?q?Re=3A_encoded_prefix?=",
		"Re: =?utf-8?q?Gr=C3=BC=C3=9Fe?=",
		"[tag1][tag2] Fwd: x",
		"Re: Re: Re: Re: deep",
		"Fwd:Re:nospace",
		"[unclosed Re: x",
		"WG: German forward",
		"\xc3\x84W: Umlaut",
	} {
		c.add("subject", s, "From: ann@sender.example\nTo: bob@orbit.example\nSubject: "+s+"\n\nbody\n")
	}
}

// dsnMsg is a report with a text part, the given delivery-status body and the returned headers.
func dsnMsg(ctype, status string) string {
	return "From: Mail Delivery System <MAILER-DAEMON@mx.example.org>\nTo: bounce+abc@orbit.example.com\nSubject: Undelivered Mail\nMIME-Version: 1.0\nContent-Type: " + ctype + "\n\n--r\nContent-Type: text/plain\n\nDelivery failed.\n\n--r\nContent-Type: message/delivery-status\n\n" + status + "\n--r\nContent-Type: text/rfc822-headers\n\nFrom: ann@orbit.example.com\nSubject: hi\n\n--r--\n"
}

func dsns(c *corpus) {
	rep := "multipart/report; report-type=delivery-status; boundary=\"r\""
	head := "Reporting-MTA: dns; mx.example.org\nArrival-Date: Thu, 22 Oct 2026 10:00:00 +0000\n\n"
	add := func(slug, status string) { c.add("dsn", slug, dsnMsg(rep, head+status)) }
	add("failed", "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\nDiagnostic-Code: smtp; 550 5.1.1 user unknown\n")
	add("delayed", "Final-Recipient: rfc822; a@example.org\nAction: delayed\nStatus: 4.4.7\nWill-Retry-Until: Fri, 23 Oct 2026 10:00:00 +0000\n")
	add("delivered", "Final-Recipient: rfc822; a@example.org\nAction: delivered\nStatus: 2.0.0\n")
	add("relayed", "Final-Recipient: rfc822; a@example.org\nAction: relayed\nStatus: 2.0.0\n")
	add("expanded", "Final-Recipient: rfc822; a@example.org\nAction: expanded\nStatus: 2.0.0\n")
	add("several recipients", "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\n\nFinal-Recipient: rfc822; b@example.org\nAction: delayed\nStatus: 4.2.2\n\nFinal-Recipient: rfc822; c@example.org\nAction: delivered\nStatus: 2.0.0\n")
	add("folded diagnostic", "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.2.2\nDiagnostic-Code: smtp; 552-5.2.2 The email account that you tried to reach is\n over quota.\n\t Please direct the recipient to\n    the help page.\n")
	add("original recipient", "Original-Recipient: rfc822;<Alias@Example.org>\nFinal-Recipient: RFC822; <Real.Name@Internal.Example.org>\nAction: failed\nStatus: 5.1.1\n")
	add("missing final recipient", "Original-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\n\nFinal-Recipient: rfc822; b@example.org\nAction: failed\nStatus: 5.1.2\n")
	add("only per message group", "")
	add("uppercase field names", "FINAL-RECIPIENT: RFC822; UPPER@EXAMPLE.ORG\nACTION: FAILED\nSTATUS: 5.1.1\nDIAGNOSTIC-CODE: SMTP; 550 NO\n")
	add("mixed case action", "Final-Recipient: rfc822; a@example.org\nAction: Failed\nStatus: 5.1.1\n")
	add("action with comment", "Final-Recipient: rfc822; a@example.org\nAction: failed (permanent)\nStatus: 5.1.1\n")
	add("action missing", "Final-Recipient: rfc822; a@example.org\nStatus: 5.1.1\n")
	add("status missing", "Final-Recipient: rfc822; a@example.org\nAction: failed\n")
	add("status with spaces and comment", "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus:    5.1.1 (bad mailbox)   \n")
	add("final recipient no type", "Final-Recipient: <a@example.org>\nAction: failed\nStatus: 5.1.1\n")
	add("final recipient empty after type", "Final-Recipient: rfc822;\nAction: failed\nStatus: 5.1.1\n")
	add("final recipient empty brackets", "Final-Recipient: rfc822; <>\nAction: failed\nStatus: 5.1.1\n")
	add("final recipient two semicolons", "Final-Recipient: rfc822; a@example.org; extra\nAction: failed\nStatus: 5.1.1\n")
	add("final recipient utf8 type", "Final-Recipient: utf-8; J\xc3\xb6rg@Example.org\nAction: failed\nStatus: 5.1.1\n")
	add("final recipient folded", "Final-Recipient: rfc822;\n a@example.org\nAction: failed\nStatus: 5.1.1\n")
	add("diagnostic empty", "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\nDiagnostic-Code:\n")
	add("duplicate fields", "Final-Recipient: rfc822; first@example.org\nFinal-Recipient: rfc822; second@example.org\nAction: delayed\nAction: failed\nStatus: 4.0.0\nStatus: 5.0.0\n")
	add("field without colon", "Final-Recipient: rfc822; a@example.org\nthis line has no colon\nAction: failed\nStatus: 5.1.1\n")
	add("whitespace separator lines", "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\n   \n\t\nFinal-Recipient: rfc822; b@example.org\nAction: failed\nStatus: 5.1.1\n")
	add("continuation first", " leading continuation\nFinal-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\n")
	add("raw latin1 bytes", "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\nDiagnostic-Code: smtp; 550 caf\xe9 inconnu\n")
	add("space before colon", "Final-Recipient : rfc822; a@example.org\nAction : failed\nStatus : 5.1.1\n")
	add("bare cr lines", "Final-Recipient: rfc822; a@example.org\rAction: failed\rStatus: 5.1.1\r")

	var many strings.Builder
	for i := 0; i < 25; i++ {
		fmt.Fprintf(&many, "Final-Recipient: rfc822; user%d@example.org\nAction: failed\nStatus: 5.1.%d\n\n", i, i%10)
	}
	add("twenty five recipients", many.String())

	plain := head + "Final-Recipient: rfc822; a@example.org\nAction: failed\nStatus: 5.1.1\n"
	for _, ct := range []string{
		"multipart/report; report-type=\"delivery-status\"; boundary=\"r\"",
		"multipart/report; report-type=Delivery-Status; boundary=\"r\"",
		"Multipart/REPORT; REPORT-TYPE=delivery-status; boundary=\"r\"",
		"multipart/report; report-type=disposition-notification; boundary=\"r\"",
		"multipart/report; report-type=delivery-status-x; boundary=\"r\"",
		"multipart/report; boundary=\"r\"",
		"multipart/report; report-type=; boundary=\"r\"",
		"multipart/mixed; report-type=delivery-status; boundary=\"r\"",
		"multipart/report;\n report-type=delivery-status;\n boundary=\"r\"",
		"multipart/report; report-type*=us-ascii''delivery-status; boundary=\"r\"",
	} {
		c.add("dsn_type", ct, dsnMsg(ct, plain))
	}

	from := "From: MAILER-DAEMON@mx.example.org\nTo: bounce+abc@orbit.example.com\nSubject: dsn\nMIME-Version: 1.0\n"
	c.add("dsn_part", "base64 status", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: text/plain\n\nFailed.\n--r\nContent-Type: message/delivery-status\nContent-Transfer-Encoding: base64\n\n"+b64lines(crlf(plain))+"--r--\n")
	c.add("dsn_part", "qp status", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: text/plain\n\nFailed.\n--r\nContent-Type: message/delivery-status\nContent-Transfer-Encoding: quoted-printable\n\n"+qp(plain+"Diagnostic-Code: smtp; 550 =long=\n")+"--r--\n")
	c.add("dsn_part", "status uppercase type", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: MESSAGE/DELIVERY-STATUS\n\n"+plain+"--r--\n")
	c.add("dsn_part", "status as text plain", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: text/plain\n\n"+plain+"--r--\n")
	c.add("dsn_part", "global delivery status", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: message/global-delivery-status\n\n"+plain+"--r--\n")
	c.add("dsn_part", "two status parts", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: message/delivery-status\n\n"+head+"Final-Recipient: rfc822; first@example.org\nAction: failed\nStatus: 5.1.1\n--r\nContent-Type: message/delivery-status\n\n"+head+"Final-Recipient: rfc822; second@example.org\nAction: failed\nStatus: 5.1.1\n--r--\n")
	c.add("dsn_part", "status first part", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: message/delivery-status\n\n"+plain+"--r--\n")
	c.add("dsn_part", "status nested in mixed", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: multipart/mixed; boundary=inner\n\n--inner\nContent-Type: message/delivery-status\n\n"+plain+"--inner--\n--r--\n")
	c.add("dsn_part", "status outside report", from+"Content-Type: message/delivery-status\n\n"+plain)
	c.add("dsn_part", "status in mixed root", from+"Content-Type: multipart/mixed; boundary=r\n\n--r\nContent-Type: message/delivery-status\n\n"+plain+"--r--\n")
	c.add("dsn_part", "report without status part", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: text/plain\n\nNo status part.\n--r--\n")
	c.add("dsn_part", "status empty", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: message/delivery-status\n\n--r--\n")
	c.add("dsn_part", "status no final boundary", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: message/delivery-status\n\n"+plain)
	c.add("dsn_part", "status with charset utf8", from+"Content-Type: "+rep+"\n\n--r\nContent-Type: message/delivery-status; charset=utf-8\nContent-Transfer-Encoding: 8bit\n\n"+head+"Final-Recipient: rfc822; j\xc3\xb6rg@example.org\nAction: failed\nStatus: 5.1.1\n--r--\n")

	c.add("dsn_real", "postfix", "Return-Path: <>\nFrom: MAILER-DAEMON@mail.example.org (Mail Delivery System)\nTo: bounce+abc@orbit.example.com\nSubject: Undelivered Mail Returned to Sender\nAuto-Submitted: auto-replied\nMIME-Version: 1.0\nContent-Type: multipart/report; report-type=delivery-status;\n\tboundary=\"4ABC.1792654200/mail.example.org\"\nContent-Transfer-Encoding: 8bit\nMessage-Id: <20261022100000.4ABC@mail.example.org>\n\nThis is a MIME-encapsulated message.\n\n--4ABC.1792654200/mail.example.org\nContent-Description: Notification\nContent-Type: text/plain; charset=us-ascii\n\nThis is the mail system at host mail.example.org.\n\nI'm sorry to have to inform you that your message could not\nbe delivered to one or more recipients.\n\n<gone@example.org>: host mx.example.org[192.0.2.5] said: 550 5.1.1\n    <gone@example.org>: Recipient address rejected: User unknown (in reply to\n    RCPT TO command)\n\n--4ABC.1792654200/mail.example.org\nContent-Description: Delivery report\nContent-Type: message/delivery-status\n\nReporting-MTA: dns; mail.example.org\nX-Postfix-Queue-ID: 4ABC\nX-Postfix-Sender: rfc822; bounce+abc@orbit.example.com\nArrival-Date: Thu, 22 Oct 2026 10:00:00 +0000 (UTC)\n\nFinal-Recipient: rfc822; gone@example.org\nOriginal-Recipient: rfc822;gone@example.org\nAction: failed\nStatus: 5.1.1\nRemote-MTA: dns; mx.example.org\nDiagnostic-Code: smtp; 550 5.1.1 <gone@example.org>: Recipient address\n    rejected: User unknown (in reply to RCPT TO command)\n\n--4ABC.1792654200/mail.example.org\nContent-Description: Undelivered Message Headers\nContent-Type: text/rfc822-headers\n\nFrom: Ann <ann@orbit.example.com>\nTo: gone@example.org\nSubject: hello\n\n--4ABC.1792654200/mail.example.org--\n")
	c.add("dsn_real", "exchange", "From: postmaster@corp.example\nTo: bounce+abc@orbit.example.com\nSubject: Undeliverable: hello\nAuto-Submitted: auto-replied\nMIME-Version: 1.0\nContent-Type: multipart/report; report-type=delivery-status;\n\tboundary=\"_000_abc_\"\nContent-Language: en-US\nX-MS-Exchange-Message-Is-Ndr:\n\n--_000_abc_\nContent-Type: multipart/alternative; differences=Content-Type;\n\tboundary=\"_002_abc_\"\n\n--_002_abc_\nContent-Type: text/plain; charset=\"us-ascii\"\n\nYour message to user@corp.example couldn't be delivered.\n\n--_002_abc_\nContent-Type: text/html; charset=\"us-ascii\"\n\n<html><body><p><b>Your message to user@corp.example couldn't be delivered.</b></p></body></html>\n\n--_002_abc_--\n\n--_000_abc_\nContent-Type: message/delivery-status\n\nReporting-MTA: dns;EXCH01.corp.example\nReceived-From-MTA: dns;mail.orbit.example.com\nArrival-Date: Thu, 22 Oct 2026 10:00:00 +0000\n\nFinal-Recipient: rfc822;user@corp.example\nAction: failed\nStatus: 5.1.10\nDiagnostic-Code: smtp;550 5.1.10 RESOLVER.ADR.RecipientNotFound; Recipient not found by SMTP address lookup\nX-Display-Name: User\n\n\n--_000_abc_\nContent-Type: message/rfc822\n\nFrom: Ann <ann@orbit.example.com>\nTo: user@corp.example\nSubject: hello\nMIME-Version: 1.0\nContent-Type: text/plain\n\nhello\n\n--_000_abc_--\n")
	c.add("dsn_real", "gmail delay", "From: Mail Delivery Subsystem <mailer-daemon@googlemail.com>\nTo: bounce+abc@orbit.example.com\nSubject: Delivery Status Notification (Delay)\nMIME-Version: 1.0\nContent-Type: multipart/report; boundary=\"000000000000abc\"; report-type=delivery-status\n\n--000000000000abc\nContent-Type: multipart/related; boundary=\"000000000000def\"\n\n--000000000000def\nContent-Type: multipart/alternative; boundary=\"000000000000ghi\"\n\n--000000000000ghi\nContent-Type: text/plain; charset=\"UTF-8\"\n\n** Delivery incomplete **\n\n--000000000000ghi\nContent-Type: text/html; charset=\"UTF-8\"\n\n<html><body>Delivery incomplete</body></html>\n\n--000000000000ghi--\n--000000000000def\nContent-Type: image/png; name=\"icon.png\"\nContent-Disposition: attachment; filename=\"icon.png\"\nContent-Transfer-Encoding: base64\nContent-ID: <icon.png>\n\n"+b64lines("\x89PNG\r\n\x1a\nicon")+"--000000000000def--\n--000000000000abc\nContent-Type: message/delivery-status\n\nReporting-MTA: dns; googlemail.com\nArrival-Date: Thu, 22 Oct 2026 09:59:58 -0700 (PDT)\nX-Original-Message-ID: <x@orbit.example.com>\n\nFinal-Recipient: rfc822; slow@example.net\nAction: delayed\nStatus: 4.4.1\nDiagnostic-Code: smtp; The recipient server did not accept our requests to\n connect.\nLast-Attempt-Date: Thu, 22 Oct 2026 10:30:00 -0700 (PDT)\nWill-Retry-Until: Fri, 23 Oct 2026 09:59:58 -0700 (PDT)\n\n--000000000000abc\nContent-Type: message/rfc822\n\nFrom: ann@orbit.example.com\nTo: slow@example.net\nSubject: hi\n\nbody\n\n--000000000000abc--\n")
	c.add("dsn_real", "exim plain bounce", "From: Mail Delivery System <Mailer-Daemon@mx.example.org>\nTo: bounce+abc@orbit.example.com\nSubject: Mail delivery failed: returning message to sender\nAuto-Submitted: auto-replied\n\nThis message was created automatically by mail delivery software.\n\nA message that you sent could not be delivered to one or more of its\nrecipients. This is a permanent error. The following address(es) failed:\n\n  gone@example.org\n    host mx.example.org [192.0.2.5]\n    SMTP error from remote mail server after RCPT TO:<gone@example.org>:\n    550 5.1.1 User unknown\n")
	c.add("dsn_real", "qmail like", "From: MAILER-DAEMON@mx.example.org\nTo: bounce+abc@orbit.example.com\nSubject: failure notice\n\nHi. This is the qmail-send program at mx.example.org.\n\n<gone@example.org>:\nSorry, no mailbox here by that name. (#5.1.1)\n")
}

// ---------------------------------------------------------------- vacation

type vacationCase struct {
	Name                     string      `json:"name"`
	MailFrom                 *string     `json:"mail_from"`
	Headers                  [][2]string `json:"headers"`
	MailboxAddresses         []string    `json:"mailbox_addresses"`
	SenderIsWorkspaceMailbox bool        `json:"sender_is_workspace_mailbox"`
	InInbox                  bool        `json:"in_inbox"`
	DmarcFailed              bool        `json:"dmarc_failed"`
	SenderAuthenticated      bool        `json:"sender_authenticated"`
	RepliedWithin7Days       bool        `json:"replied_within_7_days"`
}

func strp(s string) *string { return &s }

func baseHeaders(extra ...[2]string) [][2]string {
	return append([][2]string{{"From", "Ann <ann@example.org>"}, {"To", "\"Doe, Bob\" <bob@example.com>"}}, extra...)
}

func vcase(name string) vacationCase {
	return vacationCase{
		Name: name, MailFrom: strp("ann@example.org"), Headers: baseHeaders(),
		MailboxAddresses: []string{"bob@example.com"}, InInbox: true, SenderAuthenticated: true,
	}
}

func vacationCases() []vacationCase {
	var out []vacationCase
	with := func(name string, edit func(*vacationCase)) {
		v := vcase(name)
		edit(&v)
		for _, h := range v.Headers {
			mustUTF8(h[0], h[1])
		}
		out = append(out, v)
	}
	hdrs := func(extra ...[2]string) func(*vacationCase) {
		return func(v *vacationCase) { v.Headers = baseHeaders(extra...) }
	}
	only := func(hs ...[2]string) func(*vacationCase) {
		return func(v *vacationCase) { v.Headers = append([][2]string{}, hs...) }
	}
	from := func(s *string) func(*vacationCase) { return func(v *vacationCase) { v.MailFrom = s } }
	to := func(value string) func(*vacationCase) {
		return only([2]string{"From", "ann@example.org"}, [2]string{"To", value})
	}

	// tests/vacation.rs
	with("base case", func(*vacationCase) {})
	with("null sender", from(strp("<>")))
	with("empty sender", from(strp("")))
	with("no sender", from(nil))
	with("auto-replied", hdrs([2]string{"Auto-Submitted", "auto-replied"}))
	with("auto-generated, lowercase name", hdrs([2]string{"auto-submitted", "auto-generated"}))
	with("auto-submitted no", hdrs([2]string{"Auto-Submitted", "no"}))
	with("bulk", hdrs([2]string{"Precedence", "bulk"}))
	with("list", hdrs([2]string{"Precedence", "List"}))
	with("junk", hdrs([2]string{"Precedence", "junk"}))
	with("other precedence", hdrs([2]string{"Precedence", "first-class"}))
	with("list-id", hdrs([2]string{"List-Id", "<x.example.org>"}))
	with("list-unsubscribe", hdrs([2]string{"List-Unsubscribe", "<mailto:u@example.org>"}))
	with("bcc only", only([2]string{"From", "ann@example.org"}, [2]string{"To", "team@example.org"}, [2]string{"Bcc", "bob@example.com"}))
	with("in cc, different case", only([2]string{"From", "ann@example.org"}, [2]string{"To", "team@example.org"}, [2]string{"CC", "Bob <BOB@Example.com>"}))
	with("workspace sender", func(v *vacationCase) { v.SenderIsWorkspaceMailbox = true })
	with("spam", func(v *vacationCase) { v.InInbox = false })
	with("dmarc fail", func(v *vacationCase) { v.DmarcFailed = true })
	with("unauthenticated envelope sender", func(v *vacationCase) { v.SenderAuthenticated = false })
	with("replied within 7 days", func(v *vacationCase) { v.RepliedWithin7Days = true })

	// crafted
	with("to uppercase", to("BOB@EXAMPLE.COM"))
	with("to trailing dot", to("bob@example.com."))
	with("to uppercase and trailing dot", to("Bob <BOB@EXAMPLE.com.>"))
	with("to idn matches a-label mailbox", func(v *vacationCase) {
		to("bob@b\u00fccher.example")(v)
		v.MailboxAddresses = []string{"bob@xn--bcher-kva.example"}
	})
	with("to idn uppercase", func(v *vacationCase) {
		to("Bob <bob@B\u00dcCHER.example>")(v)
		v.MailboxAddresses = []string{"bob@xn--bcher-kva.example"}
	})
	with("to kelvin sign domain", func(v *vacationCase) {
		to("bob@\u212aexample.com")(v)
		v.MailboxAddresses = []string{"bob@kexample.com"}
	})
	with("to encoded display name", to("=?utf-8?q?B=C3=B6b?= <bob@example.com>"))
	with("to encoded address", to("=?utf-8?q?bob=40example.com?="))
	with("to folded", to("Ann <ann@example.org>,\r\n Bob <bob@example.com>"))
	with("to folded tab", to("ann@example.org,\r\n\tbob@example.com"))
	with("to group", to("Team: carol@example.com, bob@example.com;"))
	with("to undisclosed", to("Undisclosed recipients:;"))
	with("to comment", to("bob@example.com (Bob)"))
	with("to address in comment only", to("(bob@example.com) carol@example.com"))
	with("to plus tag", to("bob+news@example.com"))
	with("mailbox with plus tag", func(v *vacationCase) {
		to("bob+news@example.com")(v)
		v.MailboxAddresses = []string{"bob+news@example.com"}
	})
	with("to quoted local", to("\"bob\"@example.com"))
	with("to quoted name", to("\"bob@example.com\" <carol@example.com>"))
	with("to double at", to("bob@@example.com"))
	with("to percent route", to("bob%example.com@relay.example"))
	with("to no angle brackets", to("Bob bob@example.com"))
	with("to unterminated angle", to("Bob <bob@example.com"))
	with("to leading whitespace", to("   <bob@example.com>   "))
	with("to empty", to(""))
	with("to whitespace", to("   "))
	with("to semicolon list", to("carol@example.com; bob@example.com"))
	with("to header injection", to("carol@example.com\r\nCc: bob@example.com"))
	with("to blank line injection", to("carol@example.com\r\n\r\nbob@example.com"))
	with("to raw newline in name", to("Bob\n <bob@example.com>"))
	with("multiple to headers", only([2]string{"From", "ann@example.org"}, [2]string{"To", "carol@example.com"}, [2]string{"To", "bob@example.com"}))
	with("to lowercase name", only([2]string{"to", "bob@example.com"}))
	with("to uppercase name", only([2]string{"TO", "bob@example.com"}))
	with("cc lowercase name", only([2]string{"cc", "bob@example.com"}))
	with("to name trailing space", only([2]string{"To ", "bob@example.com"}))
	with("to name non ascii", only([2]string{"T\u00f6", "bob@example.com"}))
	with("resent-to only", only([2]string{"Resent-To", "bob@example.com"}))
	with("delivered-to only", only([2]string{"Delivered-To", "bob@example.com"}))
	with("no headers", only())
	with("mailbox empty", func(v *vacationCase) { v.MailboxAddresses = []string{} })
	with("mailbox second matches", func(v *vacationCase) { v.MailboxAddresses = []string{"alias@example.com", "bob@example.com"} })
	with("mailbox not normalized", func(v *vacationCase) { v.MailboxAddresses = []string{"Bob@Example.com"} })
	with("to many addresses match last", func(v *vacationCase) {
		var list []string
		for i := 0; i < 200; i++ {
			list = append(list, fmt.Sprintf("u%d@example.com", i))
		}
		to(strings.Join(append(list, "bob@example.com"), ", "))(v)
	})
	with("to nested group comments", to("Team (x: y;): (c) bob@example.com (d);"))
	with("to two angles", to("Bob <carol@example.com> <bob@example.com>"))
	with("auto-submitted padded no", hdrs([2]string{"Auto-Submitted", "  No  "}))
	with("auto-submitted uppercase no", hdrs([2]string{"Auto-Submitted", "NO"}))
	with("auto-submitted empty", hdrs([2]string{"Auto-Submitted", ""}))
	with("auto-submitted no with comment", hdrs([2]string{"Auto-Submitted", "no (manual)"}))
	with("auto-submitted no with params", hdrs([2]string{"Auto-Submitted", "no; owner=x"}))
	with("auto-submitted auto-notified", hdrs([2]string{"Auto-Submitted", "auto-notified"}))
	with("auto-submitted no then auto", hdrs([2]string{"Auto-Submitted", "no"}, [2]string{"Auto-Submitted", "auto-replied"}))
	with("auto-submitted uppercase name", hdrs([2]string{"AUTO-SUBMITTED", "auto-generated"}))
	with("auto-submitted no with ideographic space", hdrs([2]string{"Auto-Submitted", "no\u3000"}))
	with("auto-submitted no with nbsp", hdrs([2]string{"Auto-Submitted", "\u00a0no"}))
	with("auto-submitted no folded", hdrs([2]string{"Auto-Submitted", "no\r\n "}))
	with("precedence padded uppercase bulk", hdrs([2]string{"Precedence", " BULK "}))
	with("precedence list trailing tab", hdrs([2]string{"Precedence", "list\t"}))
	with("precedence bulk with params", hdrs([2]string{"Precedence", "bulk; x"}))
	with("precedence empty", hdrs([2]string{"Precedence", ""}))
	with("precedence bulk nbsp", hdrs([2]string{"Precedence", "bulk\u00a0"}))
	with("precedence junk kelvin", hdrs([2]string{"Precedence", "jun\u212a"}))
	with("precedence lowercase name", hdrs([2]string{"precedence", "junk"}))
	with("list-id empty", hdrs([2]string{"List-Id", ""}))
	with("list-unsubscribe empty", hdrs([2]string{"List-Unsubscribe", ""}))
	with("list-id lowercase name", hdrs([2]string{"list-id", "<x>"}))
	with("list-post only", hdrs([2]string{"List-Post", "<mailto:l@example.org>"}))
	with("list-help only", hdrs([2]string{"List-Help", "<mailto:l@example.org>"}))
	with("x-auto-response-suppress only", hdrs([2]string{"X-Auto-Response-Suppress", "All"}))
	with("mail_from whitespace", from(strp("   ")))
	with("mail_from padded null", from(strp(" <> ")))
	with("mail_from bracketed", from(strp("<ann@example.org>")))
	with("mail_from tab", from(strp("\t")))
	with("mail_from crlf null", from(strp("<>\r\n")))
	with("mail_from nbsp", from(strp("\u00a0")))
	with("mail_from ideographic space null", from(strp("\u3000<>\u3000")))
	with("mail_from zero width space", from(strp("\u200b")))
	with("mail_from garbage", from(strp("not an address")))
	with("everything false", func(v *vacationCase) {
		v.SenderIsWorkspaceMailbox, v.InInbox, v.DmarcFailed, v.SenderAuthenticated, v.RepliedWithin7Days = true, false, true, false, true
	})
	return out
}

// ---------------------------------------------------------------- envelope

type authOutcome struct {
	Spf           string            `json:"spf"`
	Dkim          string            `json:"dkim"`
	Dmarc         map[string]string `json:"dmarc"`
	AlignedDomain *string           `json:"aligned_domain"`
	TempError     bool              `json:"temp_error"`
	SpfDomain     *string           `json:"spf_domain"`
	DkimDomain    *string           `json:"dkim_domain"`
	FromDomain    *string           `json:"from_domain"`
}

type envelopeCase struct {
	Name           string      `json:"name"`
	Auth           authOutcome `json:"auth"`
	EnvelopeDomain string      `json:"envelope_domain"`
}

func dmarc(result string) map[string]string { return map[string]string{"result": result} }
func dmarcFail(policy string) map[string]string {
	return map[string]string{"result": "fail", "policy": policy}
}

// auth mirrors `auth` of tests/vacation.rs: DKIM none, from_domain = aligned_domain.
func auth(spf string, spfDomain *string, d map[string]string, aligned *string) authOutcome {
	return authOutcome{Spf: spf, Dkim: "none", Dmarc: d, AlignedDomain: aligned, SpfDomain: spfDomain, FromDomain: aligned}
}

func envelopeCases() []envelopeCase {
	var out []envelopeCase
	add := func(name string, a authOutcome, env string) {
		out = append(out, envelopeCase{name, a, env})
	}
	none := dmarc("none")
	// tests/vacation.rs
	add("spf pass own domain any case", auth("pass", strp("Example.org"), none, nil), "example.org")
	add("spf pass other domain", auth("pass", strp("mx.other.test"), none, nil), "example.org")
	for _, v := range []string{"fail", "softfail", "neutral", "none"} {
		add("spf "+v, auth(v, strp("example.org"), none, nil), "example.org")
	}
	add("dmarc pass own domain", auth("softfail", strp("example.org"), dmarc("pass"), strp("Example.org")), "example.org")
	add("dmarc pass subdomain from", auth("fail", strp("example.org"), dmarc("pass"), strp("child.example.org")), "example.org")
	add("dmarc pass parent from", auth("fail", strp("bounces.example.org"), dmarc("pass"), strp("example.org")), "bounces.example.org")
	add("dmarc pass unrelated", auth("fail", strp("victim.test"), dmarc("pass"), strp("attacker.test")), "victim.test")
	add("dmarc fail reject", auth("fail", strp("example.org"), dmarcFail("reject"), nil), "example.org")

	// crafted
	add("spf domain trailing dot", auth("pass", strp("example.org."), none, nil), "example.org")
	add("envelope trailing dot", auth("pass", strp("example.org"), none, nil), "example.org.")
	add("both trailing dots", auth("pass", strp("example.org."), none, nil), "example.org.")
	add("many trailing dots", auth("pass", strp("example.org..."), none, nil), "example.org")
	add("envelope uppercase", auth("pass", strp("example.org"), none, nil), "EXAMPLE.ORG")
	add("empty both", auth("pass", strp(""), none, nil), "")
	add("dot envelope empty spf domain", auth("pass", strp(""), none, nil), ".")
	add("only dots", auth("pass", strp("..."), none, nil), ".")
	add("spf domain null", auth("pass", nil, none, nil), "example.org")
	add("empty envelope", auth("pass", strp("example.org"), none, nil), "")
	add("spf temperror", auth("temperror", strp("example.org"), none, nil), "example.org")
	add("spf permerror", auth("permerror", strp("example.org"), none, nil), "example.org")
	add("dmarc pass aligned null", auth("fail", strp("example.org"), dmarc("pass"), nil), "example.org")
	add("dmarc pass aligned trailing dot upper", auth("none", nil, dmarc("pass"), strp("Example.ORG.")), "example.org")
	for _, p := range []string{"none", "quarantine", "reject"} {
		add("dmarc fail "+p+" aligned matching", auth("fail", strp("other.test"), dmarcFail(p), strp("example.org")), "example.org")
	}
	add("dmarc temperror aligned matching", auth("fail", nil, dmarc("temperror"), strp("example.org")), "example.org")
	add("dmarc none aligned matching", auth("fail", nil, none, strp("example.org")), "example.org")
	add("spf mismatch dmarc match", auth("pass", strp("mx.other.test"), dmarc("pass"), strp("example.org")), "example.org")
	add("spf match dmarc fail", auth("pass", strp("example.org"), dmarcFail("reject"), nil), "example.org")
	add("non ascii case differs", auth("pass", strp("B\u00dcCHER.example"), none, nil), "b\u00fccher.example")
	add("non ascii same", auth("pass", strp("b\u00fccher.example"), none, nil), "b\u00fccher.example")
	add("kelvin sign", auth("pass", strp("\u212aexample.org"), none, nil), "kexample.org")
	add("dmarc kelvin sign", auth("fail", nil, dmarc("pass"), strp("\u212aexample.org")), "kexample.org")
	add("spf domain leading space", auth("pass", strp(" example.org"), none, nil), "example.org")
	add("envelope trailing space", auth("pass", strp("example.org"), none, nil), "example.org ")
	add("spf domain dot only middle", auth("pass", strp("example..org"), none, nil), "example.org")
	add("envelope leading dot", auth("pass", strp("example.org"), none, nil), ".example.org")
	a := auth("none", nil, none, nil)
	a.Dkim, a.DkimDomain = "pass", strp("example.org")
	add("dkim pass only", a, "example.org")
	b := auth("pass", strp("example.org"), dmarc("temperror"), nil)
	b.TempError = true
	add("spf pass with temp error", b, "example.org")
	d := auth("fail", nil, dmarc("pass"), strp("example.org"))
	d.FromDomain = strp("other.test")
	add("dmarc pass from domain differs from aligned", d, "example.org")
	for _, e := range out {
		mustUTF8(e.EnvelopeDomain)
	}
	return out
}

// ---------------------------------------------------------------- bounce

type localPartCase struct {
	Name           string `json:"name"`
	RecipientIDHex string `json:"recipient_id_hex"`
	KeyHex         string `json:"key_hex"`
}

type parseLocalCase struct {
	Name   string `json:"name"`
	Local  string `json:"local"`
	KeyHex string `json:"key_hex"`
}

type bounceFile struct {
	LocalPart      []localPartCase  `json:"local_part"`
	ParseLocalPart []parseLocalCase `json:"parse_local_part"`
	IsHard         []string         `json:"is_hard"`
}

const bounceAlphabet = "abcdefghijklmnopqrstuvwxyz234567"

// bounceLocal is `bounce_local_part` of crates/mail/src/bounce.rs.
func bounceLocal(id, key []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("orbit-bounce-v1"))
	m.Write(id)
	raw := append(append([]byte{}, id...), m.Sum(nil)[:10]...)
	var b strings.Builder
	var buffer uint32
	bits := 0
	for _, by := range raw {
		buffer = buffer<<8 | uint32(by)
		bits += 8
		for bits >= 5 {
			bits -= 5
			b.WriteByte(bounceAlphabet[(buffer>>bits)&31])
		}
		buffer &= 1<<bits - 1
	}
	if bits > 0 {
		b.WriteByte(bounceAlphabet[(buffer<<(5-bits))&31])
	}
	return "bounce+" + b.String()
}

func bounceCases() bounceFile {
	key := bytes.Repeat([]byte{7}, 32)
	other := bytes.Repeat([]byte{8}, 32)
	id := []byte("0123456789abcdef")
	hx := hex.EncodeToString
	derived := func(seed string, n int) []byte {
		s := sha256.Sum256([]byte(seed))
		return s[:n]
	}

	var f bounceFile
	for _, v := range []struct {
		name    string
		id, key []byte
	}{
		{"test id and key", id, key},
		{"test id other key", id, other},
		{"zero id zero key", make([]byte, 16), make([]byte, 32)},
		{"ff id ff key", bytes.Repeat([]byte{0xff}, 16), bytes.Repeat([]byte{0xff}, 32)},
		{"derived 1", derived("id1", 16), derived("key1", 32)},
		{"derived 2", derived("id2", 16), derived("key2", 32)},
		{"derived 3", derived("id3", 16), key},
		{"uuid like", []byte{0x01, 0x8f, 0x3a, 0x2b, 0x7c, 0x00, 0x70, 0x00, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01}, key},
	} {
		f.LocalPart = append(f.LocalPart, localPartCase{v.name, hx(v.id), hx(v.key)})
	}

	valid := bounceLocal(id, key)
	token := valid[len("bounce+"):]
	p := func(name, local string, k []byte) {
		mustUTF8(local)
		f.ParseLocalPart = append(f.ParseLocalPart, parseLocalCase{name, local, hx(k)})
	}
	p("valid", valid, key)
	p("uppercase", strings.ToUpper(valid), key)
	p("uppercase prefix only", "BOUNCE+"+token, key)
	p("mixed case", "Bounce+"+strings.ToUpper(token[:10])+token[10:], key)
	p("other key", valid, other)
	for i := 0; i < len(token); i++ {
		flip := byte('a')
		if token[i] == 'a' {
			flip = 'b'
		}
		p(fmt.Sprintf("flipped char %d", i), "bounce+"+token[:i]+string(flip)+token[i+1:], key)
	}
	last := strings.IndexByte(bounceAlphabet, token[len(token)-1])
	p("non-zero spare bits", "bounce+"+token[:len(token)-1]+string(bounceAlphabet[last|1]), key)
	p("non-zero spare bits high", "bounce+"+token[:len(token)-1]+string(bounceAlphabet[last|2]), key)
	p("append a", valid+"a", key)
	p("append b", valid+"b", key)
	p("append aa", valid+"aa", key)
	p("append aaaaaaaa", valid+"aaaaaaaa", key)
	p("truncated by one", valid[:len(valid)-1], key)
	p("truncated by eight", valid[:len(valid)-8], key)
	p("padding", valid+"======", key)
	p("trailing space", valid+" ", key)
	p("leading space", " "+valid, key)
	p("with domain", valid+"@orbit.example", key)
	p("double plus", "bounce++"+token, key)
	p("dash prefix", "bounce-"+token, key)
	p("no prefix", token, key)
	p("other prefix", "other+abc", key)
	p("prefix only", "bounce+", key)
	p("bad chars", "bounce+!!", key)
	p("empty", "", key)
	p("bounce without plus", "bounce", key)
	p("digit 0", "bounce+"+token[:5]+"0"+token[6:], key)
	p("digit 1", "bounce+"+token[:5]+"1"+token[6:], key)
	p("digit 8", "bounce+"+token[:5]+"8"+token[6:], key)
	p("fullwidth prefix", "\uff22\uff2f\uff35\uff2e\uff23\uff25+"+token, key)
	p("token with nbsp", "bounce+"+token[:5]+"\u00a0"+token[5:], key)
	p("other id valid", bounceLocal(derived("id1", 16), key), key)
	p("zero key valid", bounceLocal(id, make([]byte, 32)), make([]byte, 32))
	// A token with 'k' and 'i': Unicode letters that fold to them must not pass.
	for n := 0; ; n++ {
		rid := derived(fmt.Sprintf("probe%d", n), 16)
		local := bounceLocal(rid, key)
		t := local[len("bounce+"):]
		if !strings.ContainsRune(t, 'k') || !strings.ContainsRune(t, 'i') || !strings.ContainsRune(t, 's') {
			continue
		}
		p("probe valid", local, key)
		p("kelvin sign for k", strings.Replace(local, "k", "\u212a", 1), key)
		p("kelvin sign uppercase token", strings.Replace(strings.ToUpper(local), "K", "\u212a", 1), key)
		p("dotted capital i for i", strings.Replace(local, "i", "\u0130", 1), key)
		p("long s for s", strings.Replace(local, "s", "\u017f", 1), key)
		p("dotless i", strings.Replace(local, "i", "\u0131", 1), key)
		break
	}

	f.IsHard = []string{
		"5.1.1", "5.0.0", " 5.0.0", "5.1.1 ", "\t5.1.1", "4.4.7", "2.0.0", "5", "5.", "50.1", "", "  ",
		"x5.1.1", "5.1.1 (extra)", "5,1,1", "\u00a05.1.1", "\u30005.1.1", "\u20285.1.1", "\u00855.1.1",
		"\u200b5.1.1", "\ufeff5.1.1", "\u180e5.1.1", "\uff15.1.1", "5.7.26", "5.5", "4.", "5.1.1\r\n", "\n5.1.1",
	}
	for _, s := range f.IsHard {
		mustUTF8(s)
	}
	return f
}

// ---------------------------------------------------------------- strings

type stringsFile struct {
	NormalizeSubject []string `json:"normalize_subject"`
	Snippet          []string `json:"snippet"`
	SniffImageB64    []string `json:"sniff_image_b64"`
}

func stringsCases() stringsFile {
	subjects := []string{
		// tests/parse.rs
		"Re: Fwd: RE:  Quarterly   numbers", "AW: SV: Fw: hi", "Re[2]: hi", "re : hi", "Re: [list] hello",
		"[list] Re: hello", "Reply all", "Re:", "", "  Gr\u00fc\u00dfe\taus   K\u00f6ln ",
		// crafted
		"Re(2): hi", "Re[x]: hi", "Re(x): hi", "Re[]: hi", "Re(): hi", "Re[2](3): hi", "Re[2: hi", "Re(2: hi",
		"Re[2]hi", "Re[2] : hi", "Re [2]: hi", "RE :hi", "RE\t:\thi", "Re\u00a0: hi", "Re:\u00a0hi",
		"Re: \u3000hi", "\u3000Re: hi", "\u00a0Re: hi", "\u2028Re: hi\u2029", "\u0085Re: hi", "\u200bRe: hi",
		"\ufeffRe: hi", "\u180eRe: hi", "Re:Re:Re:hi", "Re: Re: Re: Re: Re: Re: Re: Re: deep", "Fwd: Fw: FWD: FW: x",
		"Aw: aw: AW: x", "Sv: sv: SV: x", "Wg: x", "Tr: x", "Antw: x", "R: x", "Rif: x", "Odp: x", "\u0391\u03a0: x",
		"\u7b54\u590d: x", "\u8f6c\u53d1: x", "Re\uff1a x", "Re\u02d0 x", "Ré: x", "Re1: x", "Re-: x", "Reply: x",
		"Fwd x", "Re x", "Re", "re", "Fwd:", "[tag]", "[tag", "tag]", "[]", "[] Re: x", "[[nested]] Re: x",
		"[a [b] c] Re: x", "[a]Re:[b]Fwd:x", "[a] [b] [c] hello", "[a]   [b]   hello", "Re: [a] Re: [b] Re: x",
		"[unclosed Re: x", "Re: [unclosed x", "[a]] Re: x", "[\u65e5\u672c] Re: \u4ef6\u540d", "[ spaced tag ] Re: x",
		"[tag]\u00a0Re: x", "Re: [tag]", "Re: []", "  [  ]  ", "Re: \t ", ":", "::", ": Re: x", "Re::: x", "Re: : x",
		"Re[2]:Re[3]:x", "Re(1)(2): x", "Re[02]: x", "Re[\u0662]: x", "Re[-1]: x", "Re[+1]: x",
		"\u039f\u0394\u039f\u03a3", "\u03a3\u0399\u03a3\u03a5\u03a6\u039f\u03a3 \u039f\u0394\u039f\u03a3", "\u0130stanbul",
		"\u1e9e Stra\u00dfe", "\u01c4ungla", "I\u0307", "\u212a\u212b", "\u0391\u03a3 \u0392", "\u03a3",
		"Hello\u0000World", "tab\tsep\tvalues", "line\nbreak", "cr\rreturn", "  lots   of   space  ",
		"\U0001F600 emoji Re: x", "Re: \U0001F600", "\u00c9t\u00e9", "\u0420\u0435: x", "\u0420\u0415: \u0442\u0435\u043c\u0430",
		strings.Repeat("Re: ", 200) + "long", strings.Repeat("[t]", 100) + " x", strings.Repeat("x", 1000),
		"re\u0301: x", "RE\u0130: x", "fwd\u212a: x", "Re\u00ad: x", "Fw[2]: x", "Fwd(10): x", "SV[3]: AW(4): x",
		"[list] [Re: x]", "(Re: x)", "\"Re: x\"", "Re: \"quoted\"", "Re:\r\n x", "Re: x\u00a0\u00a0y",
	}
	snippets := []string{
		"", "   ", "Hello Bob,\n\nHere are the   quarterly numbers.\n\nThanks,\nAnn",
		strings.Repeat("a", 199), strings.Repeat("a", 200), strings.Repeat("a", 201), strings.Repeat("a", 500),
		strings.Repeat("word ", 39) + "word", strings.Repeat("word ", 40), strings.Repeat("word ", 41),
		strings.Repeat("\u00e9", 250), strings.Repeat("\u65e5\u672c ", 120), strings.Repeat("\U0001F600", 210),
		strings.Repeat("e\u0301", 150), strings.Repeat("ab ", 66) + "abcdef", strings.Repeat("x", 199) + " y",
		strings.Repeat("x", 199) + " yz", strings.Repeat("x", 198) + " y", strings.Repeat("x", 200) + " y",
		"a\u00a0b\u00a0c", "a\u3000b\u3000c", "a\u2028b\u2029c", "a\u0085b", "a\u200bb", "a\ufeffb", "a\u180eb",
		"a\u1680b\u2000c\u200ad\u202fe\u205ff", "\t\n\r\x0b\x0cvertical\x0bform\x0cfeed",
		"  leading and trailing  ", "\u00a0\u00a0nbsp edges\u00a0\u00a0", strings.Repeat(" \u00a0 ", 100) + "x",
		"Hello\u0000World", "> quoted\n> reply\n\nnew text", strings.Repeat("Gr\u00fc\u00dfe aus K\u00f6ln. ", 30),
		strings.Repeat("\u0645\u0631\u062d\u0628\u0627 ", 60), strings.Repeat("\u0915\u094d\u0937 ", 80),
		"\ud7ff\ue000\uffff", strings.Repeat("a b", 150),
	}
	sniffs := []string{
		// tests/parse.rs
		"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR", "\xff\xd8\xff\xe0\x00\x10JFIF", "GIF89a\x01\x00\x01\x00",
		"GIF87a\x01\x00\x01\x00", "RIFF\x24\x00\x00\x00WEBPVP8 ", "\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1miaf",
		"\x00\x00\x00\x1cftypmif1\x00\x00\x00\x00mif1avifmiaf", "\x00\x00\x00\x18ftypheic\x00\x00\x00\x00mif1heic",
		"RIFF\x24\x00\x00\x00WAVEfmt ", "<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>", "<?xml version=\"1.0\"?><svg/>",
		"%PDF-1.4", "",
		// crafted
		"\x89PNG\r\n\x1a", "\x89PNG\r\n\x1a\n", "\x89png\r\n\x1a\n", "\xff\xd8", "\xff\xd8\xff", "\xff\xd8\xfe",
		"GIF8", "GIF87a", "GIF89", "GIF88a", "gif89a", "RIFF", "RIFF\x00\x00\x00\x00WEB", "RIFF\x00\x00\x00\x00WEBP",
		"RIFX\x00\x00\x00\x00WEBP", "RIFF\x00\x00\x00\x00webp",
		"\x00\x00\x00\x10ftypavif\x00\x00\x00\x00", "\x00\x00\x00\x10ftypavis\x00\x00\x00\x00",
		"\x00\x00\x00\x10ftypmif1\x00\x00\x00\x00avif", "\x00\x00\x00\x0cftypmif1\x00\x00\x00\x00avif",
		"\x00\x00\x00\x00ftypmif1\x00\x00\x00\x00avif", "\x00\x00\x00\x00ftypmif1\x00\x00\x00\x00mif1avif",
		"\x00\x00\x00\x14ftypmif1\x00\x00\x00\x00avif", "\x00\x00\x00\x13ftypmif1\x00\x00\x00\x00avif",
		"\x00\x00\x00\x18ftypmif1\x00\x00\x00\x00miafavis", "\x00\x00\x00\x18ftypmif1\x00\x00\x00\x00miafavi",
		"\x00\x00\x00\x1cftypmif1\x00\x00\x00\x00miafavisxx", "\x00\x00\x00\x0fftypavif\x00\x00\x00",
		"\x00\x00\x00\x0fftypavif\x00\x00\x00\x00", "\x00\x00\x00\x1cFTYPavif\x00\x00\x00\x00avif", "\x00\x00\x00\x1cftypAVIF\x00\x00\x00\x00AVIF",
		"\xff\xff\xff\xffftypmif1\x00\x00\x00\x00" + strings.Repeat("mif1", 70) + "avif",
		"\x00\x00\x01\x00ftypmif1\x00\x00\x00\x00" + strings.Repeat("mif1", 59) + "avif",
		"\x00\x00\x01\x00ftypmif1\x00\x00\x00\x00" + strings.Repeat("mif1", 60) + "avif",
		"\x00\x00\x01\x04ftypmif1\x00\x00\x00\x00" + strings.Repeat("mif1", 60) + "avif",
		"\x00\x00\x00\x20ftypmif1\x00\x00\x00\x00mif1av", "\x00\x00\x00\x1aftypmif1\x00\x00\x00\x00mif1avif",
		"\x00\x00\x00\x18ftypmif1\x00\x00\x00\x00xavif", "ftypavif", "\x00\x00\x00\x1cftyp",
		"BM\x00\x00", "II*\x00", "MM\x00*", "\x00\x00\x01\x00", "<svg", "\xef\xbb\xbf<svg/>",
	}
	var b64s []string
	for _, s := range sniffs {
		b64s = append(b64s, b64(s))
	}
	for _, s := range append(append([]string{}, subjects...), snippets...) {
		mustUTF8(s)
	}
	return stringsFile{subjects, snippets, b64s}
}

func mustUTF8(values ...string) {
	for _, v := range values {
		if !utf8.ValidString(v) {
			panic(fmt.Sprintf("JSON input is not valid UTF-8: %q", v))
		}
	}
}
