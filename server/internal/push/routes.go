package push

// routes.go: push subscriptions and notification preferences of the signed-in user.

import (
	"net/http"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

type routes struct {
	auth    *session.Authenticator
	service *Service
}

// Register adds the push and notification-preference routes.
func Register(r *httpx.Router, auth *session.Authenticator, service *Service) {
	h := &routes{auth: auth, service: service}
	r.Handle("GET /api/v1/push/key", h.getPushKey)
	r.Handle("GET /api/v1/push/subscriptions", h.listPushSubscriptions)
	r.Handle("POST /api/v1/push/subscriptions", h.createPushSubscription)
	r.Handle("DELETE /api/v1/push/subscriptions/{id}", h.deletePushSubscription)
	r.Handle("GET /api/v1/push/apns", h.listApnsDevices)
	r.Handle("POST /api/v1/push/apns", h.createApnsDevice)
	r.Handle("DELETE /api/v1/push/apns/{id}", h.deleteApnsDevice)
	r.Handle("GET /api/v1/push/fcm", h.listFcmDevices)
	r.Handle("POST /api/v1/push/fcm", h.createFcmDevice)
	r.Handle("DELETE /api/v1/push/fcm/{id}", h.deleteFcmDevice)
	r.Handle("POST /api/v1/push/voip", h.createVoipDevice)
	r.Handle("DELETE /api/v1/push/voip/{id}", h.deleteVoipDevice)
	r.Handle("POST /api/v1/push/test", h.sendTestPush)
	r.Handle("GET /api/v1/notification-preferences", h.getNotificationPreferences)
	r.Handle("PUT /api/v1/notification-preferences", h.putNotificationPreferences)
}

// session authenticates the request. Every problem names the route template as its instance, which differs from
// the path only for the routes with an {id}.
func (h *routes) session(c *httpx.Ctx, instance string) (*session.Session, error) {
	s, err := h.auth.Require(c)
	if err != nil {
		return nil, withInstance(err, instance)
	}
	return s, nil
}

func withInstance(err error, instance string) error {
	if problem, ok := err.(*httpx.Error); ok && instance != "" {
		return problem.WithInstance(instance)
	}
	return err
}

func internal(err error, instance string) error { return withInstance(httpx.Internal(err), instance) }

// label is what the list of devices shows: trimmed, at most 120 characters.
func label(text string) string {
	text = strings.TrimSpace(text)
	count := 0
	for i := range text {
		if count == 120 {
			return text[:i]
		}
		count++
	}
	return text
}

type pushKey struct {
	// The applicationServerKey a browser subscribes with.
	PublicKey string `json:"public_key"`
}

func (h *routes) getPushKey(c *httpx.Ctx) error {
	if _, err := h.session(c, ""); err != nil {
		return err
	}
	publicKey, err := h.service.PublicKey(c.Context())
	if err != nil {
		return internal(err, "")
	}
	return c.OK(pushKey{PublicKey: publicKey})
}

func (h *routes) listPushSubscriptions(c *httpx.Ctx) error {
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	records, err := h.service.Subscriptions(c.Context(), s.User.ID)
	if err != nil {
		return internal(err, "")
	}
	return c.OK(records)
}

type pushSubscriptionBody struct {
	// The URL of the browser's PushSubscription.
	Endpoint string `json:"endpoint"`
	// Its p256dh key, base64url.
	P256dh string `json:"p256dh"`
	// Its auth secret, base64url.
	Auth string `json:"auth"`
	// What the list of devices shows, e.g. "Firefox on Linux".
	Label string `json:"label"`
}

func (h *routes) createPushSubscription(c *httpx.Ctx) error {
	var body pushSubscriptionBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	name := label(body.Label)
	key, keyOK := Decode(body.P256dh)
	auth, authOK := Decode(body.Auth)
	keysFit := keyOK && len(key) == 65 && authOK && len(auth) == 16
	if len(body.Endpoint) > 2048 || !AllowedEndpoint(body.Endpoint) || !keysFit {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_subscription", "Invalid subscription",
			"The subscription is not from the push service of a supported browser.")
	}
	record, err := h.service.Subscribe(c.Context(), s.User.ID, s.ID, body.Endpoint, body.P256dh, body.Auth, name,
		timestamp.Now())
	if err != nil {
		return internal(err, "")
	}
	return c.OK(record)
}

func (h *routes) deletePushSubscription(c *httpx.Ctx) error {
	const instance = "/api/v1/push/subscriptions/{id}"
	s, err := h.session(c, instance)
	if err != nil {
		return err
	}
	if err := h.service.Unsubscribe(c.Context(), s.User.ID, c.Path("id")); err != nil {
		return internal(err, instance)
	}
	return c.NoContent()
}

func (h *routes) listApnsDevices(c *httpx.Ctx) error {
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	records, err := h.service.ApnsDevices(c.Context(), s.User.ID)
	if err != nil {
		return internal(err, "")
	}
	return c.OK(records)
}

type apnsDeviceBody struct {
	// The sealed device blob that the push relay gave the app, base64url.
	Device string `json:"device"`
	// The relay's key of the device: 64 hex characters, the same for each registration of one phone.
	DeviceKey string `json:"device_key"`
	// What the list of devices shows, e.g. "iPhone · iOS 26.1".
	Label string `json:"label"`
}

func notConfigured(detail string) error {
	return httpx.NewError(http.StatusServiceUnavailable, "push_not_configured", "Push not configured", detail)
}

func invalidToken(detail string) error {
	return httpx.NewError(http.StatusUnprocessableEntity, "invalid_token", "Invalid device token", detail)
}

func (h *routes) createApnsDevice(c *httpx.Ctx) error {
	var body apnsDeviceBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	if !h.service.ApnsEnabled() {
		return notConfigured("This server has no push relay (ORBIT_PUSH_RELAY_URL=off), so it cannot send notifications to iPhones.")
	}
	deviceKey, ok := ParseApnsDeviceKey(body.DeviceKey)
	if !ok || !ValidApnsDevice(body.Device) {
		return invalidToken("The device is not one that the push relay registered.")
	}
	record, err := h.service.RegisterApns(c.Context(), s.User.ID, s.ID, deviceKey, body.Device, label(body.Label),
		timestamp.Now())
	if err != nil {
		return internal(err, "")
	}
	return c.OK(record)
}

func (h *routes) deleteApnsDevice(c *httpx.Ctx) error {
	const instance = "/api/v1/push/apns/{id}"
	s, err := h.session(c, instance)
	if err != nil {
		return err
	}
	if err := h.service.UnregisterApns(c.Context(), s.User.ID, c.Path("id")); err != nil {
		return internal(err, instance)
	}
	return c.NoContent()
}

func (h *routes) listFcmDevices(c *httpx.Ctx) error {
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	records, err := h.service.FcmDevices(c.Context(), s.User.ID)
	if err != nil {
		return internal(err, "")
	}
	return c.OK(records)
}

type fcmDeviceBody struct {
	// The FCM registration token of the app.
	Token string `json:"token"`
	// What the list of devices shows, e.g. "Pixel 9 · Android 16".
	Label string `json:"label"`
	// The app rings for calls with the system call screen. Absent: as stored (a new phone: no).
	Rings *bool `json:"rings"`
}

func (h *routes) createFcmDevice(c *httpx.Ctx) error {
	var body fcmDeviceBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	if !h.service.FcmEnabled() {
		return notConfigured("This server has no FCM service account, so it cannot send notifications to Android phones.")
	}
	token, ok := ParseFcmToken(body.Token)
	if !ok {
		return invalidToken("The device token is not an FCM registration token.")
	}
	record, err := h.service.RegisterFcm(c.Context(), s.User.ID, s.ID, token, label(body.Label), body.Rings,
		timestamp.Now())
	if err != nil {
		return internal(err, "")
	}
	return c.OK(record)
}

func (h *routes) deleteFcmDevice(c *httpx.Ctx) error {
	const instance = "/api/v1/push/fcm/{id}"
	s, err := h.session(c, instance)
	if err != nil {
		return err
	}
	if err := h.service.UnregisterFcm(c.Context(), s.User.ID, c.Path("id")); err != nil {
		return internal(err, instance)
	}
	return c.NoContent()
}

// createVoipDevice registers the relay blob of this iPhone's VoIP token: calls ring it through CallKit. It needs no
// notification permission.
func (h *routes) createVoipDevice(c *httpx.Ctx) error {
	var body apnsDeviceBody
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	if !h.service.ApnsEnabled() {
		return notConfigured("This server has no push relay (ORBIT_PUSH_RELAY_URL=off), so calls cannot ring iPhones.")
	}
	deviceKey, ok := ParseApnsDeviceKey(body.DeviceKey)
	if !ok || !ValidApnsDevice(body.Device) {
		return invalidToken("The device is not one that the push relay registered.")
	}
	record, err := h.service.RegisterVoip(c.Context(), s.User.ID, s.ID, deviceKey, body.Device, label(body.Label),
		timestamp.Now())
	if err != nil {
		return internal(err, "")
	}
	return c.OK(record)
}

func (h *routes) deleteVoipDevice(c *httpx.Ctx) error {
	const instance = "/api/v1/push/voip/{id}"
	s, err := h.session(c, instance)
	if err != nil {
		return err
	}
	if err := h.service.UnregisterVoip(c.Context(), s.User.ID, c.Path("id")); err != nil {
		return internal(err, instance)
	}
	return c.NoContent()
}

type testPushResult struct {
	// How many of the user's browsers and phones took the push.
	Sent int `json:"sent"`
}

func (h *routes) sendTestPush(c *httpx.Ctx) error {
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	notice := Notice{
		Title: "Orbit",
		Body:  "Push notifications work on this device.",
		URL:   "/profile/notifications",
		Tag:   "test",
		Sound: "message",
	}
	sent, err := h.service.Push(c.Context(), s.User.ID, notice)
	if err != nil {
		return internal(err, "")
	}
	return c.OK(testPushResult{Sent: sent})
}

func (h *routes) getNotificationPreferences(c *httpx.Ctx) error {
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	prefs, err := h.service.Prefs(c.Context(), s.User.ID)
	if err != nil {
		return internal(err, "")
	}
	return c.OK(prefs)
}

func (h *routes) putNotificationPreferences(c *httpx.Ctx) error {
	var body NotificationPrefsInput
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.session(c, "")
	if err != nil {
		return err
	}
	stored, err := h.service.Prefs(c.Context(), s.User.ID)
	if err != nil {
		return internal(err, "")
	}
	prefs := body.AppliedTo(stored)
	if err := h.service.SetPrefs(c.Context(), s.User.ID, prefs, timestamp.Now()); err != nil {
		return internal(err, "")
	}
	return c.OK(prefs)
}
