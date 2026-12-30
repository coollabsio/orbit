// Package push sends notifications that reach a user who is not looking at the
// event, as a signal to the tabs where they are active now, or else a Web Push message to every browser they
// subscribed with (and an APNs or FCM push to their phones).
//
// Chat messages are notified when they are sent (Service.ChatMessage). Inbox notifications (task assigned,
// mentions) are picked up from the notifications table by Service.RunInboxService, so their writers do not know
// about push.
//
// A push is best effort: a busy push service gets it a second time, and a restart loses the ones that wait. A
// notification is worth little minutes later, and the unread counts and the Inbox show what was missed, so
// pushes are not kept in the job queue.
package push

import (
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/jsonx"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// pushHosts are the hosts of the push services of the browser vendors. A subscription names the URL the server
// sends to, so it must not be able to name any other host. A host that starts with a dot allows its subdomains;
// the others must match exactly.
var pushHosts = [...]string{
	"fcm.googleapis.com",
	// Chrome Beta, Dev and Canary (every channel but Stable).
	"jmt17.google.com",
	"updates.push.services.mozilla.com",
	".push.services.mozilla.com",
	// Mozilla's stage and dev push services.
	"updates-autopush.stage.mozaws.net",
	"updates-autopush.dev.mozaws.net",
	".notify.windows.com",
	".push.apple.com",
}

const (
	// How long a push service keeps a message for a browser that is not reachable.
	ttlSeconds  = 24 * 60 * 60
	sendTimeout = 10 * time.Second
	titleChars  = 120
	bodyChars   = 180
	// MaxSubscriptions is how many browsers one user gets pushes on, and phones. The oldest go when another
	// subscribes.
	MaxSubscriptions = 20
	// Pushes to a subscription that may fail in a row before it is removed.
	maxFailures = 5
	// The members of a conversation who are notified of a message at the same time.
	concurrentMembers = 8
	// The channel tokens of one message that are looked up; the others show as #channel.
	channelLookups = 10
	inboxBatch     = 100
)

// inboxInterval is the pause between inbox passes (a variable for tests).
var inboxInterval = 2 * time.Second

// retryAfter is how long a push waits before it goes again to a push service that was busy (a variable for
// tests).
var retryAfter = time.Second

// Kind is an event a user can turn off; its value is the name of its column in notification_prefs.
type Kind string

const (
	DirectMessages  Kind = "direct_messages"
	ChatMentions    Kind = "chat_mentions"
	ThreadReplies   Kind = "thread_replies"
	ChannelMessages Kind = "channel_messages"
	TaskAssigned    Kind = "task_assigned"
	Mentions        Kind = "mentions"
	// Github is the pull request notices: review requested, a review on your pull request, your pull request
	// merged.
	Github Kind = "github"
	// Calls is the rings of DM and group DM calls on phones and browsers (Orbit's own tabs ring anyway).
	Calls Kind = "calls"
)

// sound is the sound an open tab plays: mention for what is addressed to the user.
func (k Kind) sound() string {
	if k == ThreadReplies || k == ChannelMessages {
		return "message"
	}
	return "mention"
}

// Notice is what a notification shows. The service worker and an open tab take the same shape.
type Notice struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	// The page a click opens, as a path of the web app.
	URL string `json:"url"`
	// Notifications with the same tag replace each other.
	Tag   string `json:"tag"`
	Sound string `json:"sound"`
	// The picture of who caused it, as a path of the app; nil when they have none (the app's icon shows then).
	Icon *string `json:"icon"`
}

// clamped is the notice with a title and a body short enough for a push message: a task or page title can be of
// any length.
func (n Notice) clamped() Notice {
	n.Title, n.Body = short(n.Title, titleChars), short(n.Body, bodyChars)
	return n
}

// short is text in at most chars characters; a longer one is cut and ends with "…".
func short(text string, chars int) string {
	if utf8.RuneCountInString(text) <= chars {
		return text
	}
	var b strings.Builder
	taken := 0
	for _, r := range text {
		if taken == chars-1 {
			break
		}
		b.WriteRune(r)
		taken++
	}
	b.WriteString("…")
	return b.String()
}

// Subscription is a browser's push subscription as the sender needs it.
type Subscription struct {
	ID       id.ID
	Endpoint string
	P256dh   string
	Auth     string
}

// PushSubscriptionRecord is a browser the user gets pushes on.
type PushSubscriptionRecord struct {
	ID id.ID `json:"id"`
	// The URL of the browser's PushSubscription; a browser finds its own row by it.
	Endpoint  string           `json:"endpoint"`
	Label     string           `json:"label"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// ApnsDeviceRecord is a phone the user gets pushes on through APNs.
type ApnsDeviceRecord struct {
	ID        id.ID            `json:"id"`
	Label     string           `json:"label"`
	CreatedAt timestamp.Millis `json:"created_at"`
}

// NotificationPrefs is which events notify the user. They are all on until the user turns one off.
type NotificationPrefs struct {
	DirectMessages bool `json:"direct_messages"`
	ChatMentions   bool `json:"chat_mentions"`
	ThreadReplies  bool `json:"thread_replies"`
	// Every message of a channel whose notify level is "all".
	ChannelMessages bool `json:"channel_messages"`
	TaskAssigned    bool `json:"task_assigned"`
	// Mentions in task comments, pages and page comments.
	Mentions bool `json:"mentions"`
	// GitHub pull request notices.
	Github bool `json:"github"`
	// Calls ring the browsers and phones (Orbit's own tabs ring anyway).
	Calls bool `json:"calls"`
}

// NotificationPrefsInput is a change of NotificationPrefs. github and calls are newer than some apps: an app that
// does not send one keeps the stored value.
type NotificationPrefsInput struct {
	DirectMessages  bool  `json:"direct_messages"`
	ChatMentions    bool  `json:"chat_mentions"`
	ThreadReplies   bool  `json:"thread_replies"`
	ChannelMessages bool  `json:"channel_messages"`
	TaskAssigned    bool  `json:"task_assigned"`
	Mentions        bool  `json:"mentions"`
	Github          *bool `json:"github"`
	Calls           *bool `json:"calls"`
}

// AppliedTo is the preferences this change makes of the stored ones.
func (in NotificationPrefsInput) AppliedTo(stored NotificationPrefs) NotificationPrefs {
	prefs := NotificationPrefs{
		DirectMessages: in.DirectMessages, ChatMentions: in.ChatMentions, ThreadReplies: in.ThreadReplies,
		ChannelMessages: in.ChannelMessages, TaskAssigned: in.TaskAssigned, Mentions: in.Mentions,
		Github: stored.Github, Calls: stored.Calls,
	}
	if in.Github != nil {
		prefs.Github = *in.Github
	}
	if in.Calls != nil {
		prefs.Calls = *in.Calls
	}
	return prefs
}

// SendKind is what a failed send means.
type SendKind int

const (
	// Gone: the browser unsubscribed, or the phone token is dead: the row can go.
	Gone SendKind = iota
	// Failed: the push service refused the push: the same push would be refused again.
	Failed
	// Busy: the push service is busy or did not answer: the push can go again in a moment.
	Busy
)

// SendError is a failed push: its kind and the reason.
type SendError struct {
	Kind   SendKind
	Reason string
}

func (e *SendError) Error() string {
	if e.Kind == Gone {
		return "gone"
	}
	return e.Reason
}

func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func gone() *SendError                { return &SendError{Kind: Gone} }
func busy(reason string) *SendError   { return &SendError{Kind: Busy, Reason: reason} }
func failed(reason string) *SendError { return &SendError{Kind: Failed, Reason: reason} }

// sendKind is the kind of a sender's error; an error that is no *SendError counts as Failed.
func sendKind(err error) (SendKind, string) {
	var sendError *SendError
	if errors.As(err, &sendError) {
		return sendError.Kind, sendError.Reason
	}
	return Failed, err.Error()
}

// Vapid is the server's identity towards the push services.
type Vapid struct {
	Key     *ecdsa.PrivateKey
	Subject string
}

// Sender sends one Web Push message.
type Sender interface {
	Send(ctx context.Context, vapid Vapid, subscription Subscription, payload []byte, delivery Delivery) error
}

// Delivery is how long the push service keeps a push for a browser it cannot reach, and whether it wakes the device
// at once.
type Delivery struct {
	TTLSeconds int
	Urgent     bool
}

// noticeDelivery is the delivery of a notification: kept a day.
var noticeDelivery = Delivery{TTLSeconds: ttlSeconds}

// AllowedEndpoint is whether a subscription's endpoint is at a push service of a browser vendor.
func AllowedEndpoint(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Opaque != "" {
		return false
	}
	// The url crate drops the default port, so :443 counts as no port.
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n != 443 {
			return false
		}
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, allowed := range pushHosts {
		if strings.HasPrefix(allowed, ".") {
			if strings.HasSuffix(host, allowed) {
				return true
			}
		} else if host == allowed {
			return true
		}
	}
	return false
}

// WebPushSender sends through the push services over HTTPS.
type WebPushSender struct {
	client *http.Client
	// allowed checks the endpoint before each send: AllowedEndpoint, or a local test server in tests.
	allowed func(string) bool
}

// NewWebPushSender is the sender. Its client does not follow redirects: only the endpoint itself was checked,
// and a redirect could name any other host.
func NewWebPushSender() *WebPushSender {
	return &WebPushSender{client: &http.Client{CheckRedirect: noRedirects}, allowed: AllowedEndpoint}
}

func (w *WebPushSender) Send(ctx context.Context, vapid Vapid, subscription Subscription, payload []byte,
	delivery Delivery) error {
	if !w.allowed(subscription.Endpoint) {
		return gone()
	}
	endpoint, err := url.Parse(subscription.Endpoint)
	if err != nil {
		return gone()
	}
	uaPublic, ok1 := Decode(subscription.P256dh)
	auth, ok2 := Decode(subscription.Auth)
	if !ok1 || !ok2 {
		return gone()
	}
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return busy("random salt: " + err.Error())
	}
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return busy("sender key: " + err.Error())
	}
	body, ok := Encrypt(uaPublic, auth, payload, sender, salt)
	if !ok {
		return gone()
	}
	expires := timestamp.Now().Int64()/1000 + 12*60*60
	audience := endpoint.Scheme + "://" + strings.ToLower(endpoint.Host)
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), strings.NewReader(string(body)))
	if err != nil {
		return gone()
	}
	request.Header.Set("TTL", strconv.Itoa(delivery.TTLSeconds))
	if delivery.Urgent {
		request.Header.Set("Urgency", "high")
	}
	request.Header.Set("Content-Encoding", "aes128gcm")
	request.Header.Set("Content-Type", "application/octet-stream")
	request.Header.Set("Authorization", VapidAuthorization(vapid.Key, audience, vapid.Subject, expires))
	response, err := w.client.Do(request)
	if err != nil {
		return busy("the push service did not answer")
	}
	response.Body.Close()
	switch status := response.StatusCode; {
	case status >= 200 && status <= 299:
		return nil
	case status == 404 || status == 410:
		return gone()
	case status == 429 || status >= 500 && status <= 599:
		return busy(fmt.Sprintf("push service status %d", status))
	default:
		return failed(fmt.Sprintf("push service status %d", status))
	}
}

// Service is PushService: one for each open database.
type Service struct {
	database *db.Database
	hub      *live.Hub
	sender   Sender

	keyMu sync.Mutex
	key   *ecdsa.PrivateKey

	mu      sync.Mutex
	subject string
	// Set when the server uses a push relay (or a test set a fake one); the first one set stays.
	apns ApnsSender
	// Set when the server has an FCM service account (or a test set a fake one); the first one set stays.
	fcm FcmSender
	// Set when the server has an app key: Android rings can be declined without a session.
	decline *callDecline
}

var services sync.Map // *db.Database → *Service

// Of is the push service of this database (one for each open database; made on first use).
func Of(database *db.Database) *Service {
	return with(database, func() Sender { return NewWebPushSender() })
}

// WithSender is Of with another sender if the database has no push service yet (tests).
func WithSender(database *db.Database, sender Sender) *Service {
	return with(database, func() Sender { return sender })
}

func with(database *db.Database, sender func() Sender) *Service {
	if s, ok := services.Load(database); ok {
		return s.(*Service)
	}
	actual, _ := services.LoadOrStore(database, &Service{database: database, hub: live.Of(database), sender: sender()})
	return actual.(*Service)
}

// SetOrigin sets the contact the push services get: the public origin of an HTTPS installation.
func (s *Service) SetOrigin(origin string) {
	if !strings.HasPrefix(origin, "https://") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subject == "" {
		s.subject = origin
	}
}

// SetApnsSender sends native iOS pushes through this sender from now on; the first one set stays.
func (s *Service) SetApnsSender(sender ApnsSender) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.apns == nil {
		s.apns = sender
	}
}

// SetFcmSender sends native Android pushes through this sender from now on; the first one set stays.
func (s *Service) SetFcmSender(sender FcmSender) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fcm == nil {
		s.fcm = sender
	}
}

func (s *Service) apnsSender() ApnsSender {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.apns
}

func (s *Service) fcmSender() FcmSender {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fcm
}

// ApnsEnabled is whether this server can push to iPhones.
func (s *Service) ApnsEnabled() bool { return s.apnsSender() != nil }

// FcmEnabled is whether this server can push to Android phones.
func (s *Service) FcmEnabled() bool { return s.fcmSender() != nil }

// vapid is the server's key, made and stored on first use. The key is the raw 32-byte P-256 scalar, as the
// p256 crate writes it, so both servers read each other's key.
func (s *Service) vapid(ctx context.Context) (Vapid, error) {
	key, err := s.vapidKey(ctx)
	if err != nil {
		return Vapid{}, err
	}
	s.mu.Lock()
	subject := s.subject
	s.mu.Unlock()
	if subject == "" {
		subject = "mailto:orbit@localhost.invalid"
	}
	return Vapid{Key: key, Subject: subject}, nil
}

func (s *Service) vapidKey(ctx context.Context) (*ecdsa.PrivateKey, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.key != nil {
		return s.key, nil
	}
	fresh, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	freshBytes, err := fresh.Bytes()
	if err != nil {
		return nil, err
	}
	pool := s.database.Pool()
	if _, err := pool.ExecContext(ctx, "INSERT INTO push_keys (id, private_key, created_at) VALUES (1, $1, $2) "+
		"ON CONFLICT DO NOTHING", freshBytes, timestamp.Now()); err != nil {
		return nil, err
	}
	var stored []byte
	if err := pool.QueryRowContext(ctx, "SELECT private_key FROM push_keys WHERE id = 1").Scan(&stored); err != nil {
		return nil, err
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), stored)
	if err != nil {
		return nil, fmt.Errorf("push key: %w", err)
	}
	s.key = key
	return key, nil
}

// PublicKey is the key a browser subscribes with (applicationServerKey).
func (s *Service) PublicKey(ctx context.Context) (string, error) {
	vapid, err := s.vapid(ctx)
	if err != nil {
		return "", err
	}
	return PublicKey(vapid.Key), nil
}

func (s *Service) Subscriptions(ctx context.Context, userID id.ID) ([]PushSubscriptionRecord, error) {
	rows, err := s.database.Pool().QueryContext(ctx,
		"SELECT id, endpoint, label, created_at FROM push_subscriptions WHERE user_id = $1 ORDER BY id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []PushSubscriptionRecord{}
	for rows.Next() {
		var r PushSubscriptionRecord
		if err := rows.Scan(&r.ID, &r.Endpoint, &r.Label, &r.CreatedAt); err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// Subscribe stores a browser's subscription for the user and the session. A browser has one endpoint: its row
// moves to whoever subscribes with it last. A user keeps the newest MaxSubscriptions only. Callers check the
// endpoint and the keys first.
func (s *Service) Subscribe(ctx context.Context, userID, sessionID id.ID, endpoint, p256dh, auth, label string,
	now timestamp.Millis) (PushSubscriptionRecord, error) {
	record := PushSubscriptionRecord{Endpoint: endpoint, Label: label}
	err := s.upsertNewest(ctx, "push_subscriptions", userID, &record.ID, &record.CreatedAt,
		"INSERT INTO push_subscriptions (id, user_id, session_id, endpoint, p256dh, auth, label, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT (endpoint) DO UPDATE SET "+
			"user_id = excluded.user_id, session_id = excluded.session_id, p256dh = excluded.p256dh, "+
			"auth = excluded.auth, label = excluded.label RETURNING id, created_at",
		id.New(), userID, sessionID, endpoint, p256dh, auth, label, now)
	return record, err
}

// upsertNewest runs an insert that returns id and created_at, then drops the user's oldest rows of table above
// MaxSubscriptions; never the one just written. Both run in one transaction.
func (s *Service) upsertNewest(ctx context.Context, table string, userID id.ID, rowID *id.ID,
	createdAt *timestamp.Millis, insert string, args ...any) error {
	tx, err := s.database.Transaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, insert, args...).Scan(rowID, createdAt); err != nil {
		return err
	}
	// The oldest ones above the limit go; never the one that subscribed now.
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE user_id = $1 AND id NOT IN ( "+
		"SELECT id FROM "+table+" WHERE user_id = $1 "+
		"ORDER BY id = $2 DESC, created_at DESC, id DESC LIMIT $3)", userID, *rowID, int64(MaxSubscriptions)); err != nil {
		return err
	}
	return tx.Commit()
}

// Unsubscribe removes one of the user's subscriptions; nothing happens when it is not theirs.
func (s *Service) Unsubscribe(ctx context.Context, userID id.ID, rowID string) error {
	_, err := s.database.Pool().ExecContext(ctx, "DELETE FROM push_subscriptions WHERE id = $1 AND user_id = $2",
		rowID, userID)
	return err
}

func (s *Service) ApnsDevices(ctx context.Context, userID id.ID) ([]ApnsDeviceRecord, error) {
	rows, err := s.database.Pool().QueryContext(ctx,
		"SELECT id, label, created_at FROM apns_devices WHERE user_id = $1 ORDER BY id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []ApnsDeviceRecord{}
	for rows.Next() {
		var r ApnsDeviceRecord
		if err := rows.Scan(&r.ID, &r.Label, &r.CreatedAt); err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// RegisterApns stores a phone's relay blob for the user and the session. deviceKey is the same for each
// registration of one phone, so its row moves to whoever registers it last. A user keeps the newest
// MaxSubscriptions phones only. Callers check both values first (ParseApnsDeviceKey, ValidApnsDevice).
func (s *Service) RegisterApns(ctx context.Context, userID, sessionID id.ID, deviceKey, device, label string,
	now timestamp.Millis) (ApnsDeviceRecord, error) {
	return s.registerPhone(ctx, "apns_devices", userID, sessionID, deviceKey, device, label, now)
}

// RegisterVoip is RegisterApns for the relay blob of the phone's VoIP token (calls ring through PushKit and
// CallKit).
func (s *Service) RegisterVoip(ctx context.Context, userID, sessionID id.ID, deviceKey, device, label string,
	now timestamp.Millis) (ApnsDeviceRecord, error) {
	return s.registerPhone(ctx, "apns_voip_devices", userID, sessionID, deviceKey, device, label, now)
}

// UnregisterVoip removes one of the user's VoIP tokens; nothing happens when it is not theirs.
func (s *Service) UnregisterVoip(ctx context.Context, userID id.ID, rowID string) error {
	_, err := s.database.Pool().ExecContext(ctx, "DELETE FROM apns_voip_devices WHERE id = $1 AND user_id = $2",
		rowID, userID)
	return err
}

// registerPhone stores a relay blob in table (apns_devices or apns_voip_devices).
func (s *Service) registerPhone(ctx context.Context, table string, userID, sessionID id.ID, deviceKey, device,
	label string, now timestamp.Millis) (ApnsDeviceRecord, error) {
	record := ApnsDeviceRecord{Label: label}
	err := s.upsertNewest(ctx, table, userID, &record.ID, &record.CreatedAt,
		"INSERT INTO "+table+" (id, user_id, session_id, device_key, device, label, created_at) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (device_key) DO UPDATE SET "+
			"user_id = excluded.user_id, session_id = excluded.session_id, "+
			"device = excluded.device, label = excluded.label RETURNING id, created_at",
		id.New(), userID, sessionID, deviceKey, device, label, now)
	return record, err
}

// UnregisterApns removes one of the user's phones; nothing happens when it is not theirs.
func (s *Service) UnregisterApns(ctx context.Context, userID id.ID, rowID string) error {
	_, err := s.database.Pool().ExecContext(ctx, "DELETE FROM apns_devices WHERE id = $1 AND user_id = $2",
		rowID, userID)
	return err
}

func (s *Service) FcmDevices(ctx context.Context, userID id.ID) ([]FcmDeviceRecord, error) {
	rows, err := s.database.Pool().QueryContext(ctx,
		"SELECT id, label, created_at FROM fcm_devices WHERE user_id = $1 ORDER BY id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []FcmDeviceRecord{}
	for rows.Next() {
		var r FcmDeviceRecord
		if err := rows.Scan(&r.ID, &r.Label, &r.CreatedAt); err != nil {
			return nil, err
		}
		records = append(records, r)
	}
	return records, rows.Err()
}

// RegisterFcm stores a phone's registration token for the user and the session. A phone has one token: its row
// moves to whoever registers it last. A user keeps the newest MaxSubscriptions phones only. Callers check the
// token first (ParseFcmToken).
// rings: the app rings for calls (nil keeps what is stored; a new phone does not ring).
func (s *Service) RegisterFcm(ctx context.Context, userID, sessionID id.ID, token, label string, rings *bool,
	now timestamp.Millis) (FcmDeviceRecord, error) {
	record := FcmDeviceRecord{Label: label}
	var ringsFlag *int64
	if rings != nil {
		value := flag(*rings)
		ringsFlag = &value
	}
	err := s.upsertNewest(ctx, "fcm_devices", userID, &record.ID, &record.CreatedAt,
		"INSERT INTO fcm_devices (id, user_id, session_id, token, label, created_at, rings) "+
			"VALUES ($1, $2, $3, $4, $5, $6, COALESCE(CAST($7 AS BIGINT), 0)) ON CONFLICT (token) DO UPDATE SET "+
			"user_id = excluded.user_id, session_id = excluded.session_id, label = excluded.label, "+
			"rings = COALESCE(CAST($7 AS BIGINT), fcm_devices.rings) "+
			"RETURNING id, created_at",
		id.New(), userID, sessionID, token, label, now, ringsFlag)
	return record, err
}

// UnregisterFcm removes one of the user's phones; nothing happens when it is not theirs.
func (s *Service) UnregisterFcm(ctx context.Context, userID id.ID, rowID string) error {
	_, err := s.database.Pool().ExecContext(ctx, "DELETE FROM fcm_devices WHERE id = $1 AND user_id = $2",
		rowID, userID)
	return err
}

func (s *Service) Prefs(ctx context.Context, userID id.ID) (NotificationPrefs, error) {
	var values [8]int64
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT direct_messages, chat_mentions, thread_replies, channel_messages, task_assigned, "+
			"mentions, github, calls FROM notification_prefs WHERE user_id = $1", userID).
		Scan(&values[0], &values[1], &values[2], &values[3], &values[4], &values[5], &values[6], &values[7])
	if errors.Is(err, sql.ErrNoRows) {
		for i := range values {
			values[i] = 1
		}
	} else if err != nil {
		return NotificationPrefs{}, err
	}
	return NotificationPrefs{
		DirectMessages: values[0] == 1, ChatMentions: values[1] == 1, ThreadReplies: values[2] == 1,
		ChannelMessages: values[3] == 1, TaskAssigned: values[4] == 1, Mentions: values[5] == 1,
		Github: values[6] == 1, Calls: values[7] == 1,
	}, nil
}

func (s *Service) SetPrefs(ctx context.Context, userID id.ID, prefs NotificationPrefs, now timestamp.Millis) error {
	_, err := s.database.Pool().ExecContext(ctx,
		"INSERT INTO notification_prefs (user_id, direct_messages, chat_mentions, thread_replies, "+
			"channel_messages, task_assigned, mentions, calls, updated_at, github) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) "+
			"ON CONFLICT (user_id) DO UPDATE SET direct_messages = excluded.direct_messages, "+
			"chat_mentions = excluded.chat_mentions, thread_replies = excluded.thread_replies, "+
			"channel_messages = excluded.channel_messages, task_assigned = excluded.task_assigned, "+
			"mentions = excluded.mentions, calls = excluded.calls, updated_at = excluded.updated_at, "+
			"github = excluded.github",
		userID, flag(prefs.DirectMessages), flag(prefs.ChatMentions), flag(prefs.ThreadReplies),
		flag(prefs.ChannelMessages), flag(prefs.TaskAssigned), flag(prefs.Mentions), flag(prefs.Calls), now,
		flag(prefs.Github))
	return err
}

func flag(on bool) int64 {
	if on {
		return 1
	}
	return 0
}

// wanted is whether the user wants to be notified of this kind of event now: it is on in their preferences and
// they did not set "do not disturb".
func (s *Service) wanted(ctx context.Context, userID id.ID, kind Kind) (bool, error) {
	var wanted int64
	var presence string
	err := s.database.Pool().QueryRowContext(ctx,
		"SELECT COALESCE(prefs."+string(kind)+", 1) AS wanted, COALESCE(status.presence, 'online') AS presence "+
			"FROM users LEFT JOIN notification_prefs AS prefs ON prefs.user_id = users.id "+
			"LEFT JOIN user_status AS status ON status.user_id = users.id "+
			"WHERE users.id = $1 AND users.suspended_at IS NULL", userID).Scan(&wanted, &presence)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return wanted == 1 && presence != "dnd", nil
}

// Notify notifies a user. The tabs they are at get a signal and show it themselves, and nothing is pushed.
// Without such a tab, every browser and phone they subscribed with gets a push.
func (s *Service) Notify(ctx context.Context, userID id.ID, kind Kind, notice Notice) error {
	wanted, err := s.wanted(ctx, userID, kind)
	if err != nil || !wanted {
		return err
	}
	notice = notice.clamped()
	// The tabs hold it: when the user leaves the tab before they see it, the other devices get it then (Held).
	if s.hub.SignalActiveAndHold(userID, "notify", notice) {
		return nil
	}
	// Nobody is at an open tab. The open tabs still show it and play the sound, and the other devices get the
	// push.
	s.hub.SignalUser(userID, false, "notify", notice)
	_, err = s.deliver(ctx, userID, notice, nil)
	return err
}

// Held pushes the notices a tab of the session showed after the user left it (each the event of a "notify"
// signal), unless the user set "do not disturb" meanwhile. The browsers of that session do not get them: the tab
// showed them there.
func (s *Service) Held(ctx context.Context, userID, sessionID id.ID, events []json.RawMessage) error {
	var presence string
	err := s.database.Pool().QueryRowContext(ctx, "SELECT COALESCE(status.presence, 'online') FROM users "+
		"LEFT JOIN user_status AS status ON status.user_id = users.id "+
		"WHERE users.id = $1 AND users.suspended_at IS NULL", userID).Scan(&presence)
	if errors.Is(err, sql.ErrNoRows) || err == nil && presence == "dnd" {
		return nil
	}
	if err != nil {
		return err
	}
	for _, event := range events {
		var notice Notice
		if err := json.Unmarshal(event, &notice); err != nil {
			continue
		}
		if _, err := s.deliver(ctx, userID, notice.clamped(), &sessionID); err != nil {
			return err
		}
	}
	return nil
}

// Push pushes to every browser and phone of the user whose session is still good; it returns how many took it.
// A subscription that the browser ended, or a phone token APNs or FCM no longer takes, is removed.
func (s *Service) Push(ctx context.Context, userID id.ID, notice Notice) (int, error) {
	return s.deliver(ctx, userID, notice.clamped(), nil)
}

// deliver is Push of a notice that was clamped. The browsers and the phones get it at the same time: a user has
// MaxSubscriptions of each at most. The browsers of exceptSession, if set, do not get it.
func (s *Service) deliver(ctx context.Context, userID id.ID, notice Notice, exceptSession *id.ID) (int, error) {
	var counts [3]int
	var errs [3]error
	var wg sync.WaitGroup
	wg.Go(func() { counts[0], errs[0] = s.deliverWeb(ctx, userID, notice, exceptSession) })
	wg.Go(func() { counts[1], errs[1] = s.deliverApns(ctx, userID, notice) })
	wg.Go(func() { counts[2], errs[2] = s.deliverFcm(ctx, userID, notice) })
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return 0, err
		}
	}
	return counts[0] + counts[1] + counts[2], nil
}

// liveDevices is the id and the columns of each row of table of the user whose session is still good.
// More arguments follow as $4 and on.
func (s *Service) liveDevices(ctx context.Context, query string, userID id.ID, scan func(*sql.Rows) error, more ...any) error {
	now := timestamp.Now()
	rows, err := s.database.Pool().QueryContext(ctx, query, append([]any{userID, now, now}, more...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// sendTwice sends, and once more after retryAfter when the push service was busy.
func sendTwice(ctx context.Context, send func() error) error {
	err := send()
	if err != nil {
		if kind, _ := sendKind(err); kind == Busy {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(retryAfter):
			}
			return send()
		}
	}
	return err
}

// sendAll runs one send for each of n devices at the same time and returns their results in order.
func sendAll(n int, send func(i int) error) []error {
	results := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { results[i] = send(i) })
	}
	wg.Wait()
	return results
}

func (s *Service) deliverApns(ctx context.Context, userID id.ID, notice Notice) (int, error) {
	phones, err := s.phones(ctx, "apns_devices", userID, nil)
	if err != nil {
		return 0, err
	}
	return s.sendToPhones(ctx, "apns_devices", phones, apnsMessage(notice, userID))
}

// phones is the user's phones in table (apns_devices or apns_voip_devices) whose session is still good; not the
// phone of exceptSession.
func (s *Service) phones(ctx context.Context, table string, userID id.ID, exceptSession *id.ID) ([]ApnsDevice, error) {
	if s.apnsSender() == nil {
		return nil, nil
	}
	var devices []ApnsDevice
	err := s.liveDevices(ctx, "SELECT devices.id, devices.device FROM "+table+" AS devices "+
		"JOIN sessions ON sessions.id = devices.session_id "+
		"WHERE devices.user_id = $1 AND sessions.revoked_at IS NULL "+
		"AND sessions.idle_expires_at > $2 AND sessions.absolute_expires_at > $3 "+
		"AND devices.session_id IS DISTINCT FROM $4", userID,
		func(rows *sql.Rows) error {
			var rowID, device string
			if err := rows.Scan(&rowID, &device); err != nil {
				return err
			}
			if deviceID, err := id.Parse(rowID); err == nil {
				devices = append(devices, ApnsDevice{ID: deviceID, Device: device})
			}
			return nil
		}, exceptSession)
	return devices, err
}

// sendToPhones sends message to each phone (a busy relay gets it once more); a phone the relay no longer takes
// leaves table.
func (s *Service) sendToPhones(ctx context.Context, table string, devices []ApnsDevice, message ApnsMessage) (int, error) {
	sender := s.apnsSender()
	if sender == nil || len(devices) == 0 {
		return 0, nil
	}
	results := sendAll(len(devices), func(i int) error {
		// A busy relay or APNs gets the push once more.
		return sendTwice(ctx, func() error { return sender.Send(ctx, devices[i], message) })
	})
	sent := 0
	for i, result := range results {
		if result == nil {
			sent++
			continue
		}
		switch kind, reason := sendKind(result); kind {
		case Gone:
			if _, err := s.database.Pool().ExecContext(ctx, "DELETE FROM "+table+" WHERE id = $1", devices[i].ID); err != nil {
				return 0, err
			}
		default:
			// A refusal here is mostly the relay's (its key, its topic, its limit): the phone stays.
			slog.Warn("APNs push not sent", "reason", reason)
		}
	}
	return sent, nil
}

func (s *Service) deliverFcm(ctx context.Context, userID id.ID, notice Notice) (int, error) {
	if s.fcmSender() == nil {
		return 0, nil
	}
	devices, err := s.fcmDevices(ctx, userID, "")
	if err != nil {
		return 0, err
	}
	return s.sendFcm(ctx, devices, fcmMessage(notice, userID))
}

// ringingAndroids is the user's Android phones that ring for calls, with a good session; not the phone of
// exceptSession.
func (s *Service) ringingAndroids(ctx context.Context, userID id.ID, exceptSession *id.ID) ([]FcmDevice, error) {
	if s.fcmSender() == nil {
		return nil, nil
	}
	return s.fcmDevices(ctx, userID, "AND devices.rings = 1 AND devices.session_id IS DISTINCT FROM $4 ",
		exceptSession)
}

// fcmDevices is the user's Android phones with a good session that also match where (its arguments from $4).
func (s *Service) fcmDevices(ctx context.Context, userID id.ID, where string, extra ...any) ([]FcmDevice, error) {
	var devices []FcmDevice
	err := s.liveDevices(ctx, "SELECT devices.id, devices.token FROM fcm_devices AS devices "+
		"JOIN sessions ON sessions.id = devices.session_id "+
		"WHERE devices.user_id = $1 AND sessions.revoked_at IS NULL "+
		"AND sessions.idle_expires_at > $2 AND sessions.absolute_expires_at > $3 "+where, userID,
		func(rows *sql.Rows) error {
			var rowID, token string
			if err := rows.Scan(&rowID, &token); err != nil {
				return err
			}
			if deviceID, err := id.Parse(rowID); err == nil {
				devices = append(devices, FcmDevice{ID: deviceID, Token: token})
			}
			return nil
		}, extra...)
	return devices, err
}

// sendFcm sends message to each phone (a busy FCM gets it once more); a token FCM no longer takes goes.
func (s *Service) sendFcm(ctx context.Context, devices []FcmDevice, message FcmMessage) (int, error) {
	sender := s.fcmSender()
	if sender == nil || len(devices) == 0 {
		return 0, nil
	}
	if encoded, _ := jsonx.Marshal(message.Message); len(encoded) > FcmMaxPayloadBytes {
		slog.Warn("FCM push not sent: the message is too large")
		return 0, nil
	}
	results := sendAll(len(devices), func(i int) error {
		return sendTwice(ctx, func() error { return sender.Send(ctx, devices[i], message) })
	})
	sent := 0
	for i, result := range results {
		if result == nil {
			sent++
			continue
		}
		switch kind, reason := sendKind(result); kind {
		case Gone:
			if _, err := s.database.Pool().ExecContext(ctx, "DELETE FROM fcm_devices WHERE id = $1", devices[i].ID); err != nil {
				return 0, err
			}
		default:
			// A refusal here is mostly the server's (its key, its project): the phone stays.
			slog.Warn("FCM push not sent", "reason", reason)
		}
	}
	return sent, nil
}

func (s *Service) deliverWeb(ctx context.Context, userID id.ID, notice Notice, exceptSession *id.ID) (int, error) {
	payload, _ := jsonx.Marshal(notice)
	return s.deliverWebPayload(ctx, userID, payload, noticeDelivery, exceptSession)
}

// deliverWebPayload pushes payload to every browser of the user whose session is still good; not to the browsers
// of exceptSession.
func (s *Service) deliverWebPayload(ctx context.Context, userID id.ID, payload []byte, delivery Delivery,
	exceptSession *id.ID) (int, error) {
	var subscriptions []Subscription
	var rowIDs []string
	var except any
	if exceptSession != nil {
		except = exceptSession.String()
	}
	err := s.liveDevices(ctx, "SELECT push.id, push.endpoint, push.p256dh, push.auth FROM push_subscriptions AS push "+
		"JOIN sessions ON sessions.id = push.session_id "+
		"WHERE push.user_id = $1 AND sessions.revoked_at IS NULL "+
		"AND sessions.idle_expires_at > $2 AND sessions.absolute_expires_at > $3 "+
		"AND push.session_id IS DISTINCT FROM $4", userID,
		func(rows *sql.Rows) error {
			var rowID string
			var subscription Subscription
			if err := rows.Scan(&rowID, &subscription.Endpoint, &subscription.P256dh, &subscription.Auth); err != nil {
				return err
			}
			if parsed, err := id.Parse(rowID); err == nil {
				subscription.ID = parsed
				subscriptions = append(subscriptions, subscription)
				rowIDs = append(rowIDs, rowID)
			}
			return nil
		}, except)
	if err != nil || len(subscriptions) == 0 {
		return 0, err
	}
	vapid, err := s.vapid(ctx)
	if err != nil {
		return 0, err
	}
	if len(payload) > MaxPayloadBytes {
		// A push service would refuse it. The title and the body are clamped, so this is a URL or a tag that is
		// far too long.
		slog.Warn("push not sent: the notice is too large", "bytes", len(payload))
		return 0, nil
	}
	results := sendAll(len(subscriptions), func(i int) error {
		// A busy push service gets the push once more.
		return sendTwice(ctx, func() error { return s.sender.Send(ctx, vapid, subscriptions[i], payload, delivery) })
	})
	pool := s.database.Pool()
	sent := 0
	for i, result := range results {
		rowID := rowIDs[i]
		if result == nil {
			sent++
			if _, err := pool.ExecContext(ctx, "UPDATE push_subscriptions SET failures = 0 WHERE id = $1 AND failures > 0", rowID); err != nil {
				return 0, err
			}
			continue
		}
		kind, reason := sendKind(result)
		if kind == Gone {
			if _, err := pool.ExecContext(ctx, "DELETE FROM push_subscriptions WHERE id = $1", rowID); err != nil {
				return 0, err
			}
			continue
		}
		// A subscription that fails again and again (a key the push service no longer takes, a service that is
		// gone) is removed; the browser subscribes again when the user turns notifications on.
		slog.Warn("push not sent", "reason", reason)
		if _, err := pool.ExecContext(ctx, "UPDATE push_subscriptions SET failures = failures + 1 WHERE id = $1", rowID); err != nil {
			return 0, err
		}
		if _, err := pool.ExecContext(ctx, "DELETE FROM push_subscriptions WHERE id = $1 AND failures >= $2",
			rowID, int64(maxFailures)); err != nil {
			return 0, err
		}
	}
	return sent, nil
}

// avatarURL is auth_routes::avatar_url: where a user's profile picture is served; nil while there is none.
func avatarURL(userID id.ID, updatedAt *int64) *string {
	if updatedAt == nil {
		return nil
	}
	url := "/api/v1/users/" + userID.String() + "/avatar?v=" + strconv.FormatInt(*updatedAt, 10)
	return &url
}
