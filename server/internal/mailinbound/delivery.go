package mailinbound

// Mail that a provider received and delivered over HTTPS (provider
// intake design §3 P4–P9), the shared path after a provider's request was authenticated. Each envelope recipient
// must be on a domain routed to this provider (P6); the others are recorded as rejected (P9), never stored.
// Orbit checks DKIM and DMARC itself with the provider's SPF result, puts its trace headers on top and stores the
// message through mailintake, so everything after that is the SMTP path.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/imageproxy"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mail/inbound"
	"github.com/coollabsio/orbit/server/internal/maildns"
	"github.com/coollabsio/orbit/server/internal/mailintake"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// providerAuthTimeout is the DKIM and DMARC lookups of one message, as for the listener.
	providerAuthTimeout = 30 * time.Second
	// tokenMemorySecs is how long a Mailgun token is remembered (its timestamp is valid for 5 minutes).
	tokenMemorySecs = inbound.RetryWindowSecs + 60*60
	// bodiesAtOnce is the request bodies read at once: a provider's message can be tens of MiB.
	bodiesAtOnce = 4
	// postshibaAPI is PostShiba's Inbound messages API.
	postshibaAPI = "https://app.postshiba.com/api/v1/inboxes/"
	// resendAPI is Resend's Receiving API.
	resendAPI = "https://api.resend.com/emails/receiving/"
	// smallBytes is for small answers: Resend's message details, SNS certificates and confirmations.
	smallBytes = 256 * 1024
	apiTimeout = 20 * time.Second
	// downloadTimeout is for downloading a raw message (up to the size limit).
	downloadTimeout = 120 * time.Second
	// certCache is how long an SNS signing certificate is kept.
	certCache = time.Hour
)

// DeliveryResultKind is the variant of a DeliveryResult.
type DeliveryResultKind uint8

const (
	// DeliveryStored: stored for at least one recipient (the others, if any, are rejected): Receipts, Rejected.
	DeliveryStored DeliveryResultKind = iota
	// DeliveryNothingDeliverable: no recipient could take it: the first reason and its address (Reason,
	// Recipient).
	DeliveryNothingDeliverable
	// DeliveryConfirmed: an SNS subscription was confirmed (SES).
	DeliveryConfirmed
	// DeliveryAlreadyHandled: handled before: SNS sent a notification again after Orbit stored the message and
	// deleted S3's copy.
	DeliveryAlreadyHandled
	// DeliveryTemporary: storage, the database or a DNS lookup failed: the provider should send it again (Error).
	DeliveryTemporary
	DeliveryTooLarge
)

// DeliveryResult is what became of a delivery. It is comparable.
type DeliveryResult struct {
	Kind DeliveryResultKind
	// Stored.
	Receipts, Rejected int
	// NothingDeliverable.
	Reason    mailstore.RejectReason
	Recipient string
	// Temporary.
	Error string
}

func stored(receipts, rejected int) DeliveryResult {
	return DeliveryResult{Kind: DeliveryStored, Receipts: receipts, Rejected: rejected}
}

func temporary(text string) DeliveryResult {
	return DeliveryResult{Kind: DeliveryTemporary, Error: text}
}

// ProviderIntake is the provider intake of one server: the authenticator, the store and the Mailgun token memory.
type ProviderIntake struct {
	mail   *mailstore.Store
	intake *mailintake.MailIntake
	auth   *mail.Authenticator
	// hostname is the authserv-id and the by name of the trace headers.
	hostname        *maildns.MailHostname
	maxMessageBytes uint64
	// tokens is the Mailgun tokens seen in the last tokenMemorySecs (seconds), to refuse a replay. Per server: in
	// a cluster a replay within the 5-minute timestamp window can reach another server.
	tokensMu sync.Mutex
	tokens   map[string]int64
	// bodies is the request bodies being read; see bodiesAtOnce.
	bodies chan struct{}
	// fetch fetches Resend downloads and SNS certificates and confirmations.
	fetch *imageproxy.SafeFetch
	// s3Endpoint is for tests only: an S3 endpoint instead of https://s3.<region>.amazonaws.com.
	s3Endpoint *string
	// certs is the SNS signing certificates by URL, with when they were fetched.
	certsMu sync.Mutex
	certs   map[string]cachedCert
}

type cachedCert struct {
	pem []byte
	at  time.Time
}

// NewProviderIntake is ProviderIntake::new.
func NewProviderIntake(repo *mailstore.Store, maxMessageBytes uint64, auth *mail.Authenticator,
	hostname *maildns.MailHostname) *ProviderIntake {
	return &ProviderIntake{
		// the limit is for the provider's message; Orbit's trace headers come on top
		intake:          mailintake.New(repo, maxMessageBytes+TraceHeadroom),
		mail:            repo,
		auth:            auth,
		hostname:        hostname,
		maxMessageBytes: maxMessageBytes,
		tokens:          map[string]int64{},
		bodies:          make(chan struct{}, bodiesAtOnce),
		fetch:           imageproxy.NewSafeFetch(),
		certs:           map[string]cachedCert{},
	}
}

// WithFetch is for tests only: fetches through local servers.
func (p *ProviderIntake) WithFetch(fetch *imageproxy.SafeFetch) *ProviderIntake {
	p.fetch = fetch
	return p
}

// WithS3Endpoint is for tests only: SES reads S3 at endpoint (path style).
func (p *ProviderIntake) WithS3Endpoint(endpoint string) *ProviderIntake {
	p.s3Endpoint = &endpoint
	return p
}

// maxBytes is usize::try_from(max_message_bytes).unwrap_or(usize::MAX).
func (p *ProviderIntake) maxBytes() int {
	if p.maxMessageBytes > math.MaxInt {
		return math.MaxInt
	}
	return int(p.maxMessageBytes)
}

// ReceiveResend fetches the message that the webhook names, then delivers it.
func (p *ProviderIntake) ReceiveResend(ctx context.Context, provider *mailstore.MailProvider, apiKey string,
	event inbound.ResendEvent, now timestamp.Millis) DeliveryResult {
	details, err := p.fetch.Get(ctx, resendAPI+event.EmailID, smallBytes, "application/json", &apiKey, apiTimeout,
		imageproxy.FetchingProvider)
	if err != nil {
		return p.failed(ctx, provider, now, "Resend API: "+err.Error())
	}
	// raw and raw.download_url are required, other fields are ignored
	var received struct {
		Raw *struct {
			DownloadURL *string `json:"download_url"`
		} `json:"raw"`
	}
	if json.Unmarshal(details, &received) != nil || received.Raw == nil || received.Raw.DownloadURL == nil {
		return p.failed(ctx, provider, now, "Resend API: no raw message")
	}
	raw, err := p.fetch.Get(ctx, *received.Raw.DownloadURL, p.maxBytes(), "message/rfc822, */*", nil,
		downloadTimeout, imageproxy.FetchingProvider)
	if err != nil {
		return p.failed(ctx, provider, now, "Resend download: "+err.Error())
	}
	return p.Deliver(ctx, provider, inbound.Delivery{
		Raw:        raw,
		MailFrom:   event.MailFrom,
		Recipients: event.Recipients,
		Spf:        inbound.SpfFromHeader(mail.SpfHeaderReceivedSpf),
	}, now)
}

// ReceivePostshiba fetches the raw message that the webhook names (PostShiba keeps it until the webhook
// succeeds), then delivers it.
func (p *ProviderIntake) ReceivePostshiba(ctx context.Context, provider *mailstore.MailProvider, apiKey string,
	event inbound.PostshibaEvent, now timestamp.Millis) DeliveryResult {
	url := postshibaAPI + event.InboxID + "/inbound_messages/" + event.MessageID
	max := p.maxBytes()
	// the answer holds the raw message, the decoded bodies and the attachments in base64
	answerMax := saturatingAdd(saturatingMul3(max), 1024*1024)
	answer, err := p.fetch.Get(ctx, url, answerMax, "application/json", &apiKey, downloadTimeout,
		imageproxy.FetchingProvider)
	if err != nil {
		return p.failed(ctx, provider, now, "PostShiba API: "+err.Error())
	}
	// raw is null for an API key of a user who is not a team admin, and after delivery
	var message struct {
		Raw *string `json:"raw"`
	}
	if json.Unmarshal(answer, &message) != nil || message.Raw == nil {
		return p.failed(ctx, provider, now,
			"PostShiba API: no raw message (the API key must belong to a team admin)")
	}
	spf := inbound.SpfSource{Kind: inbound.SpfNone}
	if event.Spf != nil {
		spf = inbound.SpfSource{Kind: inbound.SpfGiven, Given: *event.Spf}
	}
	return p.Deliver(ctx, provider, inbound.Delivery{
		Raw:        []byte(*message.Raw),
		MailFrom:   event.MailFrom,
		Recipients: event.Recipients,
		Spf:        spf,
	}, now)
}

func saturatingMul3(n int) int {
	if n > math.MaxInt/3 {
		return math.MaxInt
	}
	return n * 3
}

func saturatingAdd(a, b int) int {
	if a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// ReceiveSes is Amazon SES through SNS: checks the topic and the SNS signature, then confirms the subscription,
// or reads the message from S3, delivers it and deletes S3's copy. The error is an inbound.InboundError.
func (p *ProviderIntake) ReceiveSes(ctx context.Context, provider *mailstore.MailProvider, accessKeyID,
	secretAccessKey string, body []byte, now timestamp.Millis) (DeliveryResult, error) {
	message, err := inbound.ParseSns(body)
	if err != nil {
		return DeliveryResult{}, err
	}
	settings := &provider.Settings
	if settings.TopicArn == nil || *settings.TopicArn != message.TopicArn {
		return DeliveryResult{}, inbound.ErrUnauthorized
	}
	if err := inbound.SesFresh(&message, int64(now)/1000); err != nil {
		return DeliveryResult{}, err
	}
	certURL := message.Signed.CertURL
	if !inbound.CertUrlOk(certURL) {
		return DeliveryResult{}, inbound.ErrUnauthorized
	}
	// not noted on the provider: the request is not verified yet
	cert, err := p.Cert(ctx, certURL)
	if err != nil {
		return temporary("SNS certificate: " + err.Error()), nil
	}
	if err := inbound.VerifySns(&message, cert); err != nil {
		return DeliveryResult{}, err
	}
	// from here the request is AWS's: its errors show on the provider
	result, err := p.receiveSns(ctx, provider, accessKeyID, secretAccessKey, &message, now)
	if err != nil {
		p.Note(ctx, provider, now, err.Error())
		return DeliveryResult{}, err
	}
	return result, nil
}

// receiveSns handles a verified SNS message: confirms the subscription, or stores the message from S3.
func (p *ProviderIntake) receiveSns(ctx context.Context, provider *mailstore.MailProvider, accessKeyID,
	secretAccessKey string, message *inbound.SnsMessage, now timestamp.Millis) (DeliveryResult, error) {
	settings := &provider.Settings
	if message.Kind == inbound.SubscriptionConfirmation {
		if !inbound.SnsUrlOk(message.SubscribeURL) {
			return DeliveryResult{}, inbound.ErrUnauthorized
		}
		if _, err := p.fetch.Get(ctx, message.SubscribeURL, smallBytes, "*/*", nil, apiTimeout,
			imageproxy.FetchingProvider); err != nil {
			return p.failed(ctx, provider, now, "SNS confirmation: "+err.Error()), nil
		}
		return DeliveryResult{Kind: DeliveryConfirmed}, nil
	}
	receipt := message.Ses
	if settings.Bucket == nil || settings.Region == nil {
		return DeliveryResult{}, inbound.ErrMalformed("bucket")
	}
	bucket, region := *settings.Bucket, *settings.Region
	prefix := ""
	if settings.Prefix != nil {
		prefix = *settings.Prefix
	}
	if receipt.Bucket != bucket || !strings.HasPrefix(receipt.Key, prefix) {
		return DeliveryResult{}, inbound.ErrUnauthorized
	}
	endpoint := "https://s3." + region + ".amazonaws.com"
	if p.s3Endpoint != nil {
		endpoint = *p.s3Endpoint
	}
	s3, err := files.NewS3Bucket(files.S3Config{
		Endpoint:        endpoint,
		Region:          region,
		Bucket:          bucket,
		Prefix:          "",
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		PathStyle:       p.s3Endpoint != nil,
	})
	if err != nil {
		return p.failed(ctx, provider, now, "S3: "+err.Error()), nil
	}
	raw, found, err := s3.GetBytes(ctx, receipt.Key)
	if err != nil {
		return p.failed(ctx, provider, now, "S3: "+err.Error()), nil
	}
	if !found {
		// SNS sends a notification again when Orbit's answer is late; the first one already stored the message
		// and deleted the object
		return DeliveryResult{Kind: DeliveryAlreadyHandled}, nil
	}
	result := p.Deliver(ctx, provider, inbound.Delivery{
		Raw:        raw,
		MailFrom:   receipt.MailFrom,
		Recipients: receipt.Recipients,
		Spf:        inbound.SpfSource{Kind: inbound.SpfGiven, Given: receipt.Spf},
	}, now)
	// Orbit is the inbox of record: no plaintext copy stays in the bucket (design P8)
	if result.Kind == DeliveryStored || result.Kind == DeliveryNothingDeliverable {
		if err := s3.Delete(ctx, receipt.Key); err != nil {
			slog.Warn("SES message copy not deleted from S3", "error", err.Error(), "key", receipt.Key)
		}
	}
	return result, nil
}

// ConfirmSns confirms an SNS subscription (send route events): fetches its SubscribeURL, which the caller checked
// is an SNS URL, after the message's signature. The error is an imageproxy.FetchError.
func (p *ProviderIntake) ConfirmSns(ctx context.Context, subscribeURL string) error {
	_, err := p.fetch.Get(ctx, subscribeURL, smallBytes, "*/*", nil, apiTimeout, imageproxy.FetchingProvider)
	return err
}

// Cert is the PEM certificate at url, cached for an hour. The caller checked url (inbound.CertUrlOk). The error
// is an imageproxy.FetchError.
func (p *ProviderIntake) Cert(ctx context.Context, url string) ([]byte, error) {
	p.certsMu.Lock()
	cached, ok := p.certs[url]
	p.certsMu.Unlock()
	if ok && time.Since(cached.at) < certCache {
		return cached.pem, nil
	}
	cert, err := p.fetch.Get(ctx, url, smallBytes, "*/*", nil, apiTimeout, imageproxy.FetchingProvider)
	if err != nil {
		return nil, err
	}
	p.certsMu.Lock()
	p.certs[url] = cachedCert{pem: cert, at: time.Now()}
	p.certsMu.Unlock()
	return cert, nil
}

// failed notes text on the provider and asks for the message again.
func (p *ProviderIntake) failed(ctx context.Context, provider *mailstore.MailProvider, now timestamp.Millis,
	text string) DeliveryResult {
	p.Note(ctx, provider, now, text)
	return temporary(text)
}

// Note shows text on the provider in settings (only for a verified request).
func (p *ProviderIntake) Note(ctx context.Context, provider *mailstore.MailProvider, now timestamp.Millis,
	text string) {
	if err := p.mail.RecordProviderReceipt(ctx, provider.ID, now, &text); err != nil {
		slog.Warn("mail provider status not saved", "error", err.Error())
	}
}

// Mail is the store.
func (p *ProviderIntake) Mail() *mailstore.Store { return p.mail }

// MaxMessageBytes is the size limit of a provider's message.
func (p *ProviderIntake) MaxMessageBytes() uint64 { return p.maxMessageBytes }

// TokenSeen is whether a delivered request had token (a replay).
func (p *ProviderIntake) TokenSeen(token string, nowSecs int64) bool {
	p.tokensMu.Lock()
	defer p.tokensMu.Unlock()
	for key, seen := range p.tokens {
		if nowSecs-seen > tokenMemorySecs {
			delete(p.tokens, key)
		}
	}
	_, ok := p.tokens[token]
	return ok
}

// RememberToken remembers the token of a delivered request. A request that failed is not remembered: Mailgun
// sends it again with the same token.
func (p *ProviderIntake) RememberToken(token string, nowSecs int64) {
	p.tokensMu.Lock()
	p.tokens[token] = nowSecs
	p.tokensMu.Unlock()
}

// BodyPermit waits until a request body may be read (at most bodiesAtOnce at a time); release frees the turn.
// ok is false when ctx ended first (never in practice: the semaphore is never closed).
func (p *ProviderIntake) BodyPermit(ctx context.Context) (release func(), ok bool) {
	select {
	case p.bodies <- struct{}{}:
		return func() { <-p.bodies }, true
	case <-ctx.Done():
		return nil, false
	}
}

// Deliver delivers one authenticated message of provider to its routed recipients.
func (p *ProviderIntake) Deliver(ctx context.Context, provider *mailstore.MailProvider, delivery inbound.Delivery,
	now timestamp.Millis) DeliveryResult {
	result := p.deliverInner(ctx, provider, delivery, now)
	var text *string
	switch result.Kind {
	case DeliveryTemporary:
		text = &result.Error
	case DeliveryTooLarge:
		tooLarge := "message over the size limit"
		text = &tooLarge
	}
	if err := p.mail.RecordProviderReceipt(ctx, provider.ID, now, text); err != nil {
		slog.Warn("mail provider status not saved", "error", err.Error())
	}
	return result
}

func (p *ProviderIntake) deliverInner(ctx context.Context, provider *mailstore.MailProvider,
	delivery inbound.Delivery, now timestamp.Millis) DeliveryResult {
	if uint64(len(delivery.Raw)) > p.maxMessageBytes {
		return DeliveryResult{Kind: DeliveryTooLarge}
	}
	var seen []string
	var recipients []mailintake.Recipient
	var rejected []mailstore.NewRejection
recipients:
	for _, rcpt := range delivery.Recipients {
		lower := asciiLower(rcpt)
		for _, s := range seen {
			if s == lower {
				continue recipients
			}
		}
		seen = append(seen, lower)
		routed, err := p.route(ctx, provider, rcpt, now)
		if err != nil {
			return temporary(err.Error())
		}
		switch {
		case routed.recipient != nil:
			recipients = append(recipients, *routed.recipient)
		case routed.drop:
			// a forged or expired bounce address: the provider took the message already, so it is dropped
			// without a trace
		default:
			// a workspace provider lists only in its own workspace: its owner signs what it sends, and must not
			// write into another workspace's list
			workspaceID := provider.WorkspaceID
			if workspaceID == nil {
				workspaceID = routed.workspaceID
			}
			rejected = append(rejected, mailstore.NewRejection{
				WorkspaceID: workspaceID,
				ProviderID:  provider.ID,
				MailFrom:    delivery.MailFrom,
				Recipient:   rcpt,
				Reason:      routed.reason,
			})
		}
	}
	rejectedCount := len(rejected)
	if len(recipients) == 0 && len(rejected) == 0 {
		return stored(0, 0)
	}
	if len(recipients) == 0 {
		reason, recipient := rejected[0].Reason, rejected[0].Recipient
		if err := p.recordRejected(ctx, rejected, now); err != nil {
			return temporary(err.Error())
		}
		return DeliveryResult{Kind: DeliveryNothingDeliverable, Reason: reason, Recipient: recipient}
	}

	hostname := p.hostname.Greeting()
	raw := mail.StripAuthResults(delivery.Raw, hostname)
	var spf *mail.ProviderSpf
	switch delivery.Spf.Kind {
	case inbound.SpfInHeader:
		spf = mail.ProviderSpfOf(raw, delivery.Spf.Header)
	case inbound.SpfGiven:
		given := delivery.Spf.Given
		spf = &given
	}
	helo := ""
	if delivery.Helo != nil {
		helo = *delivery.Helo
	}
	mailFrom := ""
	if delivery.MailFrom != nil {
		mailFrom = *delivery.MailFrom
	}
	checkCtx, cancel := context.WithTimeout(ctx, providerAuthTimeout)
	auth := p.auth.CheckRelayed(checkCtx, raw, mailFrom, helo, spf)
	timedOut := checkCtx.Err() != nil
	cancel()
	if timedOut || auth.TempError {
		return temporary("DNS lookup failed")
	}
	message := []byte(providerTraceHeaders(hostname, provider, auth))
	traceLen := len(message)
	message = append(message, raw...)
	// the provider's server connected to Orbit, not the sender's
	peerIP := delivery.PeerIP
	if !peerIP.IsValid() {
		peerIP = netip.IPv4Unspecified()
	}
	receipts, err := p.intake.Accept(ctx, mailintake.InboundMessage{
		Source:     mailintake.Source{Kind: mailintake.SourceProvider, Provider: provider.Kind},
		Raw:        message,
		TraceLen:   traceLen,
		MailFrom:   delivery.MailFrom,
		Recipients: recipients,
		PeerIP:     peerIP,
		Helo:       helo,
		TLS:        nil,
		Auth:       auth,
	})
	var temporaryError *mailintake.TemporaryError
	switch {
	case err == nil:
		// recorded only once stored: a provider retry after a failure must not list them twice
		if err := p.recordRejected(ctx, rejected, now); err != nil {
			slog.Warn("rejected deliveries not recorded", "error", err.Error())
		}
		return stored(len(receipts), rejectedCount)
	case errors.Is(err, mailintake.ErrTooLarge):
		return DeliveryResult{Kind: DeliveryTooLarge}
	case errors.Is(err, mailintake.ErrQuotaExceeded):
		return temporary("the workspace is over its storage quota")
	case errors.As(err, &temporaryError):
		return temporary(temporaryError.Text)
	}
	return temporary(err.Error())
}

func (p *ProviderIntake) recordRejected(ctx context.Context, rejected []mailstore.NewRejection,
	now timestamp.Millis) error {
	for _, rejection := range rejected {
		if err := p.mail.RecordRejected(ctx, rejection, now); err != nil {
			return err
		}
	}
	return nil
}

// routed is route's answer: recipient when it is delivered, drop for a bad bounce address, otherwise reason with
// the domain's workspace when it has one.
type routed struct {
	recipient   *mailintake.Recipient
	drop        bool
	reason      mailstore.RejectReason
	workspaceID *id.ID
}

// route is the recipient if rcpt is on a domain routed to provider and has a mailbox (or is a test or valid
// bounce address); drop for a bad bounce address; otherwise why not. The error is the database's.
func (p *ProviderIntake) route(ctx context.Context, provider *mailstore.MailProvider, rcpt string,
	now timestamp.Millis) (routed, error) {
	address, err := mail.NormalizeAddress(rcpt)
	if err != nil {
		return routed{reason: mailstore.RejectReasonUnknownAddress}, nil
	}
	workspaceID, providerID, found, err := p.mail.DomainRoute(ctx, address.Domain)
	if err != nil {
		return routed{}, err
	}
	if !found {
		return routed{reason: mailstore.RejectReasonUnknownAddress}, nil
	}
	if providerID == nil || *providerID != provider.ID {
		return routed{reason: mailstore.RejectReasonWrongRoute, workspaceID: &workspaceID}, nil
	}
	lookup, err := p.mail.LookupRecipient(ctx, rcpt, now)
	if err != nil {
		return routed{}, err
	}
	var reason mailstore.RejectReason
	switch lookup.Kind {
	case mailstore.RecipientAccept:
		return routed{recipient: &mailintake.Recipient{Kind: mailintake.RecipientMailbox,
			WorkspaceID: lookup.WorkspaceID, AddressID: lookup.AddressID, Rcpt: rcpt}}, nil
	case mailstore.RecipientHealthTest:
		return routed{recipient: &mailintake.Recipient{Kind: mailintake.RecipientHealthTest,
			TestID: lookup.TestID, Rcpt: rcpt}}, nil
	case mailstore.RecipientBounce:
		return routed{recipient: &mailintake.Recipient{Kind: mailintake.RecipientBounce,
			RecipientID: lookup.RecipientID, Rcpt: rcpt}}, nil
	case mailstore.RecipientBadBounce:
		return routed{drop: true}, nil
	case mailstore.RecipientUnknownUser, mailstore.RecipientInvalid:
		reason = mailstore.RejectReasonUnknownAddress
	case mailstore.RecipientNotLocal, mailstore.RecipientDomainUnavailable:
		reason = mailstore.RejectReasonDomainUnavailable
	case mailstore.RecipientMailboxSuspended:
		reason = mailstore.RejectReasonMailboxSuspended
	}
	return routed{reason: reason, workspaceID: &workspaceID}, nil
}

// RejectText is the text a sender's bounce shows for a rejected address (Cloudflare's setReject).
func RejectText(reason mailstore.RejectReason, recipient string) string {
	why := ""
	switch reason {
	case mailstore.RejectReasonUnknownAddress:
		why = "no such mailbox"
	case mailstore.RejectReasonWrongRoute:
		why = "this domain does not receive mail here"
	case mailstore.RejectReasonDomainUnavailable:
		why = "the domain does not receive mail"
	case mailstore.RejectReasonMailboxSuspended:
		why = "the mailbox does not receive mail"
	}
	return fmt.Sprintf("<%s>: %s", recipient, why)
}

// traceHeaders is the Received (RFC 5321 §4.4) and Authentication-Results (RFC 8601) fields Orbit puts on top of
// a provider's message, CRLF-terminated and folded.
func providerTraceHeaders(hostname string, provider *mailstore.MailProvider, auth mail.AuthOutcome) string {
	date := rfc2822(time.Now())
	results := strings.ReplaceAll(mail.AuthenticationResults(hostname, auth), "; ", ";\r\n\t")
	return fmt.Sprintf("Received: from %s by %s (Orbit) with HTTPS;\r\n\t%s\r\nAuthentication-Results: %s\r\n",
		string(provider.Kind), hostname, date, results)
}

// asciiLower is str::to_ascii_lowercase.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
