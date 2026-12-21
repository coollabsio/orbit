package pushrelay

// apns.go: sends alerts and call rings (VoIP pushes) to Apple's push service over HTTP/2 (ported from server/internal/push/apns.go).
//
// The provider token is an ES256 JWT signed with the .p8 key. APNs takes one for an hour and refuses tokens that
// change more often than every 20 minutes, so one is kept for tokenLifetime and made again early only when APNs
// answers 403 ExpiredProviderToken.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	tokenLifetime   = 40 * time.Minute
	apnsExpiration  = 24 * time.Hour
	apnsSendTimeout = 10 * time.Second
	// The largest payload APNs takes for an alert.
	apnsMaxPayload = 4096
	// The largest payload APNs takes for a VoIP push.
	voipMaxPayload = 5120
	// The longest apns-collapse-id APNs takes.
	collapseIDBytes = 64
)

// Notification is one alert for one device.
type Notification struct {
	Title string
	Body  string
	// ThreadID groups notices on the phone, and a newer push with it replaces the older one.
	ThreadID string
	URL      string
	// UserID is the recipient: a phone with several accounts opens the one it is for.
	UserID string
}

// Message is one push to one device.
type Message struct {
	Payload    []byte
	CollapseID string
	// Voip: a call ring for CallKit (topic <topic>.voip), not an alert.
	Voip bool
	// When APNs drops the push for a device it cannot reach; zero: in a day.
	Expiration time.Time
}

// APNsError is a push that APNs refused, or that did not reach APNs (Status 0).
type APNsError struct {
	Status int
	Reason string
}

func (e *APNsError) Error() string {
	return fmt.Sprintf("apns: status %d reason %q", e.Status, e.Reason)
}

// APNsClient sends alerts and VoIP pushes with one provider key. It shares its HTTP/2 connections and its token, and is safe for
// concurrent use.
type APNsClient struct {
	http   *http.Client
	hosts  map[Environment]string
	now    func() time.Time
	key    *ecdsa.PrivateKey
	keyID  string
	teamID string
	topic  string

	mu sync.Mutex
	// The provider token and when it was made; empty when there is none.
	token string
	made  time.Time
}

// NewAPNsClient returns a client for Apple's production and sandbox hosts.
func NewAPNsClient(key *ecdsa.PrivateKey, keyID, teamID, topic string) *APNsClient {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true // APNs speaks HTTP/2 only (ALPN h2).
	return &APNsClient{
		http: &http.Client{
			Transport:     transport,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		hosts: map[Environment]string{
			Production: "https://api.push.apple.com",
			Sandbox:    "https://api.sandbox.push.apple.com",
		},
		now:    time.Now,
		key:    key,
		keyID:  keyID,
		teamID: teamID,
		topic:  topic,
	}
}

// Send sends m to d. A non-nil error is always an *APNsError. When APNs says the provider token expired, Send makes
// a new one and tries once more.
func (c *APNsClient) Send(ctx context.Context, d Device, m Message) error {
	err := c.send(ctx, d, m)
	if e, ok := err.(*APNsError); ok && e.Status == http.StatusForbidden && e.Reason == "ExpiredProviderToken" {
		err = c.send(ctx, d, m)
	}
	return err
}

func (c *APNsClient) send(ctx context.Context, d Device, m Message) error {
	ctx, cancel := context.WithTimeout(ctx, apnsSendTimeout)
	defer cancel()
	jwt := c.providerToken()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.hosts[d.Environment]+"/3/device/"+d.Token, bytes.NewReader(m.Payload))
	if err != nil {
		return &APNsError{Reason: "build request"}
	}
	req.Header.Set("authorization", "bearer "+jwt)
	topic, pushType := c.topic, "alert"
	if m.Voip {
		topic, pushType = c.topic+".voip", "voip"
	}
	expiration := m.Expiration
	if expiration.IsZero() {
		expiration = c.now().Add(apnsExpiration)
	}
	req.Header.Set("apns-topic", topic)
	req.Header.Set("apns-push-type", pushType)
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-expiration", strconv.FormatInt(expiration.Unix(), 10))
	req.Header.Set("content-type", "application/json")
	if m.CollapseID != "" {
		req.Header.Set("apns-collapse-id", truncateBytes(m.CollapseID, collapseIDBytes))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		// The error text holds the URL, and with it the device token: do not keep it.
		return &APNsError{Reason: "no answer"}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil
	}
	var refusal struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&refusal)
	if resp.StatusCode == http.StatusForbidden && refusal.Reason == "ExpiredProviderToken" {
		c.expire(jwt)
	}
	return &APNsError{Status: resp.StatusCode, Reason: refusal.Reason}
}

func (c *APNsClient) providerToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.token != "" && now.Sub(c.made) < tokenLifetime {
		return c.token
	}
	c.token = signES256(c.key,
		map[string]any{"alg": "ES256", "kid": c.keyID},
		map[string]any{"iss": c.teamID, "iat": now.Unix()})
	c.made = now
	return c.token
}

// expire drops token if it is still current, so pushes refused at the same time make only one new token.
func (c *APNsClient) expire(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token = ""
	}
}

// signES256 is a JWT with this header and these claims, signed with key. Maps encode with sorted keys.
func signES256(key *ecdsa.PrivateKey, header, claims map[string]any) string {
	h, _ := json.Marshal(header)
	cl, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding
	signing := enc.EncodeToString(h) + "." + enc.EncodeToString(cl)
	digest := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		panic("ecdsa sign: " + err.Error()) // only a broken random source fails
	}
	sig := make([]byte, 64) // JWS ES256: r and s, 32 bytes each, big-endian.
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc.EncodeToString(sig)
}

// buildPayload returns the APNs JSON for n, with the longest start of the body that fits apnsMaxPayload; ok is
// false when it does not fit even without a body.
func buildPayload(n Notification) ([]byte, bool) {
	if payload := marshalPayload(n); len(payload) <= apnsMaxPayload {
		return payload, true
	}
	// JSON escaping makes some characters up to 6 bytes, so search the rune count instead of computing it.
	body := []rune(n.Body)
	fits := func(runes int) ([]byte, bool) {
		n.Body = string(body[:runes])
		payload := marshalPayload(n)
		return payload, len(payload) <= apnsMaxPayload
	}
	lo, hi := 0, len(body)
	if _, ok := fits(0); !ok {
		return nil, false
	}
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if _, ok := fits(mid); ok {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return fits(lo)
}

// voipPayload is the APNs JSON of a call ring or its end: the app reads call (an object) under "orbit" and reports it
// to CallKit. ok is false when it does not fit voipMaxPayload.
func voipPayload(call json.RawMessage) ([]byte, bool) {
	payload, err := json.Marshal(map[string]any{"aps": map[string]any{}, "orbit": call})
	return payload, err == nil && len(payload) <= voipMaxPayload
}

func marshalPayload(n Notification) []byte {
	alert := map[string]string{"title": n.Title}
	if n.Body != "" {
		alert["body"] = n.Body
	}
	aps := map[string]any{"alert": alert, "sound": "default"}
	if n.ThreadID != "" {
		aps["thread-id"] = n.ThreadID
	}
	p := map[string]any{"aps": aps}
	if n.URL != "" {
		p["url"] = n.URL
	}
	if n.UserID != "" {
		p["user_id"] = n.UserID
	}
	b, _ := json.Marshal(p)
	return b
}

// truncateBytes returns the longest prefix of s of at most n bytes that ends on a rune boundary.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
