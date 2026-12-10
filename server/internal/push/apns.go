package push

// apns.go: native iOS pushes through Apple's push service (APNs): the payload, the provider token,
// and ApnsClient, which sends over HTTP/2 to /3/device/<token>.
//
// The provider token is a JWT (ES256) signed with the team's .p8 key. APNs takes one for an hour and refuses
// tokens that change more often than every 20 minutes, so one is kept for tokenLifetime and made again early only
// when APNs says it expired.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// ApnsMaxPayloadBytes is the largest payload APNs takes for an alert.
const ApnsMaxPayloadBytes = 4096

const (
	// The longest apns-collapse-id APNs takes.
	collapseIDBytes = 64
	// How long a provider token is used: within the 20 to 60 minutes APNs asks for.
	tokenLifetime = 40 * time.Minute
	// How long APNs keeps a push for a phone that is not reachable.
	expirationSeconds  = 24 * 60 * 60
	apnsProductionHost = "https://api.push.apple.com"
	apnsSandboxHost    = "https://api.sandbox.push.apple.com"
)

// ApnsEnvironment is which APNs a device token belongs to: sandbox for development builds, production for the
// App Store and TestFlight.
type ApnsEnvironment string

const (
	ApnsProduction ApnsEnvironment = "production"
	ApnsSandbox    ApnsEnvironment = "sandbox"
)

// ParseApnsEnvironment is ApnsEnvironment::parse.
func ParseApnsEnvironment(value string) (ApnsEnvironment, bool) {
	switch ApnsEnvironment(value) {
	case ApnsProduction, ApnsSandbox:
		return ApnsEnvironment(value), true
	}
	return "", false
}

// UnmarshalJSON refuses a value that is not a known environment.
func (e *ApnsEnvironment) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	parsed, ok := ParseApnsEnvironment(value)
	if !ok {
		return fmt.Errorf("unknown variant `%s`", value)
	}
	*e = parsed
	return nil
}

func (e ApnsEnvironment) host() string {
	if e == ApnsSandbox {
		return apnsSandboxHost
	}
	return apnsProductionHost
}

// ApnsDevice is a phone the user gets pushes on.
type ApnsDevice struct {
	ID id.ID
	// Lowercase hex.
	Token       string
	Environment ApnsEnvironment
}

// ApnsMessage is what goes to every phone of a notice, or of a ring.
type ApnsMessage struct {
	Payload    []byte
	CollapseID string
	PushType   ApnsPushType
	// When APNs drops the push for a phone it cannot reach (seconds since the epoch); nil: in a day.
	ExpiresAt *int64
}

// ApnsPushType is an alert (a notification) or a VoIP push (a call that rings through CallKit, topic
// <topic>.voip).
type ApnsPushType string

const (
	ApnsAlert ApnsPushType = "alert"
	ApnsVoip  ApnsPushType = "voip"
)

// ApnsSender sends one push to one phone.
type ApnsSender interface {
	Send(ctx context.Context, device ApnsDevice, message ApnsMessage) error
}

// ParseApnsToken is the device token as it is stored (lowercase hex); ok is false when it is no APNs token.
// Tokens are 32 bytes today; Apple may make them longer.
func ParseApnsToken(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if len(token) < 16 || len(token) > 200 || len(token)%2 != 0 {
		return "", false
	}
	for i := 0; i < len(token); i++ {
		if !isHexDigit(token[i]) {
			return "", false
		}
	}
	return strings.ToLower(token), true
}

func isHexDigit(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b && b <= 'f' || 'A' <= b && b <= 'F'
}

// apnsMessage is the message of a clamped notice. Notices with the same tag replace each other on the phone, as in
// a browser, and group in one thread.
func apnsMessage(notice Notice) ApnsMessage {
	payload, _ := jsonx.Marshal(map[string]any{
		"aps": map[string]any{
			"alert":     map[string]any{"title": notice.Title, "body": notice.Body},
			"sound":     "default",
			"thread-id": notice.Tag,
		},
		"url": notice.URL,
	})
	return ApnsMessage{Payload: payload, CollapseID: truncate(notice.Tag, collapseIDBytes), PushType: ApnsAlert}
}

// truncate is the longest start of text of at most n bytes that ends at a character boundary.
func truncate(text string, n int) string {
	end := min(len(text), n)
	for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

// ApnsClient sends to APNs with the team's key. It shares its HTTP/2 connections and its token.
type ApnsClient struct {
	client      *http.Client
	credentials *apnsCredentials
}

type apnsCredentials struct {
	key    *ecdsa.PrivateKey
	keyID  string
	teamID string
	topic  string

	mu sync.Mutex
	// The provider token and when it was made; empty when there is none.
	token string
	made  time.Time
}

func (c *apnsCredentials) currentToken() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Since(c.made) < tokenLifetime {
		return c.token
	}
	c.token = ES256JWT(c.key,
		map[string]any{"alg": "ES256", "kid": c.keyID},
		map[string]any{"iss": c.teamID, "iat": timestamp.Now().Int64() / 1000})
	c.made = time.Now()
	return c.token
}

// expired: APNs said expired expired, so the next push makes another one. Pushes that were sent with the same
// token at the same time do not each make one.
func (c *apnsCredentials) expired(expired string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == expired {
		c.token = ""
	}
}

// NewApnsClient is a client for this key; an error when the key is not a PKCS#8 P-256 key in PEM.
func NewApnsClient(cfg *config.APNSConfig) (*ApnsClient, error) {
	key, ok := parseP8(cfg.Key.Expose())
	if !ok {
		return nil, errors.New("ORBIT_APNS_KEY is not a .p8 key (PKCS#8 P-256 PEM)")
	}
	// APNs speaks HTTP/2 only; TLS negotiates it (ALPN h2).
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	return &ApnsClient{
		client:      &http.Client{Transport: transport, CheckRedirect: noRedirects},
		credentials: &apnsCredentials{key: key, keyID: cfg.KeyID, teamID: cfg.TeamID, topic: cfg.Topic},
	}, nil
}

func parseP8(text string) (*ecdsa.PrivateKey, bool) {
	block, rest := pem.Decode([]byte(strings.TrimSpace(text)))
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, false
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, false
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, false
	}
	return key, true
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (a *ApnsClient) Send(ctx context.Context, device ApnsDevice, message ApnsMessage) error {
	credentials := a.credentials
	token := credentials.currentToken()
	expiration := timestamp.Now().Int64()/1000 + expirationSeconds
	if message.ExpiresAt != nil {
		expiration = *message.ExpiresAt
	}
	topic, pushType := credentials.topic, "alert"
	if message.PushType == ApnsVoip {
		topic, pushType = credentials.topic+".voip", "voip"
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		device.Environment.host()+"/3/device/"+device.Token, bytes.NewReader(message.Payload))
	if err != nil {
		return &SendError{Kind: Failed, Reason: "APNs request: " + err.Error()}
	}
	request.Header.Set("authorization", "bearer "+token)
	request.Header.Set("apns-topic", topic)
	request.Header.Set("apns-push-type", pushType)
	request.Header.Set("apns-priority", "10")
	request.Header.Set("apns-expiration", strconv.FormatInt(expiration, 10))
	request.Header.Set("content-type", "application/json")
	if message.CollapseID != "" {
		request.Header.Set("apns-collapse-id", message.CollapseID)
	}
	response, err := a.client.Do(request)
	if err != nil {
		return busy("APNs did not answer")
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status == http.StatusOK {
		return nil
	}
	var refusal struct {
		Reason string `json:"reason"`
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if json.Unmarshal(body, &refusal) != nil {
		refusal.Reason = ""
	}
	refused := fmt.Sprintf("APNs status %d %s", status, refusal.Reason)
	switch {
	case status == 410 || status == 400 && (refusal.Reason == "BadDeviceToken" || refusal.Reason == "DeviceTokenNotForTopic"):
		return gone()
	// The same push goes again with a new token.
	case status == 403 && refusal.Reason == "ExpiredProviderToken":
		credentials.expired(token)
		return busy(refused)
	case status == 429 || status >= 500 && status <= 599:
		return busy(refused)
	}
	return &SendError{Kind: Failed, Reason: refused}
}
