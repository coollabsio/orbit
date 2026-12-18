// Package push turns notifications on for this device, with no Expo push service, as the Expo app does
// (apps/mobile/src/push.ts): on iOS the app gives its APNs token to the push relay, which holds the APNs key, and
// the Orbit server gets only the relay's opaque device; on Android the server sends straight to Firebase Cloud
// Messaging with the FCM token.
//
// The device side is MyGo's plugins/push, compiled in only with the build tag `orbit_push` (native_on.go). Without
// it, or in a browser, Supported is false and Enable returns ErrUnsupported: the Notifications screen says so, and
// nothing calls APNs or Firebase. A build with the tag also needs the Push Notifications capability in the iOS
// profile, and the Firebase values below on Android; without them Enable fails with an error, and never crashes.
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/coollabsio/orbit/apps/mygo/internal/api"
)

// RelayURL is the push relay of the store app. A custom build sets its own with
// -ldflags "-X github.com/coollabsio/orbit/apps/mygo/internal/push.RelayURL=…".
var RelayURL = "https://push.orbit.so"

// The app's Firebase project, for Android (google-services.json). Set them with -ldflags -X as RelayURL.
var (
	FirebaseProjectID string
	FirebaseAppID     string
	FirebaseAPIKey    string
	FirebaseSenderID  string
)

var (
	ErrUnsupported   = errors.New("Push notifications need the iOS or Android app built with push turned on.")
	ErrDenied        = errors.New("Notifications are turned off for Orbit. Turn them on in the system settings.")
	ErrNoFirebase    = errors.New("This Android build has no Firebase project, so it cannot get push notifications.")
	ErrNotConfigured = errors.New("This Orbit server has no push service set up. An admin can set it up on the web.")
)

// device is what the device side gives: its OS and a token, or an error.
type device interface {
	supported() bool
	os() string
	token(ctx context.Context) (string, error)
	label() string
}

var native device = unsupported{}

type unsupported struct{}

func (unsupported) supported() bool                       { return false }
func (unsupported) os() string                            { return "" }
func (unsupported) token(context.Context) (string, error) { return "", ErrUnsupported }
func (unsupported) label() string                         { return "" }

// Supported reports whether this build can get push notifications at all.
func Supported() bool { return native.supported() }

// Enable asks the system for permission, gets this device's token and registers it with the Orbit server.
// sandbox is whether the build is signed for APNs development (`mygo dev`).
func Enable(ctx context.Context, c *api.Client, sandbox bool) (api.PushDevice, error) {
	return enable(ctx, c, native, RelayURL, sandbox)
}

func enable(ctx context.Context, c *api.Client, d device, relay string, sandbox bool) (api.PushDevice, error) {
	if !d.supported() {
		return api.PushDevice{}, ErrUnsupported
	}
	token, err := d.token(ctx)
	if err != nil {
		return api.PushDevice{}, err
	}
	var dev api.PushDevice
	switch d.os() {
	case "android":
		dev, err = c.RegisterFCM(ctx, token, d.label())
	case "ios":
		env := "production"
		if sandbox {
			env = "sandbox"
		}
		var rd api.RelayDevice
		if rd, err = RegisterWithRelay(ctx, relay, token, env); err != nil {
			return api.PushDevice{}, err
		}
		dev, err = c.RegisterAPNs(ctx, rd, d.label())
	default:
		return api.PushDevice{}, ErrUnsupported
	}
	if api.PushNotConfigured(err) {
		return api.PushDevice{}, ErrNotConfigured
	}
	return dev, err
}

// RelayError is a refusal of the push relay, or a failure to reach it.
type RelayError struct{ Code string }

func (e *RelayError) Error() string {
	switch e.Code {
	case "bad_request":
		return "The push relay refused this device."
	case "rate_limited":
		return "The push relay is busy. Try again in a minute."
	case "bad_response":
		return "The push relay sent an answer the app does not understand."
	}
	return "The push relay could not be reached."
}

var deviceKey = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// RegisterWithRelay trades an APNs token for the relay's device (`POST <relay>/push/v1/devices`).
func RegisterWithRelay(ctx context.Context, relay, token, environment string) (api.RelayDevice, error) {
	body, _ := json.Marshal(map[string]string{"token": token, "environment": environment})
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(relay, "/")+"/push/v1/devices", bytes.NewReader(body))
	if err != nil {
		return api.RelayDevice{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return api.RelayDevice{}, &RelayError{Code: "unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		switch {
		case e.Error == "bad_request" || e.Error == "rate_limited":
			return api.RelayDevice{}, &RelayError{Code: e.Error}
		case resp.StatusCode == http.StatusTooManyRequests:
			return api.RelayDevice{}, &RelayError{Code: "rate_limited"}
		case resp.StatusCode >= 400 && resp.StatusCode < 500:
			return api.RelayDevice{}, &RelayError{Code: "bad_request"}
		}
		return api.RelayDevice{}, &RelayError{Code: "unreachable"}
	}
	var d api.RelayDevice
	if json.Unmarshal(data, &d) != nil || d.Device == "" || !deviceKey.MatchString(d.DeviceKey) {
		return api.RelayDevice{}, &RelayError{Code: "bad_response"}
	}
	return d, nil
}

// Route is the app screen for the web path a tapped push carries (`url`), as the Expo app's pushRoute, for the
// screens this app has; "" for a path it has no screen for.
func Route(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	var parts []string
	for _, p := range strings.Split(u.Path, "/") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return "/home"
	}
	at := func(i int) string {
		if i < len(parts) {
			return parts[i]
		}
		return ""
	}
	switch parts[0] {
	case "chat":
		if id := at(1); id != "" && id != "unreads" && id != "threads" && id != "browse" {
			return "/chat/" + id
		}
		return "/chat"
	case "tasks":
		if id := at(1); id != "" && id != "pulls" && id != "projects" {
			return "/tasks/" + id
		}
		return "/tasks"
	case "views":
		if id := at(2); id != "" {
			return "/tasks/" + id
		}
		return "/tasks"
	case "docs":
		if id := at(1); id != "" && id != "import" && id != "trash" {
			return "/docs/" + id
		}
		return "/docs"
	case "activity", "inbox":
		return "/activity"
	case "profile", "settings":
		if at(1) == "notifications" {
			return "/settings/notifications"
		}
		if at(1) == "sessions" {
			return "/settings/sessions"
		}
		return "/settings"
	}
	return ""
}

// OpenedURL reads the `url` of a tapped push's data.
func OpenedURL(data []byte) string {
	var in map[string]any
	if json.Unmarshal(data, &in) != nil {
		return ""
	}
	if u, ok := in["url"].(string); ok {
		return u
	}
	if d, ok := in["data"].(map[string]any); ok {
		if u, ok := d["url"].(string); ok {
			return u
		}
	}
	return ""
}

// Watch calls open with the app route of each tapped push, when the build has push; otherwise it does nothing.
func Watch(open func(route string)) { watch(open) }
