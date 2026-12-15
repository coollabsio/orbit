package push

// fcm.go: native Android pushes through Firebase Cloud Messaging (FCM HTTP v1): the message, the
// OAuth 2 access token, and FcmClient, which sends to /v1/projects/<project>/messages:send.
//
// The access token comes from Google for a JWT (RS256) signed with the service account's key. It is kept until
// shortly before it expires, and made again early only when FCM refuses it.

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

const (
	// FcmMaxPayloadBytes is the largest message FCM takes.
	FcmMaxPayloadBytes = 4096
	// FcmChannelID is the Android notification channel the app makes; a push names it.
	FcmChannelID = "default"

	fcmScope    = "https://www.googleapis.com/auth/firebase.messaging"
	fcmTokenURL = "https://oauth2.googleapis.com/token"
	fcmHost     = "https://fcm.googleapis.com"
	// How long Google takes the signed JWT for: the most it allows.
	assertionSeconds = 60 * 60
	// An access token is made again this long before it expires.
	tokenMargin = 60 * time.Second
	// How long FCM keeps a push for a phone that is not reachable.
	fcmTTL = "86400s"
)

// FcmDevice is a phone the user gets pushes on.
type FcmDevice struct {
	ID    id.ID
	Token string
}

// FcmMessage is what goes to every phone of a notice: the FCM message without its token. Maps encode with sorted
// keys.
type FcmMessage struct {
	Message map[string]any
}

// Body is the request body for one phone.
func (m FcmMessage) Body(token string) map[string]any {
	message := make(map[string]any, len(m.Message)+1)
	for key, value := range m.Message {
		message[key] = value
	}
	message["token"] = token
	return map[string]any{"message": message}
}

// FcmSender sends one push to one phone.
type FcmSender interface {
	Send(ctx context.Context, device FcmDevice, message FcmMessage) error
}

// FcmDeviceRecord is a phone the user gets pushes on through FCM.
type FcmDeviceRecord struct {
	ID        id.ID            `json:"id"`
	Label     string           `json:"label"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// ParseFcmToken is the registration token as it is stored; ok is false when it is no FCM token. Tokens are about
// 160 characters of base64url with a ':'; Google does not promise a length.
func ParseFcmToken(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if len(token) < 32 || len(token) > 1024 {
		return "", false
	}
	for i := 0; i < len(token); i++ {
		b := token[i]
		if !('a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || b == '-' || b == '_' || b == ':') {
			return "", false
		}
	}
	return token, true
}

// fcmMessage is the message of a clamped notice: the same title, body and url as an APNs push. Notices with the
// same tag replace each other on the phone. user_id is the recipient, as in an APNs push.
func fcmMessage(notice Notice, userID id.ID) FcmMessage {
	return FcmMessage{Message: map[string]any{
		"notification": map[string]any{"title": notice.Title, "body": notice.Body},
		"data":         map[string]any{"url": notice.URL, "user_id": userID.String()},
		"android": map[string]any{
			"priority":     "high",
			"ttl":          fcmTTL,
			"notification": map[string]any{"channel_id": FcmChannelID, "tag": notice.Tag, "sound": "default"},
		},
	}}
}

// fcmEndpoints is where the client gets its access token and sends its pushes (other hosts in tests).
type fcmEndpoints struct {
	token string
	fcm   string
}

// FcmClient sends to FCM with the service account's key. It shares its connections and its token.
type FcmClient struct {
	client      *http.Client
	credentials *fcmCredentials
}

type fcmCredentials struct {
	key         *rsa.PrivateKey
	clientEmail string
	projectID   string
	endpoints   fcmEndpoints

	// Held while a token is fetched: pushes that need one at the same time wait for the same request.
	mu sync.Mutex
	// The access token and when it is made again; empty when there is none.
	token   string
	renewAt time.Time
}

// NewFcmClient is a client for this service account; an error when it is not the JSON key of a Google service
// account. The error never shows the key.
func NewFcmClient(cfg *config.FCMConfig) (*FcmClient, error) {
	return newFcmClient(cfg, fcmEndpoints{token: fcmTokenURL, fcm: fcmHost})
}

func newFcmClient(cfg *config.FCMConfig, endpoints fcmEndpoints) (*FcmClient, error) {
	account, ok := parseServiceAccount(cfg.ServiceAccount.Expose())
	if !ok {
		return nil, errors.New("ORBIT_FCM_SERVICE_ACCOUNT is not the JSON key of a Google service account " +
			"(it needs project_id, client_email and private_key)")
	}
	projectFits := len(account.projectID) >= 1 && len(account.projectID) <= 64
	for i := 0; i < len(account.projectID); i++ {
		b := account.projectID[i]
		if !('a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '-') {
			projectFits = false
		}
	}
	if !projectFits || account.clientEmail == "" {
		return nil, errors.New("ORBIT_FCM_SERVICE_ACCOUNT has no valid project_id or client_email")
	}
	key, ok := parseRSAKey(account.privateKey)
	if !ok {
		return nil, errors.New("the private_key of ORBIT_FCM_SERVICE_ACCOUNT is not an RSA key (PKCS#8 PEM)")
	}
	return &FcmClient{
		client: &http.Client{CheckRedirect: noRedirects},
		credentials: &fcmCredentials{key: key, clientEmail: account.clientEmail, projectID: account.projectID,
			endpoints: endpoints},
	}, nil
}

type serviceAccount struct{ projectID, clientEmail, privateKey string }

// parseServiceAccount reads the three required string fields, with exact names; other fields are ignored.
func parseServiceAccount(text string) (serviceAccount, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal([]byte(text), &fields) != nil || fields == nil {
		return serviceAccount{}, false
	}
	value := func(name string) (string, bool) {
		raw, ok := fields[name]
		var s string
		return s, ok && json.Unmarshal(raw, &s) == nil && string(bytes.TrimSpace(raw)) != "null"
	}
	var account serviceAccount
	var ok1, ok2, ok3 bool
	account.projectID, ok1 = value("project_id")
	account.clientEmail, ok2 = value("client_email")
	account.privateKey, ok3 = value("private_key")
	return account, ok1 && ok2 && ok3
}

// parseRSAKey reads a -----BEGIN PRIVATE KEY----- PEM of an RSA key of 2048 to 4096 bits (what ring signs with).
func parseRSAKey(pem string) (*rsa.PrivateKey, bool) {
	body := strings.TrimSpace(pem)
	body, ok := strings.CutPrefix(body, "-----BEGIN PRIVATE KEY-----")
	if !ok {
		return nil, false
	}
	body, ok = strings.CutSuffix(body, "-----END PRIVATE KEY-----")
	if !ok {
		return nil, false
	}
	der, err := base64.StdEncoding.Strict().DecodeString(strings.Join(strings.Fields(body), ""))
	if err != nil {
		return nil, false
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		return nil, false
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok || key.N.BitLen() < 2048 || key.N.BitLen() > 4096 {
		return nil, false
	}
	return key, true
}

// assertion is the JWT that Google exchanges for an access token (RS256).
func (c *fcmCredentials) assertion(nowSeconds int64) (string, error) {
	header, _ := jsonx.Marshal(map[string]any{"alg": "RS256", "typ": "JWT"})
	claims, _ := jsonx.Marshal(map[string]any{
		"iss":   c.clientEmail,
		"scope": fcmScope,
		"aud":   c.endpoints.token,
		"iat":   nowSeconds,
		"exp":   nowSeconds + assertionSeconds,
	})
	signed := base64URL.EncodeToString(header) + "." + base64URL.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(nil, c.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", &SendError{Kind: Failed, Reason: "the FCM access token could not be signed"}
	}
	return signed + "." + base64URL.EncodeToString(signature), nil
}

// accessToken is the kept access token, or a new one from Google.
func (c *fcmCredentials) accessToken(ctx context.Context, client *http.Client) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.renewAt) {
		return c.token, nil
	}
	assertion, err := c.assertion(timestamp.Now().Int64() / 1000)
	if err != nil {
		return "", err
	}
	// Built by hand: url.Values sorts the keys, form_urlencoded keeps their order.
	form := "grant_type=" + url.QueryEscape("urn:ietf:params:oauth:grant-type:jwt-bearer") +
		"&assertion=" + url.QueryEscape(assertion)
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoints.token, strings.NewReader(form))
	if err != nil {
		return "", &SendError{Kind: Failed, Reason: "Google token request: " + err.Error()}
	}
	request.Header.Set("content-type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		return "", busy("Google did not answer the token request")
	}
	defer response.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	status := response.StatusCode
	if status != http.StatusOK {
		var refusal struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &refusal) != nil {
			refusal.Error = ""
		}
		refused := fmt.Sprintf("Google token status %d %s", status, refusal.Error)
		if status == 429 || status >= 500 {
			return "", busy(refused)
		}
		return "", &SendError{Kind: Failed, Reason: refused}
	}
	var fresh struct {
		AccessToken *string `json:"access_token"`
		ExpiresIn   *uint64 `json:"expires_in"`
	}
	if readErr != nil || json.Unmarshal(body, &fresh) != nil || fresh.AccessToken == nil || fresh.ExpiresIn == nil {
		return "", busy("Google sent no access token")
	}
	lifetime := max(time.Duration(*fresh.ExpiresIn)*time.Second-tokenMargin, 0)
	c.token, c.renewAt = *fresh.AccessToken, time.Now().Add(lifetime)
	return c.token, nil
}

// expired: FCM refused expired, so the next push gets another one.
func (c *fcmCredentials) expired(expired string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == expired {
		c.token = ""
	}
}

// fcmRefusal is what a refused send means. INVALID_ARGUMENT is a bad token only when no other field of the
// message is named: a mistake in the message must not remove every phone.
func fcmRefusal(status int, body []byte) *SendError {
	var refusal struct {
		Error *struct {
			Status  string `json:"status"`
			Details []struct {
				// Set in a google.firebase.fcm.v1.FcmError.
				ErrorCode string `json:"errorCode"`
				// Set in a google.rpc.BadRequest: the fields of the message that are wrong.
				FieldViolations []struct {
					Field string `json:"field"`
				} `json:"fieldViolations"`
			} `json:"details"`
		} `json:"error"`
	}
	code, otherField := "", false
	if json.Unmarshal(body, &refusal) == nil && refusal.Error != nil {
		code = refusal.Error.Status
		for _, detail := range refusal.Error.Details {
			if detail.ErrorCode != "" {
				code = detail.ErrorCode
				break
			}
		}
		for _, detail := range refusal.Error.Details {
			for _, violation := range detail.FieldViolations {
				if violation.Field != "message.token" {
					otherField = true
				}
			}
		}
	}
	refused := fmt.Sprintf("FCM status %d %s", status, code)
	switch {
	case code == "UNREGISTERED" || code == "SENDER_ID_MISMATCH":
		return gone()
	case code == "INVALID_ARGUMENT" && !otherField:
		return gone()
	// An access token that expired: the push goes again with a new one.
	case status == 401 || status == 429 || status >= 500 && status <= 599,
		code == "QUOTA_EXCEEDED" || code == "UNAVAILABLE" || code == "INTERNAL":
		return busy(refused)
	}
	return &SendError{Kind: Failed, Reason: refused}
}

func (f *FcmClient) Send(ctx context.Context, device FcmDevice, message FcmMessage) error {
	credentials := f.credentials
	token, err := credentials.accessToken(ctx, f.client)
	if err != nil {
		return err
	}
	payload, _ := jsonx.Marshal(message.Body(device.Token))
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		credentials.endpoints.fcm+"/v1/projects/"+credentials.projectID+"/messages:send", bytes.NewReader(payload))
	if err != nil {
		return &SendError{Kind: Failed, Reason: "FCM request: " + err.Error()}
	}
	request.Header.Set("authorization", "Bearer "+token)
	request.Header.Set("content-type", "application/json")
	response, err := f.client.Do(request)
	if err != nil {
		return busy("FCM did not answer")
	}
	defer response.Body.Close()
	status := response.StatusCode
	if status == http.StatusOK {
		return nil
	}
	if status == http.StatusUnauthorized {
		credentials.expired(token)
	}
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return fcmRefusal(status, body)
}
