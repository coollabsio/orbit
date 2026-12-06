package mailsend

// The HTTP adapters: Mailgun (messages.mime), Amazon SES (outbound-emails with Content.Raw, SigV4) and
// Cloudflare (send_raw). Each takes the signed message as it is.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
)

const (
	// requestTimeout bounds one API call, the message upload included.
	requestTimeout = 120 * time.Second
	// bodyMaxBytes is the most of a response body read.
	bodyMaxBytes = 64 * 1024
	// Recipients in one call: SES and Cloudflare take at most 50; Mailgun 1,000.
	sesBatch        = 50
	cloudflareBatch = 50
	mailgunBatch    = 1000
)

// DeliveryHTTPClient is the client for the HTTP adapters: no redirects, and the name resolved at connect time to
// public addresses only, unless allowPrivate (an instance route, which may name its own base URL on a private
// host).
func DeliveryHTTPClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	dial := dialer.DialContext
	if !allowPrivate {
		dial = files.PublicDialer(dialer)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dial
	transport.Proxy = nil
	return &http.Client{
		Transport:     userAgent{transport},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type userAgent struct{ next http.RoundTripper }

func (u userAgent) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("User-Agent") == "" {
		r.Header.Set("User-Agent", "Orbit")
	}
	return u.next.RoundTrip(r)
}

// APIBase is the API base URL (no trailing slash) of an HTTP route: the provider's, or the route's own base_url
// when allowPrivate (only an instance route may have one). problem non-empty: a setting the kind needs is missing
// or not valid.
func APIBase(kind mailstore.SendRouteKind, settings *mailstore.RouteSettings, allowPrivate bool) (string, string) {
	var provider string
	switch kind {
	case mailstore.SendRouteKindMailgun:
		region := "us"
		if settings.Region != nil {
			region = *settings.Region
		}
		switch region {
		case "us":
			provider = "https://api.mailgun.net"
		case "eu":
			provider = "https://api.eu.mailgun.net"
		case "au":
			provider = "https://api.au.mailgun.net"
		default:
			return "", "The route's Mailgun region is not valid."
		}
	case mailstore.SendRouteKindSes:
		if settings.Region == nil || !hostLabel(*settings.Region) {
			return "", "The route has no valid AWS region."
		}
		provider = "https://email." + *settings.Region + ".amazonaws.com"
	case mailstore.SendRouteKindCloudflare:
		provider = "https://api.cloudflare.com/client/v4"
	default:
		return "", "The route does not send through an HTTP API."
	}
	if settings.BaseURL != nil && allowPrivate {
		return strings.TrimRight(*settings.BaseURL, "/"), ""
	}
	return provider, ""
}

// provider is who answered, for the error texts and the error rules.
type provider string

const (
	providerMailgun    provider = "Mailgun"
	providerSes        provider = "Amazon SES"
	providerCloudflare provider = "Cloudflare"
)

type api struct {
	http *http.Client
	// base has no trailing slash.
	base string
	kind mailstore.SendRouteKind
	// Mailgun: apiKey. SES: region, accessKeyID, secretAccessKey. Cloudflare: accountID, apiToken.
	apiKey, region, accessKeyID, secretAccessKey, accountID, apiToken string
}

// hostLabel reports whether value is a host label of an AWS region (it goes into the host name).
func hostLabel(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '-') {
			return false
		}
	}
	return true
}

// newAPI: problem non-empty when the route lacks a setting it needs (every recipient is deferred).
func newAPI(kind mailstore.SendRouteKind, settings *mailstore.RouteSettings, secrets *mailstore.RouteSecrets,
	ctx *DeliveryContext) (*api, string) {
	base, problem := APIBase(kind, settings, ctx.allowPrivate)
	if problem != "" {
		return nil, problem
	}
	a := &api{http: ctx.http, base: base, kind: kind}
	switch {
	case kind == mailstore.SendRouteKindMailgun && secrets.Kind == "mailgun":
		a.apiKey = secrets.APIKey
	case kind == mailstore.SendRouteKindSes && secrets.Kind == "ses":
		if settings.Region == nil || !hostLabel(*settings.Region) {
			return nil, "The route has no valid AWS region."
		}
		a.region, a.accessKeyID, a.secretAccessKey = *settings.Region, secrets.AccessKeyID, secrets.SecretAccessKey
	case kind == mailstore.SendRouteKindCloudflare && secrets.Kind == "cloudflare":
		if settings.AccountID == nil || len(*settings.AccountID) != 32 || !isHex(*settings.AccountID) {
			return nil, "The route has no valid Cloudflare account ID."
		}
		a.accountID, a.apiToken = *settings.AccountID, secrets.APIToken
	default:
		return nil, "The route's secrets do not match its kind."
	}
	return a, ""
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil && len(s)%2 == 0
}

func (a *api) Deliver(ctx context.Context, outgoing *Outgoing) []Result {
	switch a.kind {
	case mailstore.SendRouteKindMailgun:
		return a.mailgun(ctx, outgoing)
	case mailstore.SendRouteKindSes:
		return a.ses(ctx, outgoing)
	default:
		return a.cloudflare(ctx, outgoing)
	}
}

func chunks(list []string, size int) [][]string {
	var out [][]string
	for len(list) > size {
		out = append(out, list[:size])
		list = list[size:]
	}
	if len(list) > 0 {
		out = append(out, list)
	}
	return out
}

func (a *api) mailgun(ctx context.Context, outgoing *Outgoing) []Result {
	// Mailgun sends for the From domain; its URL takes the A-label form.
	domain, err := mail.NormalizeDomain(outgoing.FromDomain)
	if err != nil {
		return all(outgoing.Recipients, RouteError(fmt.Sprintf(
			"Route error: the From domain %s is not a domain Mailgun can send for", rustDebugString(outgoing.FromDomain))))
	}
	endpoint := fmt.Sprintf("%s/v3/%s/messages.mime", a.base, domain)
	var outcomes []Result
	for _, batch := range chunks(outgoing.Recipients, mailgunBatch) {
		boundary, body := multipart(batch, outgoing.Raw)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		var outcome RecipientOutcome
		if err != nil {
			outcome = Defer("The provider could not be reached: " + err.Error())
		} else {
			request.SetBasicAuth("api", a.apiKey)
			request.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
			outcome = a.outcome(request, providerMailgun, []string{"id"})
		}
		outcomes = append(outcomes, all(batch, outcome)...)
	}
	return outcomes
}

// outcome calls and maps a whole-batch answer.
func (a *api) outcome(request *http.Request, p provider, idPath []string) RecipientOutcome {
	status, body, err := a.call(request)
	if err != nil {
		return Defer(err.Error())
	}
	if status >= 200 && status < 300 {
		return Accept(jsonField(body, idPath))
	}
	return failure(p, status, body)
}

func (a *api) ses(ctx context.Context, outgoing *Outgoing) []Result {
	endpoint, err := url.Parse(a.base + "/v2/email/outbound-emails")
	if err != nil {
		return all(outgoing.Recipients, RouteError("The SES URL is not valid: "+err.Error()))
	}
	host := endpoint.Host
	if host == "" {
		return all(outgoing.Recipients, RouteError("The SES URL has no host"))
	}
	data := base64.StdEncoding.EncodeToString(outgoing.Raw)
	var outcomes []Result
	for _, batch := range chunks(outgoing.Recipients, sesBatch) {
		type raw struct {
			Data string `json:"Data"`
		}
		body, _ := jsonx.Marshal(map[string]any{
			"Destination": map[string]any{"ToAddresses": batch},
			"Content":     map[string]any{"Raw": raw{data}},
		})
		sum := sha256.Sum256(body)
		headers := [][2]string{{"host", host}, {"content-type", "application/json"}}
		path := endpoint.EscapedPath()
		authorization := files.SigV4Authorization("ses", a.region,
			files.SigV4Credentials{AccessKeyID: a.accessKeyID, SecretAccessKey: a.secretAccessKey},
			files.SigV4Request{Method: "POST", Path: path, PayloadHash: hex.EncodeToString(sum[:]), Now: time.Now().UTC()},
			&headers)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
		var outcome RecipientOutcome
		if err != nil {
			outcome = Defer("The provider could not be reached: " + err.Error())
		} else {
			for _, header := range headers {
				// The client sends the same Host itself.
				if header[0] != "host" {
					request.Header.Set(header[0], header[1])
				}
			}
			request.Header.Set("Authorization", authorization)
			outcome = a.outcome(request, providerSes, []string{"MessageId"})
		}
		outcomes = append(outcomes, all(batch, outcome)...)
	}
	return outcomes
}

func (a *api) cloudflare(ctx context.Context, outgoing *Outgoing) []Result {
	if !utf8.Valid(outgoing.Raw) {
		return all(outgoing.Recipients, Reject("5.6.0 Cloudflare takes only UTF-8 messages"))
	}
	endpoint := fmt.Sprintf("%s/accounts/%s/email/sending/send_raw", a.base, a.accountID)
	var outcomes []Result
	for _, batch := range chunks(outgoing.Recipients, cloudflareBatch) {
		body, _ := jsonx.Marshal(map[string]any{
			"from":         outgoing.MailFrom,
			"recipients":   batch,
			"mime_message": string(outgoing.Raw),
		})
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			outcomes = append(outcomes, all(batch, Defer("The provider could not be reached: "+err.Error()))...)
			continue
		}
		request.Header.Set("Authorization", "Bearer "+a.apiToken)
		request.Header.Set("Content-Type", "application/json")
		status, text, err := a.call(request)
		switch {
		case err != nil:
			outcomes = append(outcomes, all(batch, Defer(err.Error()))...)
		case status >= 200 && status < 300:
			outcomes = append(outcomes, cloudflareOutcomes(batch, text)...)
		default:
			outcomes = append(outcomes, all(batch, failure(providerCloudflare, status, text))...)
		}
	}
	return outcomes
}

// multipart is a multipart/form-data body with a to field for each recipient and the message as the message
// file. The boundary is random and not in the message.
func multipart(recipients []string, raw []byte) (string, []byte) {
	var boundary string
	for {
		random := make([]byte, 16)
		_, _ = rand.Read(random)
		boundary = "orbit-" + hex.EncodeToString(random)
		if !bytes.Contains(raw, []byte(boundary)) {
			break
		}
	}
	var body bytes.Buffer
	for _, recipient := range recipients {
		fmt.Fprintf(&body, "--%s\r\nContent-Disposition: form-data; name=\"to\"\r\n\r\n%s\r\n", boundary, recipient)
	}
	fmt.Fprintf(&body, "--%s\r\nContent-Disposition: form-data; name=\"message\"; filename=\"message.mime\"\r\n"+
		"Content-Type: message/rfc822\r\n\r\n", boundary)
	body.Write(raw)
	fmt.Fprintf(&body, "\r\n--%s--\r\n", boundary)
	return boundary, body.Bytes()
}

// call sends the request: the status and the start of the body, or why there is no response.
func (a *api) call(request *http.Request) (int, string, error) {
	ctx, cancel := context.WithTimeout(request.Context(), requestTimeout)
	defer cancel()
	response, err := a.http.Do(request.WithContext(ctx))
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return 0, "", errors.New("The provider did not answer in time")
		}
		return 0, "", fmt.Errorf("The provider could not be reached: %s", reqwestText(err))
	}
	defer response.Body.Close()
	var body []byte
	// SES names the error in a header; keep it with the body.
	if kind := response.Header.Get("x-amzn-errortype"); kind != "" {
		body = append(body, kind+": "...)
	}
	rest, _ := io.ReadAll(io.LimitReader(response.Body, bodyMaxBytes))
	body = append(body, rest...)
	if len(body) > bodyMaxBytes {
		body = body[:bodyMaxBytes]
	}
	return response.StatusCode, strings.ToValidUTF8(string(body), "�"), nil
}

// reqwestText approximates reqwest's error text for a request that got no response.
func reqwestText(err error) string {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "error sending request for url (" + urlErr.URL + ")"
	}
	return err.Error()
}

// sesRouteErrors are SES error types (x-amzn-ErrorType) and messages that mean the route, not the recipient, is
// at fault: an unverified identity (also the sandbox's unverified recipients), a paused or suspended account, a
// missing configuration, throttling.
var sesRouteErrors = []string{
	"not verified", "mailfromdomainnotverified", "sendingpaused", "accountsendingpaused", "accountsuspended",
	"notfoundexception", "throttling", "toomanyrequests", "limitexceeded", "accessdenied",
	"signaturedoesnotmatch", "unrecognizedclient",
}

// failure is the outcome of a call that failed with status. Only an answer about the recipients or the message
// bounces; anything about the route or the provider defers.
func failure(p provider, status int, body string) RecipientOutcome {
	body = strings.TrimSpace(body)
	routeError := func(what string) RecipientOutcome {
		return RouteError(fmt.Sprintf("Route error: %s %s (HTTP %d): %s", p, what, status, body))
	}
	lower := asciiLower(body)
	clientError := status >= 400 && status < 500
	switch {
	case status == 401 || status == 403:
		return routeError("refused the route's credentials")
	case status == 404:
		return routeError("does not know the route's domain or account")
	case status == 402:
		return routeError("refused the account")
	case p == providerSes && clientError && containsAny(lower, sesRouteErrors):
		return routeError("refused to send for the route")
	case clientError && status != 429 && status != 408:
		return Bounce(fmt.Sprintf("%s refused the message (HTTP %d): %s", p, status, body))
	}
	return Defer(fmt.Sprintf("%s answered HTTP %d: %s", p, status, body))
}

func containsAny(text string, needles []string) bool {
	for _, needle := range needles {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

func jsonField(body string, path []string) *string {
	var value any
	if json.Unmarshal([]byte(body), &value) != nil {
		return nil
	}
	for _, key := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		if value, ok = object[key]; !ok {
			return nil
		}
	}
	text, ok := value.(string)
	if !ok {
		return nil
	}
	return &text
}

// cloudflareOutcomes: Cloudflare reports each recipient: delivered or queued (accepted), a permanent bounce, or on
// its suppression list. A recipient it does not list was accepted with the call.
func cloudflareOutcomes(batch []string, body string) []Result {
	var value map[string]json.RawMessage
	_ = json.Unmarshal([]byte(body), &value)
	if string(value["success"]) == "false" {
		errorsText := ""
		if raw, ok := value["errors"]; ok {
			errorsText = compactJSON(raw)
		}
		return all(batch, Defer("Cloudflare: "+errorsText))
	}
	var result struct {
		MessageID            any   `json:"message_id"`
		PermanentBounces     []any `json:"permanent_bounces"`
		SuppressedRecipients []any `json:"suppressed_recipients"`
	}
	_ = json.Unmarshal(value["result"], &result)
	listed := func(list []any, address string) bool {
		for _, item := range list {
			if text, ok := item.(string); ok && eqIgnoreASCIICase(text, address) {
				return true
			}
		}
		return false
	}
	var messageID *string
	if text, ok := result.MessageID.(string); ok {
		messageID = &text
	}
	out := make([]Result, len(batch))
	for i, address := range batch {
		switch {
		case listed(result.PermanentBounces, address):
			out[i] = Result{address, Bounce("5.0.0 Cloudflare: permanent bounce")}
		case listed(result.SuppressedRecipients, address):
			out[i] = Result{address, Bounce("5.7.1 Cloudflare: the address is on its suppression list")}
		default:
			out[i] = Result{address, Accept(messageID)}
		}
	}
	return out
}

// eqIgnoreASCIICase is str::eq_ignore_ascii_case.
func eqIgnoreASCIICase(a, b string) bool {
	return len(a) == len(b) && asciiLower(a) == asciiLower(b)
}

// compactJSON is compact JSON with the object keys sorted.
func compactJSON(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	text, _ := jsonx.Marshal(value)
	return string(text)
}

// rustDebugString is the text in double quotes with the escapes of the delivery error texts that clients match.
func rustDebugString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\r':
			b.WriteString(`\r`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\u{%x}`, c)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
