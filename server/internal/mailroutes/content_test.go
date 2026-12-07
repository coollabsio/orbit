package mailroutes

// HTTP-level tests of the content routes: the signed view, part and image URLs, their headers, and
// downloads. The fixture is rrSetup (threads_test.go).

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/imageproxy"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

const rrPNG = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"

var rrPNGBase64 = base64.StdEncoding.EncodeToString([]byte(rrPNG))

// rrRelated is an HTML mail with a cid: image, a remote image, a PNG attachment and an SVG attachment.
func rrRelated(messageID string) []byte {
	return []byte("From: Carl <carl@sender.test>\r\nTo: team@one.test\r\nSubject: Photos\r\n" +
		"Message-ID: <" + messageID + "@sender.test>\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"m\"\r\n\r\n" +
		"--m\r\nContent-Type: multipart/related; boundary=\"r\"\r\n\r\n" +
		"--r\r\nContent-Type: text/html\r\n\r\n<p onclick=\"steal()\">Hi</p><script>alert('mail')</script>" +
		"<img src=\"cid:logo@x\"><img src=\"https://images.example/a.png\">\r\n" +
		"--r\r\nContent-Type: image/png\r\nContent-ID: <LOGO@x>\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		rrPNGBase64 + "\r\n--r--\r\n" +
		"--m\r\nContent-Type: image/png\r\nContent-Disposition: attachment; filename=\"photo.png\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + rrPNGBase64 + "\r\n" +
		"--m\r\nContent-Type: image/svg+xml\r\nContent-Disposition: attachment; filename=\"x.svg\"\r\n\r\n" +
		"<svg onload=\"alert(1)\"/>\r\n--m--\r\n")
}

type rrProxy struct{ fail bool }

func (p rrProxy) Fetch(_ context.Context, raw string) (imageproxy.ProxiedImage, error) {
	if p.fail || raw != "https://images.example/a.png" {
		return imageproxy.ProxiedImage{}, errors.New("refused")
	}
	return imageproxy.ProxiedImage{ContentType: "image/png", Bytes: []byte(rrPNG)}, nil
}

var rrNonce = regexp.MustCompile(`<script nonce="([^"]+)">`)

func (f *rrFixture) viewURL(user, message id.ID, loadImages bool) string {
	f.t.Helper()
	body := `{"load_images":false}`
	if loadImages {
		body = `{"load_images":true}`
	}
	value := f.ok(user, "POST", f.base+"/messages/"+message.String()+"/view-url", body)
	url, _ := value["url"].(string)
	if _, ok := value["expires_at"].(string); !ok {
		f.t.Fatalf("view url: %v", value)
	}
	return url
}

// path is the path of a URL on the content base.
func (f *rrFixture) path(url string) string {
	return strings.TrimPrefix(strings.TrimPrefix(url, f.state.ContentOrigin), f.state.PublicOrigin)
}

func (f *rrFixture) attachmentID(message id.ID, filename string) id.ID {
	f.t.Helper()
	var attachment string
	if err := f.database.Pool().QueryRowContext(f.ctx, "SELECT id FROM mail_attachments WHERE message_id = $1 "+
		"AND filename = $2", message, filename).Scan(&attachment); err != nil {
		f.t.Fatal(err)
	}
	return id.MustParse(attachment)
}

func TestContentViewDocumentPartsAndImages(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rrSetup(t, database)
		f.state.ImageProxy = rrProxy{}
		_, message := f.deliver(rrRelated("h1"), mail.DmarcVerdictPass)

		url := f.viewURL(f.ann, message, false)
		if !strings.HasPrefix(url, "https://orbit.test/api/v1/mail/content/") {
			t.Fatalf("url: %s", url)
		}
		document := f.call(id.ID{}, "GET", f.path(url), "", "")
		if document.status != http.StatusOK {
			t.Fatalf("document: %d %s", document.status, document.body)
		}
		nonce := rrNonce.FindStringSubmatch(document.body)
		if nonce == nil || strings.Count(document.body, "<script") != 1 {
			t.Fatalf("scripts: %s", document.body)
		}
		if got, want := document.header.Get("Content-Security-Policy"), "sandbox allow-scripts allow-popups "+
			"allow-popups-to-escape-sandbox; default-src 'none'; script-src 'nonce-"+nonce[1]+"'; "+
			"img-src https://orbit.test data:; style-src 'unsafe-inline'; font-src 'none'; form-action 'none'; "+
			"base-uri 'none'; frame-ancestors https://orbit.test"; got != want {
			t.Fatalf("csp: %s", got)
		}
		for name, want := range map[string]string{"Referrer-Policy": "no-referrer", "X-Content-Type-Options": "nosniff",
			"Cache-Control": "private, no-store", "Content-Type": "text/html; charset=utf-8"} {
			if got := document.header.Get(name); got != want {
				t.Fatalf("%s: %s", name, got)
			}
		}
		if strings.Contains(document.body, "alert") || strings.Contains(document.body, "onclick") ||
			strings.Contains(document.body, "images.example") || !strings.Contains(document.body, "Hi") {
			t.Fatalf("sanitized: %s", document.body)
		}
		// The cid: image is a signed part URL of the same message (Content-ID in any case).
		part := regexp.MustCompile(`https://orbit\.test(/api/v1/mail/parts/[^"]+)`).FindStringSubmatch(document.body)
		if part == nil {
			t.Fatalf("no part url: %s", document.body)
		}
		if reply := f.call(id.ID{}, "GET", part[1], "", ""); reply.status != http.StatusOK || reply.body != rrPNG ||
			reply.header.Get("Content-Type") != "image/png" || reply.header.Get("Content-Disposition") != "inline" ||
			reply.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("part: %d %v", reply.status, reply.header)
		}
		// A part token opens no other attachment than the message's own images.
		token := strings.Split(strings.TrimPrefix(part[1], "/api/v1/mail/parts/"), "/")[0]
		svg := f.attachmentID(message, "x.svg")
		if reply := f.call(id.ID{}, "GET", "/api/v1/mail/parts/"+token+"/"+svg.String(), "", ""); reply.status != 404 ||
			reply.json(t)["instance"] != "/api/v1/mail/parts" {
			t.Fatalf("svg part: %d %s", reply.status, reply.body)
		}

		// Load images: remote images go through the signed proxy; a swapped URL or no proxy grant is a 404.
		loaded := f.call(id.ID{}, "GET", f.path(f.viewURL(f.ann, message, true)), "", "")
		image := regexp.MustCompile(`https://orbit\.test(/api/v1/mail/image\?u=[^"]+)`).FindStringSubmatch(loaded.body)
		if image == nil {
			t.Fatalf("no image url: %s", loaded.body)
		}
		imagePath := strings.ReplaceAll(image[1], "&amp;", "&")
		if !strings.Contains(imagePath, "u=https%3A%2F%2Fimages.example%2Fa.png&sig=") {
			t.Fatalf("image url: %s", imagePath)
		}
		if reply := f.call(id.ID{}, "GET", imagePath, "", ""); reply.status != http.StatusOK || reply.body != rrPNG ||
			reply.header.Get("Content-Type") != "image/png" {
			t.Fatalf("image: %d %s", reply.status, reply.body)
		}
		swapped := strings.Replace(imagePath, "a.png", "b.png", 1)
		if reply := f.call(id.ID{}, "GET", swapped, "", ""); reply.status != 404 || reply.code(t) != "mail_not_found" {
			t.Fatalf("swapped: %d %s", reply.status, reply.body)
		}
		f.state.ImageProxy = rrProxy{fail: true}
		if reply := f.call(id.ID{}, "GET", imagePath, "", ""); reply.status != http.StatusBadGateway ||
			reply.code(t) != "mail_image_unavailable" || reply.json(t)["instance"] != "/api/v1/mail/image" {
			t.Fatalf("refused: %d %s", reply.status, reply.body)
		}
		if reply := f.call(id.ID{}, "GET", "/api/v1/mail/image?u=x", "", ""); reply.status != http.StatusBadRequest {
			t.Fatalf("no sig: %d", reply.status)
		}
	})
}

func TestContentViewTokensAreBoundToALiveSessionAndAReader(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rrSetup(t, database)
		_, message := f.deliver(rrMail("b1", "Bound", "Bound."), mail.DmarcVerdictPass)
		url := f.path(f.viewURL(f.ann, message, false))
		// The text-only document escapes the body.
		if reply := f.call(id.ID{}, "GET", url, "", ""); reply.status != http.StatusOK ||
			!strings.Contains(reply.body, "<pre>Bound.") {
			t.Fatalf("document: %d %s", reply.status, reply.body)
		}
		claims, _ := base64.RawURLEncoding.DecodeString(strings.Split(strings.TrimPrefix(url, "/api/v1/mail/content/"), ".")[0])
		sessionID := id.MustParse(strings.Split(string(claims), ".")[0])
		key := NewViewKey(&rrAppKey)
		now := int64(timestamp.Now())
		grant := func(session id.ID, expires int64) *ViewGrant {
			return &ViewGrant{SessionID: session, WorkspaceID: f.workspace, MessageID: message,
				ExpiresAt: timestamp.Millis(expires)}
		}
		content := func(token string) int {
			reply := f.call(id.ID{}, "GET", "/api/v1/mail/content/"+token, "", "")
			if reply.status == 404 && (reply.code(t) != "mail_not_found" || reply.json(t)["instance"] != "/api/v1/mail/content") {
				t.Fatalf("not found: %s", reply.body)
			}
			return reply.status
		}
		fresh := key.Sign(ViewPurposeView, grant(sessionID, now+60_000), "")
		if content(fresh) != 200 {
			t.Fatal("a token signed here works like the API's")
		}
		other := NewViewKey(&[32]byte{1})
		altered := []byte(fresh)
		if altered[len(altered)-1] == 'A' {
			altered[len(altered)-1] = 'B'
		} else {
			altered[len(altered)-1] = 'A'
		}
		for name, token := range map[string]string{
			"expired":         key.Sign(ViewPurposeView, grant(sessionID, now-1), ""),
			"another key":     other.Sign(ViewPurposeView, grant(sessionID, now+60_000), ""),
			"altered":         string(altered),
			"another purpose": key.Sign(ViewPurposePart, grant(sessionID, now+60_000), ""),
			"garbage":         "garbage",
			"too long":        fresh + strings.Repeat("A", 600),
		} {
			if status := content(token); status != 404 {
				t.Fatalf("%s: %d", name, status)
			}
		}
		// An image signature of a view without Load images opens nothing.
		image := "https://images.example/a.png"
		noImages := key.Sign(ViewPurposeImage, grant(sessionID, now+60_000), image)
		if reply := f.call(id.ID{}, "GET", "/api/v1/mail/image?u="+formURLEncode(image)+"&sig="+noImages, "", ""); reply.status != 404 {
			t.Fatalf("image without load images: %d %s", reply.status, reply.body)
		}
		// Without a public origin the URLs are root-relative and the document allows only its own origin.
		f.state.PublicOrigin = ""
		relative := f.viewURL(f.ann, message, false)
		if !strings.HasPrefix(relative, "/api/v1/mail/content/") {
			t.Fatalf("relative url: %s", relative)
		}
		csp := f.call(id.ID{}, "GET", relative, "", "").header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "img-src 'self' data:") || !strings.HasSuffix(csp, "frame-ancestors 'self'") {
			t.Fatalf("csp: %s", csp)
		}
		f.state.PublicOrigin = "https://orbit.test"
		// The session of a member who does not read the mailbox.
		var bobSession string
		if err := database.Pool().QueryRowContext(f.ctx, "SELECT id FROM sessions WHERE user_id = $1", f.bob).
			Scan(&bobSession); err != nil {
			t.Fatal(err)
		}
		if status := content(key.Sign(ViewPurposeView, grant(id.MustParse(bobSession), now+60_000), "")); status != 404 {
			t.Fatalf("bob: %d", status)
		}
		// Leaving the mailbox, then signing out, end the token at once.
		f.exec("DELETE FROM mailbox_members WHERE membership_id = $1", f.annMembership)
		if status := content(fresh); status != 404 {
			t.Fatalf("left: %d", status)
		}
		f.exec("INSERT INTO mailbox_members (mailbox_id, membership_id, created_at) VALUES ($1, $2, 0)", f.mailbox,
			f.annMembership)
		f.exec("UPDATE sessions SET revoked_at = 1 WHERE id = $1", sessionID)
		if status := content(fresh); status != 404 {
			t.Fatalf("signed out: %d", status)
		}
	})
}

func TestContentOriginServesTheViewAndTheAppFramesIt(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rrSetup(t, database)
		f.state.ContentOrigin = "https://mail.orbit-content.test"
		_, message := f.deliver(rrRelated("c1"), mail.DmarcVerdictPass)
		url := f.viewURL(f.ann, message, false)
		if !strings.HasPrefix(url, "https://mail.orbit-content.test/api/v1/mail/content/") {
			t.Fatalf("url: %s", url)
		}
		document := f.call(id.ID{}, "GET", f.path(url), "", "MAIL.orbit-content.test")
		if document.status != http.StatusOK {
			t.Fatalf("document: %d %s", document.status, document.body)
		}
		csp := document.header.Get("Content-Security-Policy")
		if !strings.Contains(csp, "img-src https://mail.orbit-content.test data:") ||
			!strings.HasSuffix(csp, "frame-ancestors https://orbit.test") {
			t.Fatalf("csp: %s", csp)
		}
		// The app's host serves no mail content.
		if reply := f.call(id.ID{}, "GET", f.path(url), "", "orbit.test"); reply.status != 404 {
			t.Fatalf("app host: %d", reply.status)
		}
		if reply := f.call(id.ID{}, "GET", "/mail/f/whatever", "", "orbit.test"); reply.status != 404 ||
			reply.json(t)["instance"] != "/mail/f" {
			t.Fatalf("file link on the app host: %d %s", reply.status, reply.body)
		}
	})
}

func TestContentDownloadsAndSenderPrefs(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		f := rrSetup(t, database)
		raw := rrRelated("d1")
		thread, message := f.deliver(raw, mail.DmarcVerdictPass)
		photo := f.attachmentID(message, "photo.png")
		svg := f.attachmentID(message, "x.svg")
		attachment := f.base + "/attachments/"

		reply := f.call(f.ann, "GET", attachment+photo.String(), "", "")
		if reply.status != 200 || reply.body != rrPNG || reply.header.Get("Content-Type") != "image/png" ||
			reply.header.Get("Content-Disposition") != `attachment; filename="photo.png"; filename*=UTF-8''photo.png` ||
			reply.header.Get("X-Content-Type-Options") != "nosniff" || reply.header.Get("Cache-Control") != "private, no-store" {
			t.Fatalf("photo: %d %v", reply.status, reply.header)
		}
		if reply := f.call(f.ann, "GET", attachment+photo.String()+"?inline=1", "", ""); !strings.HasPrefix(
			reply.header.Get("Content-Disposition"), "inline;") {
			t.Fatalf("inline: %v", reply.header)
		}
		if reply := f.call(f.ann, "GET", attachment+svg.String()+"?inline=1", "", ""); reply.status != 200 ||
			reply.header.Get("Content-Type") != "application/octet-stream" ||
			!strings.HasPrefix(reply.header.Get("Content-Disposition"), "attachment;") {
			t.Fatalf("svg: %d %v", reply.status, reply.header)
		}
		original := f.call(f.ann, "GET", f.base+"/messages/"+message.String()+"/raw", "", "")
		if original.status != 200 || original.body != string(raw) || original.header.Get("Content-Type") != "message/rfc822" ||
			original.header.Get("Content-Disposition") != `attachment; filename="Photos.eml"; filename*=UTF-8''Photos.eml` {
			t.Fatalf("raw: %d %v", original.status, original.header)
		}
		// Outsiders of the mailbox get not found from every content route.
		for _, path := range []string{attachment + photo.String(), f.base + "/messages/" + message.String() + "/raw"} {
			if reply := f.call(f.bob, "GET", path, "", ""); reply.status != 404 || reply.code(t) != "mail_not_found" {
				t.Fatalf("bob %s: %d %s", path, reply.status, reply.body)
			}
		}
		if reply := f.call(f.bob, "POST", f.base+"/messages/"+message.String()+"/view-url", `{"load_images":false}`, ""); reply.status != 404 {
			t.Fatalf("bob view url: %d", reply.status)
		}
		if reply := f.call(f.ann, "POST", f.base+"/messages/"+message.String()+"/view-url", `{}`, ""); reply.status != 400 {
			t.Fatalf("view url without load_images: %d", reply.status)
		}

		pref := f.call(f.ann, "PUT", f.base+"/sender-prefs", `{"address":" Carl@Sender.TEST ","load_images":true}`, "")
		if pref.status != 200 || pref.body != `{"address":"carl@sender.test","load_images":true}` {
			t.Fatalf("pref: %d %s", pref.status, pref.body)
		}
		detail := f.ok(f.ann, "GET", f.base+"/threads/"+thread.String(), "")
		if messages, _ := detail["messages"].([]any); len(messages) != 1 || messages[0].(map[string]any)["load_images_default"] != true {
			t.Fatalf("load images default: %v", detail)
		}
		if reply := f.call(f.ann, "PUT", f.base+"/sender-prefs", `{"address":"x","load_images":true}`, ""); reply.status != 422 {
			t.Fatalf("bad address: %d %s", reply.status, reply.body)
		}
		// File links: an unknown token and a revoke of another member's link are not found.
		if reply := f.call(id.ID{}, "GET", "/mail/f/unknown", "", ""); reply.status != 404 || reply.json(t)["instance"] != "/mail/f" {
			t.Fatalf("file link: %d %s", reply.status, reply.body)
		}
		revoke := f.base + "/threads/" + thread.String() + "/messages/" + message.String() + "/file-links/" +
			id.New().String() + "/revoke"
		if reply := f.call(f.ann, "POST", revoke, "", ""); reply.status != 404 || reply.code(t) != "mail_not_found" {
			t.Fatalf("revoke: %d %s", reply.status, reply.body)
		}
	})
}

func TestContentDispositionAndFormEncoding(t *testing.T) {
	if got := disposition("attachment", "Bericht \"Q3\"; 100% ü.pdf"); got !=
		`attachment; filename="Bericht _Q3__ 100_ _.pdf"; filename*=UTF-8''Bericht%20%22Q3%22%3B%20100%25%20%C3%BC.pdf` {
		t.Fatalf("disposition: %s", got)
	}
	if got := formURLEncode("https://x.test/a b*~é?q=1&r"); got != "https%3A%2F%2Fx.test%2Fa+b*%7E%C3%A9%3Fq%3D1%26r" {
		t.Fatalf("form: %s", got)
	}
}
