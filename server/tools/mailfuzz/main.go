// Command mailfuzz builds many outbound messages the way mailstore/release.go does (reply and forward quotes,
// HTMLToText, mail.BuildMessage, mail.SignMessage) and writes them as .eml files with a .json file of what each
// message must hold, for check_eml.py. It also checks each DKIM signature with the Go verifier.
//
//	go run ./server/tools/mailfuzz -out DIR
package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net/netip"
	"os"
	"path/filepath"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail"
)

type attachmentWant struct {
	Filename    string `json:"filename"`
	Kind        string `json:"kind"`
	ContentType string `json:"content_type"`
	B64         string `json:"b64"`
	ContentID   string `json:"content_id,omitempty"`
}

type want struct {
	Name        string                 `json:"name"`
	Subject     string                 `json:"subject"`
	FromName    string                 `json:"from_name"`
	From        string                 `json:"from"`
	To          []mail.ComposedAddress `json:"to"`
	Cc          []mail.ComposedAddress `json:"cc"`
	HTML        string                 `json:"html"`
	Text        string                 `json:"text"`
	Attachments []attachmentWant       `json:"attachments"`
	Allow8bit   bool                   `json:"allow_8bit"`
	SMTPUTF8    bool                   `json:"smtputf8"`
}

type tcase struct {
	name string
	c    mail.Composed
	// quote is the original of a reply or forward (html, text), put through the release path.
	mode               string
	origHTML, origText string
}

func main() {
	out := flag.String("out", "", "output directory")
	seed := flag.Int64("seed", 1, "random seed")
	random := flag.Int("random", 200, "number of random cases")
	flag.Parse()
	if *out == "" {
		fmt.Fprintln(os.Stderr, "-out is required")
		os.Exit(2)
	}
	os.MkdirAll(*out, 0o755)
	rng := rand.New(rand.NewSource(*seed))
	key := mail.GenerateDkimKey()
	signing := mail.SigningKey{Domain: "orbit.test", Selector: "s1", Pkcs8Der: key.PrivatePkcs8Der}
	os.WriteFile(filepath.Join(*out, "dkim.txt"), []byte(mail.DkimTxt(key.PublicDer)), 0o644)
	pub := "-----BEGIN PUBLIC KEY-----\n" + wrap64(base64.StdEncoding.EncodeToString(key.PublicDer)) + "\n-----END PUBLIC KEY-----\n"
	os.WriteFile(filepath.Join(*out, "dkim.pub.pem"), []byte(pub), 0o644)

	dns := mail.NewStaticDns().Txt("s1._domainkey.orbit.test", mail.DkimTxt(key.PublicDer))
	auth, err := mail.AuthenticatorWithStaticDns(dns)
	if err != nil {
		panic(err)
	}

	cases := fixedCases()
	for i := 0; i < *random; i++ {
		cases = append(cases, randomCase(rng, i))
	}
	bad := 0
	for _, tc := range cases {
		html := tc.c.HTML
		files := tc.c.Files
		switch tc.mode {
		case "reply":
			html += mail.QuoteReply(tc.origHTML, tc.origText, "Ørbit Sender", 1700000000)
		case "forward":
			html += mail.ForwardBlock("Ørbit Sender <s@x.test>", 1700000000, "Fwd: ünï", "a@b.test")
			if strings.TrimSpace(tc.origHTML) != "" {
				html += mail.CleanHTML(tc.origHTML)
			} else {
				html += strings.ReplaceAll(strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(tc.origText), "\n", "<br>")
			}
		}
		composed := tc.c
		composed.MessageID = mail.NewMessageID("orbit.test")
		composed.Date = 1700000000
		composed.HTML = html
		composed.Text = mail.HTMLToText(html)
		if tc.c.Text != "" {
			composed.Text = tc.c.Text
		}
		composed.Files = files
		unsigned, err := mail.BuildMessage(&composed)
		if err != nil {
			fmt.Printf("BUILD ERROR %s: %v\n", tc.name, err)
			continue
		}
		signed, err := mail.SignMessage(unsigned, signing)
		if err != nil {
			fmt.Printf("SIGN ERROR %s: %v\n", tc.name, err)
			continue
		}
		res := auth.Check(context.Background(), signed, netip.MustParseAddr("192.0.2.1"), "orbit.test", "s@orbit.test")
		if res.Dkim != mail.Verdict("pass") && fmt.Sprint(res.Dkim) != "pass" {
			fmt.Printf("GO DKIM %s: %v\n", tc.name, res.Dkim)
			bad++
		}
		sum := sha256.Sum256(signed)
		_ = sum
		os.WriteFile(filepath.Join(*out, tc.name+".eml"), signed, 0o644)
		w := want{Name: tc.name, Subject: composed.Subject, FromName: composed.From.Name, From: composed.From.Address,
			To: composed.To, Cc: composed.Cc, HTML: composed.HTML, Text: composed.Text}
		for _, f := range composed.Files {
			k := map[mail.ComposedFileKind]string{mail.ComposedAttachment: "attachment", mail.ComposedInline: "inline", mail.ComposedMessage: "message"}[f.Kind]
			w.Attachments = append(w.Attachments, attachmentWant{Filename: f.Filename, Kind: k, ContentType: f.ContentType,
				B64: base64.StdEncoding.EncodeToString(f.Bytes), ContentID: f.ContentID})
		}
		for _, a := range append(append([]mail.ComposedAddress{composed.From}, composed.To...), composed.Cc...) {
			for i := 0; i < len(a.Address); i++ {
				if a.Address[i] >= 0x80 {
					w.SMTPUTF8 = true
				}
			}
		}
		b, _ := json.Marshal(w)
		os.WriteFile(filepath.Join(*out, tc.name+".json"), b, 0o644)
	}
	fmt.Printf("wrote %d cases, %d Go-DKIM failures; id=%s\n", len(cases), bad, hex.EncodeToString(key.PublicDer[:4]))
}

func wrap64(s string) string {
	var b strings.Builder
	for len(s) > 64 {
		b.WriteString(s[:64] + "\n")
		s = s[64:]
	}
	b.WriteString(s)
	return b.String()
}

func addr(name, a string) mail.ComposedAddress { return mail.ComposedAddress{Name: name, Address: a} }

func base() mail.Composed {
	return mail.Composed{From: addr("Orbit Sender", "sender@orbit.test"), To: []mail.ComposedAddress{addr("", "rcpt@example.com")},
		Subject: "Hello", HTML: "<p>Hello</p>"}
}

var longNoSpace = strings.Repeat("abcdefghij", 600) // 6000 bytes

func fixedCases() []tcase {
	var cs []tcase
	add := func(name string, mut func(c *mail.Composed), mode, oh, ot string) {
		c := base()
		if mut != nil {
			mut(&c)
		}
		cs = append(cs, tcase{name: name, c: c, mode: mode, origHTML: oh, origText: ot})
	}
	add("plain", nil, "", "", "")
	add("empty-html-text", func(c *mail.Composed) { c.HTML = ""; c.Text = "" }, "", "", "")
	add("html-only", func(c *mail.Composed) { c.HTML = "<p>only html é</p>" }, "", "", "")
	add("text-only-cr", func(c *mail.Composed) { c.HTML = ""; c.Text = "a\rb\rc" }, "", "", "")
	add("body-bare-cr-html", func(c *mail.Composed) { c.HTML = "<p>a\rb\r\nc\nd</p>" }, "", "", "")
	add("body-long-line", func(c *mail.Composed) { c.HTML = "<p>" + longNoSpace + "</p>" }, "", "", "")
	add("body-long-url", func(c *mail.Composed) { c.HTML = `<a href="https://x.test/` + longNoSpace + `">link</a>` }, "", "", "")
	add("body-nonascii", func(c *mail.Composed) { c.HTML = "<p>日本語 текст ñ 😀 ́e</p>" }, "", "", "")
	add("body-trailing-space", func(c *mail.Composed) { c.HTML = "<p>a </p>\n<p>b\t</p>\n \n" }, "", "", "")
	add("body-dot-lines", func(c *mail.Composed) { c.HTML = "<p>x</p>\n.\n..\n.dot"; c.Text = "x\n.\n..\n.dot\n--boundary\n" }, "", "", "")
	add("body-eq-sign", func(c *mail.Composed) { c.HTML = "<p>a=3D b=\n c=</p>"; c.Text = "From x\n=20\n=" }, "", "", "")
	add("body-nul", func(c *mail.Composed) { c.HTML = "<p>a\x00b</p>"; c.Text = "a\x00b" }, "", "", "")
	add("body-ctrl", func(c *mail.Composed) { c.HTML = "<p>a\x01\x1b\x7fb</p>"; c.Text = "a\x01\x1b\x7f\x85b" }, "", "", "")
	add("body-badutf8", func(c *mail.Composed) { c.HTML = "<p>a\xff\xfeb</p>"; c.Text = "a\xff\xfeb" }, "", "", "")
	add("body-boundary-like", func(c *mail.Composed) { c.Text = "--=_orbit\n--abc--\r\n--"; c.HTML = "<p>--abc</p>" }, "", "", "")
	for _, eol := range []struct{ n, v string }{{"crlf", "\r\n"}, {"lf", "\n"}, {"cr", "\r"}, {"mixed", "\r\n\n\r"}} {
		oh := "<div>line1" + eol.v + "line2" + eol.v + eol.v + "line3</div>"
		ot := "line1" + eol.v + "line2" + eol.v + eol.v + "line3"
		add("reply-html-"+eol.n, nil, "reply", oh, ot)
		add("reply-text-"+eol.n, nil, "reply", "", ot)
		add("forward-html-"+eol.n, nil, "forward", oh, ot)
		add("forward-text-"+eol.n, nil, "forward", "", ot)
		add("reply-pre-"+eol.n, nil, "reply", "<pre>a"+eol.v+"b"+eol.v+"</pre><p>"+eol.v+"x</p>", "")
	}
	add("reply-long-nospace", nil, "reply", "<p>"+longNoSpace+"</p>", "")
	add("reply-long-text", nil, "reply", "", longNoSpace)
	add("reply-long-nospace-cr", nil, "reply", "<p>"+strings.ReplaceAll(longNoSpace, "j", "j\r")+"</p>", "")
	add("reply-table", nil, "reply", "<table><tr><td>a</td><td>b\r\nc</td></tr></table>", "")
	add("reply-nonascii", nil, "reply", "<p>é\r\nü 日本</p>", "")
	add("reply-img", nil, "reply", `<p>x</p><img src="cid:abc" alt="é">`, "")
	// Subjects and names.
	add("subject-long-ascii", func(c *mail.Composed) { c.Subject = strings.Repeat("word ", 100) }, "", "", "")
	add("subject-long-nospace", func(c *mail.Composed) { c.Subject = longNoSpace[:1200] }, "", "", "")
	add("subject-nonascii", func(c *mail.Composed) { c.Subject = "Re: Überprüfung — 日本語のテスト 😀" }, "", "", "")
	add("subject-nonascii-long", func(c *mail.Composed) { c.Subject = strings.Repeat("Überprüfung 日本語 😀 ", 40) }, "", "", "")
	add("subject-encoded-word-like", func(c *mail.Composed) { c.Subject = "=?UTF-8?Q?x?= and =?bad?= ?= =?" }, "", "", "")
	add("subject-specials", func(c *mail.Composed) { c.Subject = `Q: "x" (y) <z> ; , \ = ?` }, "", "", "")
	add("subject-leading-trailing-space", func(c *mail.Composed) { c.Subject = "  padded  " }, "", "", "")
	add("subject-empty", func(c *mail.Composed) { c.Subject = "" }, "", "", "")
	add("subject-tab", func(c *mail.Composed) { c.Subject = "a\tb" }, "", "", "")
	add("subject-wide-space", func(c *mail.Composed) { c.Subject = "a b c　d" }, "", "", "")
	add("subject-badutf8", func(c *mail.Composed) { c.Subject = "a\xffb" }, "", "", "")
	names := []string{"Jörg Müller", "日本 太郎", "O'Brien, Pat", `Quote "Q" Name`, `Back\slash`, "Dot.Name", "(Paren) Name", "a@b.c Name",
		strings.Repeat("Longname ", 30), strings.Repeat("Ünï", 90), "Emoji 😀", "<angle>", "semi;colon", "=?utf-8?q?fake?= word", ""}
	for i, n := range names {
		n := n
		add(fmt.Sprintf("name-%02d", i), func(c *mail.Composed) {
			c.From.Name = n
			c.To = []mail.ComposedAddress{addr(n, "rcpt@example.com"), addr(n, "two@example.com")}
			c.Cc = []mail.ComposedAddress{addr(n, "cc@example.com")}
		}, "", "", "")
	}
	add("many-recipients", func(c *mail.Composed) {
		c.To = nil
		for i := 0; i < 80; i++ {
			c.To = append(c.To, addr(fmt.Sprintf("Person %d é", i), fmt.Sprintf("person%d@example%d.com", i, i)))
		}
	}, "", "", "")
	add("bcc-only", func(c *mail.Composed) { c.To = nil }, "", "", "")
	add("replyto", func(c *mail.Composed) { r := addr("Rü", "reply@example.com"); c.ReplyTo = &r }, "", "", "")
	add("utf8-address", func(c *mail.Composed) { c.To = []mail.ComposedAddress{addr("U", "jörg@exämple.com")} }, "", "", "")
	add("utf8-from", func(c *mail.Composed) { c.From.Address = "ünï@orbit.test" }, "", "", "")
	add("threading", func(c *mail.Composed) {
		p := "<parent@x.test>"
		c.InReplyTo = &p
		for i := 0; i < 20; i++ {
			c.References = append(c.References, fmt.Sprintf("<%032d@some.long.host.example.com>", i))
		}
	}, "", "", "")
	add("auto-submitted", func(c *mail.Composed) { c.ExtraHeaders = [][2]string{{"Auto-Submitted", "auto-replied"}} }, "", "", "")
	add("extra-header-long", func(c *mail.Composed) { c.ExtraHeaders = [][2]string{{"X-Long", strings.Repeat("v ", 200)}} }, "", "", "")
	add("extra-header-nonascii", func(c *mail.Composed) { c.ExtraHeaders = [][2]string{{"X-Name", "Jörg"}} }, "", "", "")
	add("extra-header-long-nospace", func(c *mail.Composed) { c.ExtraHeaders = [][2]string{{"X-Long", longNoSpace}} }, "", "", "")
	// Attachments.
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")
	rnd := make([]byte, 5000)
	rand.New(rand.NewSource(7)).Read(rnd)
	att := func(name, ct string, b []byte) mail.ComposedFile {
		return mail.ComposedFile{Filename: name, ContentType: ct, Bytes: b, Kind: mail.ComposedAttachment}
	}
	add("att-binary", func(c *mail.Composed) { c.Files = []mail.ComposedFile{att("a.bin", "application/octet-stream", rnd)} }, "", "", "")
	add("att-empty", func(c *mail.Composed) { c.Files = []mail.ComposedFile{att("empty.txt", "text/plain", nil)} }, "", "", "")
	add("att-text-crlf", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("t.txt", "text/plain", []byte("a\r\nb\r\n"))}
	}, "", "", "")
	add("att-text-lf", func(c *mail.Composed) { c.Files = []mail.ComposedFile{att("t.txt", "text/plain", []byte("a\nb\n"))} }, "", "", "")
	add("att-text-cr", func(c *mail.Composed) { c.Files = []mail.ComposedFile{att("t.txt", "text/plain", []byte("a\rb\r"))} }, "", "", "")
	add("att-text-long", func(c *mail.Composed) { c.Files = []mail.ComposedFile{att("t.txt", "text/plain", []byte(longNoSpace))} }, "", "", "")
	add("att-text-utf8", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("t.txt", "text/plain; charset=utf-8", []byte("日本語\nü"))}
	}, "", "", "")
	add("att-text-dot", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("t.txt", "text/plain", []byte("x\n.\n..\n--"))}
	}, "", "", "")
	add("att-csv-crlf-long", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("d.csv", "text/csv", []byte(strings.Repeat("a,b,c\r\n", 3000)))}
	}, "", "", "")
	add("att-pdfish", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("d.pdf", "application/pdf", append([]byte("%PDF-1.4\r%\xe2\xe3\xcf\xd3\r\n"), rnd...))}
	}, "", "", "")
	add("att-big", func(c *mail.Composed) {
		b := make([]byte, 300000)
		rand.New(rand.NewSource(8)).Read(b)
		c.Files = []mail.ComposedFile{att("big.bin", "application/zip", b)}
	}, "", "", "")
	add("att-html", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("p.html", "text/html", []byte("<p>a\r\nb</p>\r<p>é</p>"))}
	}, "", "", "")
	add("att-svg-xml", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("p.svg", "image/svg+xml", []byte("<svg>\n</svg>")), att("x.xml", "application/xml", []byte("<?xml?>\r\n<a/>"))}
	}, "", "", "")
	fnames := []string{"résumé.pdf", "日本語.txt", "sp ace.txt", `q"uote.txt`, "semi;colon.txt", "comma,name.txt", "back\\slash.txt", "pa(ren).txt",
		strings.Repeat("long-", 60) + ".txt", strings.Repeat("日本", 60) + ".txt", "=?utf-8?q?x?=.txt", "emoji😀.txt", "a%20b.txt", "../etc/passwd", "", "x‮y.txt", "tab\tname.txt"}
	for i, n := range fnames {
		n := n
		add(fmt.Sprintf("att-name-%02d", i), func(c *mail.Composed) {
			c.Files = []mail.ComposedFile{att(n, "application/octet-stream", []byte("body"))}
		}, "", "", "")
	}
	add("att-ctype-weird", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{att("a.txt", "text/plain; charset=\"x y\"", []byte("a")), att("b.txt", "application/x-odd+json;v=1", []byte("b")), att("c", "", []byte("c"))}
	}, "", "", "")
	add("att-many", func(c *mail.Composed) {
		for i := 0; i < 30; i++ {
			c.Files = append(c.Files, att(fmt.Sprintf("f%d.bin", i), "application/octet-stream", rnd[:i*100+1]))
		}
	}, "", "", "")
	inline := func(cid string, b []byte) mail.ComposedFile {
		return mail.ComposedFile{Filename: cid + ".png", ContentType: "image/png", Bytes: b, Kind: mail.ComposedInline, ContentID: cid}
	}
	add("inline-one", func(c *mail.Composed) {
		c.HTML = `<p>img <img src="cid:abc@orbit.test"></p>`
		c.Files = []mail.ComposedFile{inline("abc@orbit.test", png)}
	}, "", "", "")
	add("inline-and-att", func(c *mail.Composed) {
		c.HTML = `<p>img <img src="cid:a@x"><img src="cid:b@x"></p>`
		c.Files = []mail.ComposedFile{inline("a@x", png), inline("b@x", rnd), att("n.txt", "text/plain", []byte("x"))}
	}, "", "", "")
	add("inline-nonascii-name", func(c *mail.Composed) {
		f := inline("a@x", png)
		f.Filename = "日本é.png"
		c.Files = []mail.ComposedFile{f}
	}, "", "", "")
	add("inline-long-cid", func(c *mail.Composed) { c.Files = []mail.ComposedFile{inline(strings.Repeat("c", 200)+"@x.test", png)} }, "", "", "")
	rfc := func(name string, b []byte) mail.ComposedFile {
		return mail.ComposedFile{Filename: name, ContentType: "message/rfc822", Bytes: b, Kind: mail.ComposedMessage}
	}
	add("fwd-eml-ascii-lf", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{rfc("m.eml", []byte("From: a@b.test\nSubject: x\n\nbody\n"))}
	}, "", "", "")
	add("fwd-eml-ascii-crlf", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{rfc("m.eml", []byte("From: a@b.test\r\nSubject: x\r\n\r\nbody\r\n"))}
	}, "", "", "")
	add("fwd-eml-cr", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{rfc("m.eml", []byte("From: a@b.test\rSubject: x\r\rbody\r"))}
	}, "", "", "")
	add("fwd-eml-8bit", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{rfc("ü.eml", []byte("From: a@b.test\r\nSubject: =?utf-8?q?x?=\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\nüñí\r\n"))}
	}, "", "", "")
	add("fwd-eml-long-line", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{rfc("m.eml", []byte("From: a@b.test\r\nSubject: x\r\n\r\n"+longNoSpace+"\r\n"))}
	}, "", "", "")
	add("fwd-eml-binary", func(c *mail.Composed) { c.Files = []mail.ComposedFile{rfc("m.eml", rnd)} }, "", "", "")
	add("fwd-eml-dot", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{rfc("m.eml", []byte("From: a@b.test\n\n.\n..\n"))}
	}, "", "", "")
	add("fwd-eml-empty", func(c *mail.Composed) { c.Files = []mail.ComposedFile{rfc("m.eml", nil)} }, "", "", "")
	add("fwd-eml-multipart", func(c *mail.Composed) {
		c.Files = []mail.ComposedFile{rfc("m.eml", []byte("Content-Type: multipart/mixed; boundary=x\n\n--x\nContent-Type: text/plain\n\nhi\n--x--\n"))}
	}, "", "", "")
	add("all-kinds", func(c *mail.Composed) {
		c.HTML = `<p><img src="cid:i@x"></p>`
		c.Files = []mail.ComposedFile{inline("i@x", png), att("a.txt", "text/plain", []byte("a\r\nb")), rfc("m.eml", []byte("From: a@b\n\nx\n")), att("b.bin", "application/octet-stream", rnd)}
	}, "reply", "<p>é\r\nx</p>", "")
	return cs
}

const alphabet = "abcdefghijklmnopqrstuvwxyz ABC\r\n\t=.-é日😀\x00<>&\"'"

func randString(rng *rand.Rand, n int, runes []rune) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteRune(runes[rng.Intn(len(runes))])
	}
	return b.String()
}

func randomCase(rng *rand.Rand, i int) tcase {
	runes := []rune(alphabet)
	hr := []rune("abc def\r\n\r\n\t =.é日😀 ")
	c := base()
	c.Subject = strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return 'x'
		}
		return r
	}, randString(rng, rng.Intn(150), runes))
	html := randString(rng, rng.Intn(3000), hr)
	if rng.Intn(3) == 0 {
		html += strings.Repeat("x", 900+rng.Intn(3000))
	}
	c.HTML = "<p>" + strings.NewReplacer("<", "&lt;").Replace(html) + "</p>"
	if rng.Intn(4) == 0 {
		c.Text = randString(rng, rng.Intn(2000), hr)
		c.Text = strings.ReplaceAll(c.Text, "\x00", "")
	}
	if rng.Intn(2) == 0 {
		for k := rng.Intn(4); k > 0; k-- {
			b := make([]byte, rng.Intn(4000))
			rng.Read(b)
			if rng.Intn(2) == 0 {
				b = []byte(randString(rng, rng.Intn(3000), hr))
			}
			ct := []string{"application/octet-stream", "text/plain", "text/csv", "image/png"}[rng.Intn(4)]
			c.Files = append(c.Files, mail.ComposedFile{Filename: randClean(rng), ContentType: ct, Bytes: b, Kind: mail.ComposedAttachment})
		}
	}
	mode := []string{"", "reply", "forward"}[rng.Intn(3)]
	return tcase{name: fmt.Sprintf("rand-%03d", i), c: c, mode: mode, origHTML: "<div>" + strings.NewReplacer("<", "&lt;").Replace(randString(rng, rng.Intn(2000), hr)) + "</div>",
		origText: randString(rng, rng.Intn(500), hr)}
}

func randClean(rng *rand.Rand) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return 'x'
		}
		return r
	}, randString(rng, 1+rng.Intn(40), []rune("abc é日 ;\"\\.,😀")))
}
