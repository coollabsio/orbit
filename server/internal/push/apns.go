package push

// apns.go: native iOS pushes. The phone registers its alert token and its VoIP token with the push relay, which
// holds the APNs key, and gives this server a sealed device blob of each; the server sends each notice or ring with
// the blob to the relay (relay.go).

import (
	"context"
	"strings"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// ApnsDevice is a phone the user gets pushes on.
type ApnsDevice struct {
	ID id.ID
	// The relay's sealed blob of the APNs token; only the relay opens it.
	Device string
}

// ApnsMessage is what goes to every phone of a notice, or of a ring. The relay makes the APNs payload of it.
type ApnsMessage struct {
	Title string `json:"title,omitempty"`
	Body  string `json:"body,omitempty"`
	// Notices with the same thread id replace each other on the phone and group in one thread.
	ThreadID string `json:"thread_id,omitempty"`
	URL      string `json:"url,omitempty"`
	// The recipient: a phone with several accounts opens the one it is for.
	UserID string `json:"user_id,omitempty"`
	// A ring of a DM call or its end: the relay sends it as a VoIP push (CallKit) to the phone's VoIP token, in place
	// of an alert.
	Call *CallPush `json:"call,omitempty"`
	// When APNs drops the call push for a phone it cannot reach (seconds since the epoch).
	ExpiresAt int64 `json:"expires_at,omitempty"`
}

// ApnsSender sends one push to one phone.
type ApnsSender interface {
	Send(ctx context.Context, device ApnsDevice, message ApnsMessage) error
}

func apnsMessage(notice Notice, userID id.ID) ApnsMessage {
	return ApnsMessage{Title: notice.Title, Body: notice.Body, ThreadID: notice.Tag, URL: notice.URL,
		UserID: userID.String()}
}

// ParseApnsDeviceKey is the relay's device key as it is stored (64 lowercase hex characters); ok is false when it
// is no device key.
func ParseApnsDeviceKey(key string) (string, bool) {
	if len(key) != 64 {
		return "", false
	}
	for i := 0; i < len(key); i++ {
		if c := key[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
			return "", false
		}
	}
	return strings.ToLower(key), true
}

// ValidApnsDevice is whether device can be a relay blob: 1 to 2048 base64url characters. The server never opens it.
func ValidApnsDevice(device string) bool {
	if len(device) == 0 || len(device) > 2048 {
		return false
	}
	for i := 0; i < len(device); i++ {
		if c := device[i]; !('0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
