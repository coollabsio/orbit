package mailroutes

// Mail content (spec §6.5, §7 Content, §10): the view URL, the sandboxed HTML document,
// inline parts, the image proxy, attachment and .eml downloads, file links and the per-sender image choice.
//
// The reading pane frames the document in a sandboxed iframe (opaque origin), so the frame sends no Orbit cookie.
// Its URLs carry a token instead: HMAC-SHA256 under ViewKey (HKDF-SHA256 of the app key, label mail-view) over the
// session, workspace, message, the load-images choice and the expiry. Every use checks that the session is still
// live and that its user still reads the message. A bad, expired or foreign token is mail_not_found, like a
// message the caller does not read.

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/imageproxy"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

func init() {
	addRoutes(
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/messages/{message_id}/view-url",
			handler: (*handlers).createMailViewURL},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/messages/{message_id}/raw",
			handler: (*handlers).downloadMailMessage},
		route{pattern: "GET /api/v1/workspaces/{workspace_id}/mail/attachments/{attachment_id}",
			handler: (*handlers).downloadMailAttachment},
		route{pattern: "PUT /api/v1/workspaces/{workspace_id}/mail/sender-prefs", handler: (*handlers).setMailSenderPref},
		route{pattern: "GET /api/v1/mail/content/{token}", handler: (*handlers).getMailContent},
		route{pattern: "GET /api/v1/mail/parts/{token}/{attachment_id}", handler: (*handlers).getMailPart},
		route{pattern: "GET /api/v1/mail/image", handler: (*handlers).getMailImage},
		route{pattern: "GET /mail/f/{token}", handler: (*handlers).downloadMailFile},
		route{pattern: "POST /api/v1/workspaces/{workspace_id}/mail/threads/{thread_id}/messages/{message_id}/file-links/{link_id}/revoke",
			handler: (*handlers).revokeMailFileLink},
	)
}

// ViewURLTTLMs is how long a view URL may be opened.
const ViewURLTTLMs int64 = 5 * 60 * 1000

// SubresourceTTLMs is how long the part and image URLs inside a document work (the reader may scroll a while).
const SubresourceTTLMs int64 = 60 * 60 * 1000

// Longest token accepted.
const maxTokenBytes = 512

// Inline part types (the spec's image types; no SVG).
var inlineImageTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp", "image/avif"}

// ViewPurpose is what a signed mail content URL may open.
type ViewPurpose int

const (
	// ViewPurposeView is the HTML document of a message.
	ViewPurposeView ViewPurpose = iota
	// ViewPurposePart is an inline part (cid: image) of the message.
	ViewPurposePart
	// ViewPurposeImage is one remote image through the proxy (the URL is signed with it).
	ViewPurposeImage
)

func (p ViewPurpose) label() string {
	switch p {
	case ViewPurposePart:
		return "part"
	case ViewPurposeImage:
		return "image"
	}
	return "view"
}

// ViewGrant is the claims of a signed mail content URL.
type ViewGrant struct {
	SessionID   id.ID
	WorkspaceID id.ID
	MessageID   id.ID
	LoadImages  bool
	ExpiresAt   timestamp.Millis
}

func (g *ViewGrant) claims() string {
	load := "0"
	if g.LoadImages {
		load = "1"
	}
	return g.SessionID.String() + "." + g.WorkspaceID.String() + "." + g.MessageID.String() + "." + load + "." +
		strconv.FormatInt(int64(g.ExpiresAt), 10)
}

func parseViewGrant(claims string) (ViewGrant, bool) {
	fields := strings.Split(claims, ".")
	if len(fields) != 5 {
		return ViewGrant{}, false
	}
	var grant ViewGrant
	var err error
	if grant.SessionID, err = id.Parse(fields[0]); err != nil {
		return ViewGrant{}, false
	}
	if grant.WorkspaceID, err = id.Parse(fields[1]); err != nil {
		return ViewGrant{}, false
	}
	if grant.MessageID, err = id.Parse(fields[2]); err != nil {
		return ViewGrant{}, false
	}
	switch fields[3] {
	case "0":
	case "1":
		grant.LoadImages = true
	default:
		return ViewGrant{}, false
	}
	expires, err := strconv.ParseInt(fields[4], 10, 64)
	if err != nil {
		return ViewGrant{}, false
	}
	grant.ExpiresAt = timestamp.Millis(expires)
	return grant, true
}

// ViewKey is the key of mail content URLs, derived from the app key.
type ViewKey [32]byte

// NewViewKey is ViewKey::new: HKDF-SHA256 of the app key (no salt), info mail-view.
func NewViewKey(appKey *[32]byte) ViewKey {
	derived, err := hkdf.Key(sha256.New, appKey[:], nil, "mail-view", 32)
	if err != nil {
		panic("32 bytes is a valid HKDF-SHA256 length")
	}
	var key ViewKey
	copy(key[:], derived)
	return key
}

func (k *ViewKey) mac(purpose ViewPurpose, claims, extra string) []byte {
	mac := hmac.New(sha256.New, k[:])
	mac.Write([]byte(purpose.label()))
	mac.Write([]byte{0})
	mac.Write([]byte(claims))
	mac.Write([]byte{0})
	mac.Write([]byte(extra))
	return mac.Sum(nil)
}

// Sign is a URL-safe token for grant; extra is bound too (the image URL for ViewPurposeImage).
func (k *ViewKey) Sign(purpose ViewPurpose, grant *ViewGrant, extra string) string {
	claims := grant.claims()
	return base64.RawURLEncoding.EncodeToString([]byte(claims)) + "." +
		base64.RawURLEncoding.EncodeToString(k.mac(purpose, claims, extra))
}

// decodeURLSafe is base64 URL_SAFE_NO_PAD decoding with no padding, no line breaks, no
// trailing bits.
func decodeURLSafe(value string) ([]byte, bool) {
	if strings.ContainsAny(value, "\r\n") {
		return nil, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return decoded, err == nil
}

// Verify is the grant of a token signed for purpose and extra that has not expired at now.
func (k *ViewKey) Verify(purpose ViewPurpose, token, extra string, now timestamp.Millis) (ViewGrant, bool) {
	if len(token) > maxTokenBytes {
		return ViewGrant{}, false
	}
	encodedClaims, encodedTag, found := strings.Cut(token, ".")
	if !found {
		return ViewGrant{}, false
	}
	claims, ok := decodeURLSafe(encodedClaims)
	if !ok || !utf8.Valid(claims) {
		return ViewGrant{}, false
	}
	tag, ok := decodeURLSafe(encodedTag)
	if !ok || !hmac.Equal(k.mac(purpose, string(claims), extra), tag) {
		return ViewGrant{}, false
	}
	grant, ok := parseViewGrant(string(claims))
	if !ok || grant.ExpiresAt <= now {
		return ViewGrant{}, false
	}
	return grant, true
}

func (h *handlers) viewKey() ViewKey { return NewViewKey(h.Mail.AppKey()) }

// ImageProxy is what the image route calls of imageproxy.ImageProxy (package imageproxy), so a test can
// stand in for it. A nil State.ImageProxy is a default imageproxy.New().
type ImageProxy interface {
	Fetch(ctx context.Context, raw string) (imageproxy.ProxiedImage, error)
}

var defaultImageProxy = sync.OnceValue(func() *imageproxy.ImageProxy { return imageproxy.New() })

// mailViewURLBody is MailViewUrlBody.
type mailViewURLBody struct {
	// Rewrite remote images to the image proxy (Load images); otherwise they are removed.
	LoadImages bool `json:"load_images"`
}

// mailViewURL is MailViewUrl: a short-lived URL of the message's view document, bound to the caller's session.
type mailViewURL struct {
	URL       string           `json:"url"`
	ExpiresAt timestamp.Millis `json:"expires_at"`
}

// mailAttachmentQuery is MailAttachmentQuery.
type mailAttachmentQuery struct {
	// 1: show an allowed image type inline; anything else still downloads.
	Inline *string `json:"inline"`
}

// mailImageQuery is MailImageQuery.
type mailImageQuery struct {
	// The remote image URL.
	U string `json:"u"`
	// The signature from the view document.
	Sig string `json:"sig"`
}

// mailSenderPrefBody is MailSenderPrefBody.
type mailSenderPrefBody struct {
	// The sender address (any case).
	Address string `json:"address"`
	// Load remote images of this sender's mail without asking (only while DMARC passes).
	LoadImages bool `json:"load_images"`
}

// mailSenderPref is MailSenderPref.
type mailSenderPref struct {
	// Lower case.
	Address    string `json:"address"`
	LoadImages bool   `json:"load_images"`
}

// problemAt is problem(error, instance, request_id): the problem with a fixed instance.
func problemAt(err error, instance string) error {
	result := problem(err)
	var httpErr *httpx.Error
	if errors.As(result, &httpErr) {
		return httpErr.WithInstance(instance)
	}
	return result
}

func notFoundAt(instance string) error { return problemAt(mailstore.ErrNotFound, instance) }

// tokenUser is token_user: the user of a token's session, when it is still live (IdentityRepository::session_user).
func (h *handlers) tokenUser(c *httpx.Ctx, grant *ViewGrant, instance string) (id.ID, error) {
	now := timestamp.Now()
	var user string
	err := h.Mail.Database().Pool().QueryRowContext(c.Context(),
		"SELECT sessions.user_id FROM sessions JOIN users ON users.id = sessions.user_id "+
			"WHERE sessions.id = $1 AND sessions.revoked_at IS NULL "+
			"AND sessions.idle_expires_at > $2 AND sessions.absolute_expires_at > $3 "+
			"AND users.suspended_at IS NULL",
		grant.SessionID.String(), int64(now), int64(now)).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return id.ID{}, notFoundAt(instance)
	}
	if err == nil {
		var parsed id.ID
		if parsed, err = id.Parse(user); err == nil {
			return parsed, nil
		}
	}
	c.Log().Error("mail content session", "error", err)
	return id.ID{}, httpx.Internal(err).WithInstance(instance)
}

// validHeader is HeaderValue::from_str: no control character but tab.
func validHeader(value string) bool {
	for i := 0; i < len(value); i++ {
		if b := value[i]; (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

// bytesResponse is bytes_response: bytes with the download safety headers.
func bytesResponse(c *httpx.Ctx, bytes []byte, contentType string, disposition string) error {
	header := c.W.Header()
	if validHeader(contentType) {
		header.Set("Content-Type", contentType)
	} else {
		// No type: keep net/http from sniffing one.
		header["Content-Type"] = nil
	}
	if disposition != "" && validHeader(disposition) {
		header.Set("Content-Disposition", disposition)
	}
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	header.Set("Content-Length", strconv.Itoa(len(bytes)))
	c.W.WriteHeader(http.StatusOK)
	_, _ = c.W.Write(bytes)
	return nil
}

// disposition is a Content-Disposition with an ASCII filename and an RFC 5987 filename*.
func disposition(kind, name string) string {
	return fmt.Sprintf("%s; filename=\"%s\"; filename*=%s", kind, asciiFileName(name), rfc5987(name))
}

// asciiFileName is the file name with
// quotes, backslashes, semicolons, percent signs and non-ASCII or control characters as _.
func asciiFileName(name string) string {
	var out strings.Builder
	for _, character := range name {
		switch {
		case character == '"' || character == '\\' || character == ';' || character == '%':
			out.WriteByte('_')
		case character < 0x80 && !(character < 0x20 || character == 0x7f):
			out.WriteRune(character)
		default:
			out.WriteByte('_')
		}
	}
	return out.String()
}

// rfc5987 is a copy of export::names::rfc5987: the RFC 5987 ext-value encoding (UTF-8, percent-encoded
// attr-chars) for filename*=.
func rfc5987(value string) string {
	var out strings.Builder
	out.WriteString("UTF-8''")
	for i := 0; i < len(value); i++ {
		b := value[i]
		if ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9') ||
			strings.IndexByte("!#$&+-.^_`|~", b) >= 0 {
			out.WriteByte(b)
		} else {
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// formURLEncode is url::form_urlencoded::byte_serialize: alphanumerics and *-._ stay, a space is +, every other
// byte is %XX.
func formURLEncode(value string) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		switch {
		case ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9') || strings.IndexByte("*-._", b) >= 0:
			out.WriteByte(b)
		case b == ' ':
			out.WriteByte('+')
		default:
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// createMailViewURL is a short-lived URL of a message's view document (spec §6.5 step 1).
func (h *handlers) createMailViewURL(c *httpx.Ctx) error {
	var body mailViewURLBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	if err := h.Mail.CheckMessageReader(c.Context(), call.WorkspaceID, call.ActorID, messageID); err != nil {
		return problem(err)
	}
	expiresAt := timestamp.Millis(int64(timestamp.Now()) + ViewURLTTLMs)
	key := h.viewKey()
	token := key.Sign(ViewPurposeView, &ViewGrant{SessionID: call.SessionID, WorkspaceID: call.WorkspaceID,
		MessageID: messageID, LoadImages: body.LoadImages, ExpiresAt: expiresAt}, "")
	return c.OK(mailViewURL{URL: h.ContentBase() + "/api/v1/mail/content/" + token, ExpiresAt: expiresAt})
}

// getMailContent is the sanitized view document of a message (spec §6.5): served with a sandbox CSP, a nonce for
// Orbit's height script only, no-referrer and no-store.
func (h *handlers) getMailContent(c *httpx.Ctx) error {
	const instance = "/api/v1/mail/content"
	if !h.ServesContent(c.R) {
		return notFoundAt(instance)
	}
	now := timestamp.Now()
	key := h.viewKey()
	grant, ok := key.Verify(ViewPurposeView, c.Path("token"), "", now)
	if !ok {
		return notFoundAt(instance)
	}
	user, err := h.tokenUser(c, &grant, instance)
	if err != nil {
		return err
	}
	content, err := h.Mail.MessageContent(c.Context(), grant.WorkspaceID, user, grant.MessageID)
	if err != nil {
		return problemAt(err, instance)
	}

	base := h.ContentBase()
	inner := grant
	inner.ExpiresAt = timestamp.Millis(int64(now) + SubresourceTTLMs)
	partToken := key.Sign(ViewPurposePart, &inner, "")
	inlineParts := map[string]id.ID{}
	for _, part := range content.Parts {
		if slices.Contains(inlineImageTypes, part.SniffedType) && part.ContentID != nil {
			inlineParts[mail.ToLowercase(*part.ContentID)] = part.ID
		}
	}
	options := mail.RenderOptions{
		CidURL: func(contentID string) (string, bool) {
			partID, ok := inlineParts[mail.ToLowercase(contentID)]
			if !ok {
				return "", false
			}
			return base + "/api/v1/mail/parts/" + partToken + "/" + partID.String(), true
		},
	}
	if grant.LoadImages {
		options.ProxyURL = func(url string) string {
			sig := key.Sign(ViewPurposeImage, &inner, url)
			return base + "/api/v1/mail/image?u=" + formURLEncode(url) + "&sig=" + sig
		}
	}
	nonce := mail.NewNonce()
	options.Nonce = nonce
	var document string
	html, found := []byte(nil), false
	if content.HTMLPart != nil {
		html, found = mail.PartBytes(content.Raw, *content.HTMLPart)
	}
	content.Raw = nil
	if found {
		document = mail.RenderDocument(mail.LossyUTF8(html), options).HTML
	} else {
		document = mail.RenderTextDocument(content.BodyText, nonce)
	}

	images := base
	if images == "" {
		images = "'self'"
	}
	ancestors := h.PublicOrigin
	if ancestors == "" {
		ancestors = "'self'"
	}
	csp := mail.CspHeader(nonce, images, ancestors)
	if !validHeader(csp) {
		return notFoundAt(instance)
	}
	header := c.W.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	header.Set("Content-Security-Policy", csp)
	header.Set("Referrer-Policy", "no-referrer")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	header.Set("Content-Length", strconv.Itoa(len(document)))
	c.W.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(c.W, document)
	return nil
}

// getMailPart is an inline image part of a message (cid:), for its view document. Only the allowed image types;
// anything else is mail_not_found.
func (h *handlers) getMailPart(c *httpx.Ctx) error {
	const instance = "/api/v1/mail/parts"
	if !h.ServesContent(c.R) {
		return notFoundAt(instance)
	}
	key := h.viewKey()
	grant, ok := key.Verify(ViewPurposePart, c.Path("token"), "", timestamp.Now())
	if !ok {
		return notFoundAt(instance)
	}
	attachmentID, err := id.Parse(c.Path("attachment_id"))
	if err != nil {
		return notFoundAt(instance)
	}
	user, err := h.tokenUser(c, &grant, instance)
	if err != nil {
		return err
	}
	content, err := h.Mail.AttachmentContent(c.Context(), grant.WorkspaceID, user, attachmentID, &grant.MessageID)
	if err != nil {
		return problemAt(err, instance)
	}
	contentType, ok := mail.SniffImage(content.Bytes)
	if !ok {
		return notFoundAt(instance)
	}
	return bytesResponse(c, content.Bytes, contentType, "inline")
}

// getMailImage is a remote image of a message through Orbit (after Load images): signed by the view document,
// bound to the session; private targets are refused on every hop; image types only.
func (h *handlers) getMailImage(c *httpx.Ctx) error {
	var query mailImageQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	const instance = "/api/v1/mail/image"
	if !h.ServesContent(c.R) {
		return notFoundAt(instance)
	}
	key := h.viewKey()
	grant, ok := key.Verify(ViewPurposeImage, query.Sig, query.U, timestamp.Now())
	if !ok || !grant.LoadImages {
		return notFoundAt(instance)
	}
	user, err := h.tokenUser(c, &grant, instance)
	if err != nil {
		return err
	}
	if err := h.Mail.CheckMessageReader(c.Context(), grant.WorkspaceID, user, grant.MessageID); err != nil {
		return problemAt(err, instance)
	}
	unavailable := httpx.NewError(http.StatusBadGateway, "mail_image_unavailable", "Image unavailable",
		"The image could not be loaded.").WithInstance(instance)
	var proxy ImageProxy = h.ImageProxy
	if proxy == nil {
		proxy = defaultImageProxy()
	}
	image, err := proxy.Fetch(c.Context(), query.U)
	if err != nil {
		c.Log().Debug("mail image proxy", "error", err)
		return unavailable
	}
	return bytesResponse(c, image.Bytes, image.ContentType, "inline")
}

// downloadMailAttachment is an attachment of a message: always a download with nosniff, except an allowed image
// type with inline=1.
func (h *handlers) downloadMailAttachment(c *httpx.Ctx) error {
	var query mailAttachmentQuery
	if err := c.DecodeQuery(&query); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	attachmentID, err := pathID(c, "attachment_id")
	if err != nil {
		return err
	}
	content, err := h.Mail.AttachmentContent(c.Context(), call.WorkspaceID, call.ActorID, attachmentID, nil)
	if err != nil {
		return problem(err)
	}
	image, isImage := mail.SniffImage(content.Bytes)
	kind := "attachment"
	if isImage && query.Inline != nil && *query.Inline == "1" {
		kind = "inline"
	}
	name := "attachment"
	if content.Part.Filename != nil {
		name = *content.Part.Filename
	}
	if !isImage {
		image = "application/octet-stream"
	}
	return bytesResponse(c, content.Bytes, image, disposition(kind, name))
}

// downloadMailMessage is the original message as received (.eml).
func (h *handlers) downloadMailMessage(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	raw, subject, err := h.Mail.MessageRaw(c.Context(), call.WorkspaceID, call.ActorID, messageID)
	if err != nil {
		return problem(err)
	}
	subject = strings.TrimFunc(subject, unicode.IsSpace)
	if runes := []rune(subject); len(runes) > 80 {
		subject = string(runes[:80])
	}
	name := "message.eml"
	if subject != "" {
		name = subject + ".eml"
	}
	return bytesResponse(c, raw, "message/rfc822", disposition("attachment", name))
}

// setMailSenderPref always (or no longer) loads remote images in mail from one sender, for the caller.
func (h *handlers) setMailSenderPref(c *httpx.Ctx) error {
	var body mailSenderPrefBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	address, err := h.Mail.SetSenderPref(c.Context(), call.WorkspaceID, call.ActorID, body.Address, body.LoadImages,
		timestamp.Now())
	if err != nil {
		return problem(err)
	}
	return c.OK(mailSenderPref{Address: address, LoadImages: body.LoadImages})
}

// downloadMailFile is a file sent as a link (spec §5.9): public, on the content origin, never rendered. Anything
// that is not a live link (unknown, expired, revoked) is the same 404. Over the limits is a 429 with Retry-After.
// The file is streamed from its blob.
func (h *handlers) downloadMailFile(c *httpx.Ctx) error {
	const instance = "/mail/f"
	if !h.ServesContent(c.R) {
		return notFoundAt(instance)
	}
	var client *netip.Addr
	if ip := c.Info.ClientIP; ip.IsValid() {
		client = &ip
	}
	link, reader, err := h.Mail.OpenLink(c.Context(), c.Path("token"), client, timestamp.Now())
	if err != nil {
		if errors.Is(err, mailstore.ErrRateLimited) {
			c.W.Header().Set("Retry-After", "60")
		}
		return problemAt(err, instance)
	}
	defer reader.Close()
	// Never the uploaded type: the bytes download, they are not shown.
	header := c.W.Header()
	header.Set("Content-Type", "application/octet-stream")
	if value := disposition("attachment", link.Filename); validHeader(value) {
		header.Set("Content-Disposition", value)
	}
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Cache-Control", "private, no-store")
	header.Set("Referrer-Policy", "no-referrer")
	c.W.WriteHeader(http.StatusOK)
	_, _ = io.Copy(c.W, reader)
	return nil
}

// revokeMailFileLink revokes a file link of a message the caller sent. Another member's message is
// mail_not_found.
func (h *handlers) revokeMailFileLink(c *httpx.Ctx) error {
	call, err := h.enter(c)
	if err != nil {
		return err
	}
	threadID, err := pathID(c, "thread_id")
	if err != nil {
		return err
	}
	messageID, err := pathID(c, "message_id")
	if err != nil {
		return err
	}
	linkID, err := pathID(c, "link_id")
	if err != nil {
		return err
	}
	membership, err := h.Mail.MailMembership(c.Context(), call.WorkspaceID, call.ActorID)
	if err != nil {
		return problem(err)
	}
	view, err := h.Mail.RevokeLink(c.Context(), membership, threadID, messageID, linkID)
	if err != nil {
		return problem(err)
	}
	return c.OK(view)
}
