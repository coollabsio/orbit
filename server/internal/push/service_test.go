package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// The RFC 8291 example keys: a p256dh key and an auth secret a browser could send.
const (
	testKey  = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	testAuth = "BTBZMqHH6r4Tts7J_aSIgg"
)

func init() { retryAfter = 10 * time.Millisecond }

func eachBackend(t *testing.T, test func(t *testing.T, database *db.Database)) {
	testdb.EachBackendNamed(t, "go_d6_push_", test)
}

type sent struct {
	endpoint string
	payload  map[string]any
}

// fakeSender records what it is asked to send. An endpoint with "gone" in it answers as an ended one, one with
// "refused" is refused every time, and one with "busy" is busy the first time.
type fakeSender struct {
	mu        sync.Mutex
	sent      []sent
	tried     []string
	delivered []Delivery
}

func (f *fakeSender) Send(_ context.Context, _ Vapid, subscription Subscription, payload []byte, delivery Delivery) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered = append(f.delivered, delivery)
	endpoint := subscription.Endpoint
	f.tried = append(f.tried, endpoint)
	earlier := 0
	for _, tried := range f.tried[:len(f.tried)-1] {
		if tried == endpoint {
			earlier++
		}
	}
	switch {
	case strings.Contains(endpoint, "gone"):
		return gone()
	case strings.Contains(endpoint, "refused"):
		return failed("refused")
	case strings.Contains(endpoint, "busy") && earlier == 0:
		return busy("busy")
	}
	var decoded map[string]any
	if err := json.Unmarshal(payload, &decoded); err != nil {
		panic(err)
	}
	f.sent = append(f.sent, sent{endpoint, decoded})
	return nil
}

func (f *fakeSender) take() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	taken := f.sent
	f.sent = nil
	return taken
}

// deliveries is how each push since the last call was to be delivered.
func (f *fakeSender) deliveries() []Delivery {
	f.mu.Lock()
	defer f.mu.Unlock()
	taken := f.delivered
	f.delivered = nil
	return taken
}

func (f *fakeSender) tries(endpoint string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, tried := range f.tried {
		if tried == endpoint {
			n++
		}
	}
	return n
}

// fakePhones records the pushes to phones. A token (or relay blob) that starts with "dead" answers as one the service no longer
// takes; one that starts with "b0" or "busy" is busy the first time.
type fakePhones struct {
	mu    sync.Mutex
	apns  []ApnsDevice
	apnsM []ApnsMessage
	fcm   []FcmDevice
	fcmM  []FcmMessage
	tried []string
}

func (f *fakePhones) result(token string) error {
	f.tried = append(f.tried, token)
	earlier := 0
	for _, tried := range f.tried[:len(f.tried)-1] {
		if tried == token {
			earlier++
		}
	}
	switch {
	case strings.HasPrefix(token, "dead"):
		return gone()
	case (strings.HasPrefix(token, "b0") || strings.HasPrefix(token, "busy")) && earlier == 0:
		return busy("busy")
	}
	return nil
}

func (f *fakePhones) Send(_ context.Context, device ApnsDevice, message ApnsMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.result(device.Device)
	if err == nil {
		f.apns, f.apnsM = append(f.apns, device), append(f.apnsM, message)
	}
	return err
}

type fakeFcm struct{ *fakePhones }

func (f fakeFcm) Send(_ context.Context, device FcmDevice, message FcmMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.result(device.Token)
	if err == nil {
		f.fcm, f.fcmM = append(f.fcm, device), append(f.fcmM, message)
	}
	return err
}

type fixture struct {
	t        *testing.T
	database *db.Database
	sender   *fakeSender
	push     *Service
	router   *httpx.Router
	ws       id.ID
	owner    id.ID
	ownerTok string
}

func newFixture(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := &fixture{t: t, database: database, sender: &fakeSender{}, router: httpx.NewRouter()}
	f.push = WithSender(database, f.sender)
	Register(f.router, session.NewAuthenticator(database, session.SecureCookies()), f.push)
	f.owner = testdb.User(t, database, "owner@example.com")
	f.exec("UPDATE users SET display_name = 'Owner' WHERE id = $1", f.owner)
	f.ws = testdb.Workspace(t, database, f.owner, "Orbit")
	f.ownerTok = testdb.Session(t, database, f.owner)
	return f
}

func (f *fixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.database.Pool().Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) member(name string) (id.ID, string) {
	f.t.Helper()
	userID := testdb.User(f.t, f.database, name+"@example.com")
	f.exec("UPDATE users SET display_name = $1 WHERE id = $2", name, userID)
	testdb.Member(f.t, f.database, f.ws, userID, "member")
	return userID, testdb.Session(f.t, f.database, userID)
}

// call sends a request through the router as the session of token; it returns the status and the decoded body.
func (f *fixture) call(method, path, token string, body any) (int, any) {
	f.t.Helper()
	text := ""
	if body != nil {
		encoded, _ := json.Marshal(body)
		text = string(encoded)
	}
	request := httptest.NewRequest(method, path, strings.NewReader(text))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	f.router.ServeHTTP(response, request)
	var decoded any
	if response.Body.Len() > 0 {
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			f.t.Fatalf("%s %s: %v: %s", method, path, err, response.Body)
		}
	}
	return response.Code, decoded
}

func (f *fixture) subscribe(token, endpoint string) (int, map[string]any) {
	f.t.Helper()
	status, body := f.call("POST", "/api/v1/push/subscriptions", token,
		map[string]any{"endpoint": endpoint, "p256dh": testKey, "auth": testAuth, "label": "Firefox on Linux"})
	record, _ := body.(map[string]any)
	return status, record
}

func (f *fixture) list(path, token string) []any {
	f.t.Helper()
	status, body := f.call("GET", path, token, nil)
	if status != 200 {
		f.t.Fatalf("GET %s: %d %v", path, status, body)
	}
	return body.([]any)
}

func (f *fixture) sessionOf(userID id.ID) id.ID {
	f.t.Helper()
	var sessionID id.ID
	if err := f.database.Pool().QueryRow("SELECT id FROM sessions WHERE user_id = $1", userID).Scan(&sessionID); err != nil {
		f.t.Fatal(err)
	}
	return sessionID
}

func testNotice() Notice {
	icon := "/api/v1/users/1/avatar?v=2"
	return Notice{Title: "Ada", Body: "Hello", URL: "/chat/1", Tag: "chat:1", Sound: "mention", Icon: &icon}
}

// notifyFrame is the next "notify" frame a tab got; ok is false when it got none.
func notifyFrame(tab *live.Attached) (map[string]any, bool) {
	for {
		select {
		case frame := <-tab.Frames:
			var decoded map[string]any
			_ = json.Unmarshal([]byte(frame.Text), &decoded)
			if decoded["topic"] == "notify" {
				return decoded, true
			}
		default:
			return nil, false
		}
	}
}

func TestSubscriptionsAreCheckedListedPerUserAndRemovedWhenTheBrowserEndedThem(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		_, ada := f.member("ada")
		owner := f.ownerTok

		status, key := f.call("GET", "/api/v1/push/key", owner, nil)
		publicKey, _ := key.(map[string]any)["public_key"].(string)
		if status != 200 || len(publicKey) != 87 {
			t.Fatalf("key: %d %v", status, key)
		}
		// The key is made once, and it is the stored one.
		if _, again := f.call("GET", "/api/v1/push/key", ada, nil); again.(map[string]any)["public_key"] != publicKey {
			t.Fatalf("key changed: %v", again)
		}
		if publicKey != PublicKey(storedKey(t, database)) {
			t.Fatal("the key is not the stored one")
		}

		// The server sends to the endpoint, so it must be a browser vendor's push service.
		for _, endpoint := range []string{"https://attacker.example/hook", "http://127.0.0.1:8080/api/v1/admin"} {
			if status, problem := f.subscribe(owner, endpoint); status != 422 || problem["code"] != "invalid_subscription" {
				t.Fatalf("%s: %d %v", endpoint, status, problem)
			}
		}
		good := "https://updates.push.services.mozilla.com/wpush/v2/good"
		goneEndpoint := "https://updates.push.services.mozilla.com/wpush/v2/gone"
		status, record := f.subscribe(owner, good)
		if status != 200 || record["label"] != "Firefox on Linux" || record["endpoint"] != good {
			t.Fatalf("subscribe: %d %v", status, record)
		}
		// The same browser again: still one row.
		f.subscribe(owner, good)
		f.subscribe(owner, goneEndpoint)
		if n := len(f.list("/api/v1/push/subscriptions", owner)); n != 2 {
			t.Fatalf("%d subscriptions", n)
		}
		if n := len(f.list("/api/v1/push/subscriptions", ada)); n != 0 {
			t.Fatalf("ada sees %d", n)
		}

		// A test push reaches the good one; the ended one is removed.
		if _, result := f.call("POST", "/api/v1/push/test", owner, nil); result.(map[string]any)["sent"] != 1.0 {
			t.Fatalf("test push: %v", result)
		}
		if sent := f.sender.take(); len(sent) != 1 || sent[0].endpoint != good {
			t.Fatalf("sent %v", sent)
		}
		if n := len(f.list("/api/v1/push/subscriptions", owner)); n != 1 {
			t.Fatalf("%d after the gone one", n)
		}

		// Somebody else cannot remove it; its owner can.
		path := "/api/v1/push/subscriptions/" + record["id"].(string)
		if status, _ := f.call("DELETE", path, ada, nil); status != 204 {
			t.Fatalf("delete by ada: %d", status)
		}
		if n := len(f.list("/api/v1/push/subscriptions", owner)); n != 1 {
			t.Fatal("ada removed the owner's subscription")
		}
		if status, _ := f.call("DELETE", path, owner, nil); status != 204 {
			t.Fatalf("delete: %d", status)
		}
		if _, result := f.call("POST", "/api/v1/push/test", owner, nil); result.(map[string]any)["sent"] != 0.0 {
			t.Fatalf("test push after delete: %v", result)
		}
		// Without a session, the problem names the route template.
		status, problem := f.call("DELETE", path, "nope", nil)
		if status != 401 || problem.(map[string]any)["instance"] != "/api/v1/push/subscriptions/{id}" {
			t.Fatalf("no session: %d %v", status, problem)
		}
	})
}

func storedKey(t *testing.T, database *db.Database) *ecdsa.PrivateKey {
	t.Helper()
	var stored []byte
	if err := database.Pool().QueryRow("SELECT private_key FROM push_keys WHERE id = 1").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), stored)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestANoticeGoesToTheActiveTabOrElseToEveryBrowserAndRespectsTheUser(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		owner := f.owner
		f.subscribe(f.ownerTok, "https://fcm.googleapis.com/fcm/send/one")
		notify := func(kind Kind) {
			t.Helper()
			if err := f.push.Notify(ctx, owner, kind, testNotice()); err != nil {
				t.Fatal(err)
			}
		}

		// Nobody at a device: a push.
		notify(DirectMessages)
		sent := f.sender.take()
		want := `{"body":"Hello","icon":"/api/v1/users/1/avatar?v=2","sound":"mention","tag":"chat:1","title":"Ada","url":"/chat/1"}`
		if len(sent) != 1 || jsonText(sent[0].payload) != want {
			t.Fatalf("sent %v", sent)
		}

		// An active tab: it gets the signal and no browser gets a push.
		hub := live.Of(database)
		tab := hub.Connect(f.ws, owner, false, live.DefaultStatus())
		notify(DirectMessages)
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed while a tab is active")
		}
		frame, ok := notifyFrame(tab)
		if !ok || frame["event"].(map[string]any)["url"] != "/chat/1" {
			t.Fatalf("frame %v", frame)
		}
		// The window went out of focus for a while: the push goes out again, and the open tab still gets the
		// signal, for its sound.
		hub.SetAway(f.ws, tab.ID, owner, true)
		notify(DirectMessages)
		if len(f.sender.take()) != 1 {
			t.Fatal("no push while the tab is away")
		}
		if _, ok := notifyFrame(tab); !ok {
			t.Fatal("the away tab got no signal")
		}
		hub.SetAway(f.ws, tab.ID, owner, false)
		notify(DirectMessages)
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed when the tab came back")
		}
		// The same for a tab without input for a long time.
		hub.SetIdle(f.ws, tab.ID, owner, true)
		notify(DirectMessages)
		if len(f.sender.take()) != 1 {
			t.Fatal("no push while the tab is idle")
		}
		hub.Disconnect(f.ws, tab.ID, owner)

		// A kind the user turned off, and "do not disturb". An app from before GitHub notices and calls sends
		// neither: both stay as stored (on).
		prefs := map[string]any{"direct_messages": false, "chat_mentions": true, "thread_replies": true,
			"channel_messages": true, "task_assigned": true, "mentions": true}
		if status, body := f.call("PUT", "/api/v1/notification-preferences", f.ownerTok, prefs); status != 200 ||
			body.(map[string]any)["github"] != true {
			t.Fatalf("put prefs: %d %v", status, body)
		}
		_, stored := f.call("GET", "/api/v1/notification-preferences", f.ownerTok, nil)
		if jsonText(stored) != `{"calls":true,"channel_messages":true,"chat_mentions":true,"direct_messages":false,"github":true,"mentions":true,"task_assigned":true,"thread_replies":true}` {
			t.Fatalf("stored prefs %v", stored)
		}
		notify(DirectMessages)
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed a kind that is off")
		}
		notify(ChatMentions)
		if len(f.sender.take()) != 1 {
			t.Fatal("no push for a kind that is on")
		}
		f.exec("INSERT INTO user_status (user_id, presence, updated_at) VALUES ($1, 'dnd', 1)", owner)
		notify(ChatMentions)
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed during do not disturb")
		}
		f.exec("UPDATE user_status SET presence = 'online' WHERE user_id = $1", owner)
		notify(ChatMentions)
		if len(f.sender.take()) != 1 {
			t.Fatal("no push after do not disturb")
		}

		// The session that subscribed ended: no push to that browser.
		f.exec("UPDATE sessions SET revoked_at = 1")
		notify(ChatMentions)
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed to a revoked session")
		}
	})
}

func TestNotificationPreferencesRefuseBadBodies(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		if _, body := f.call("GET", "/api/v1/notification-preferences", f.ownerTok, nil); jsonText(body) !=
			`{"calls":true,"channel_messages":true,"chat_mentions":true,"direct_messages":true,"github":true,"mentions":true,"task_assigned":true,"thread_replies":true}` {
			t.Fatalf("defaults %v", body)
		}
		all := map[string]any{"direct_messages": true, "chat_mentions": true, "thread_replies": true,
			"channel_messages": true, "task_assigned": true, "mentions": true}
		for name, bad := range map[string]map[string]any{
			"missing": {"direct_messages": true},
			"null":    withField(all, "mentions", nil),
			"unknown": withField(all, "extra", true),
			"type":    withField(all, "mentions", 1),
		} {
			if status, problem := f.call("PUT", "/api/v1/notification-preferences", f.ownerTok, bad); status != 400 ||
				problem.(map[string]any)["code"] != "invalid_request" {
				t.Errorf("%s: %d %v", name, status, problem)
			}
		}
		// A bad body is refused before the session is looked at.
		if status, _ := f.call("PUT", "/api/v1/notification-preferences", "nope", map[string]any{}); status != 400 {
			t.Errorf("bad body without a session: %d", status)
		}
		if status, _ := f.call("PUT", "/api/v1/notification-preferences", "nope", all); status != 401 {
			t.Errorf("no session: %d", status)
		}
	})
}

func withField(m map[string]any, key string, value any) map[string]any {
	copied := map[string]any{}
	for k, v := range m {
		copied[k] = v
	}
	copied[key] = value
	return copied
}

func jsonText(v any) string {
	encoded, _ := json.Marshal(v)
	return string(encoded)
}

func TestAUserKeepsTheNewestTwentySubscriptions(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		f.subscribe(adaTok, "https://web.push.apple.com/ada")
		sessionID := f.sessionOf(f.owner)
		now := timestamp.Now().Int64()
		subscribe := func(n, at int64) {
			t.Helper()
			if _, err := f.push.Subscribe(ctx, f.owner, sessionID, fmt.Sprintf("https://fcm.googleapis.com/fcm/send/%d", n),
				testKey, testAuth, "Browser", timestamp.FromMillis(now+at)); err != nil {
				t.Fatal(err)
			}
		}
		numbers := func() []int {
			list, err := f.push.Subscriptions(ctx, f.owner)
			if err != nil {
				t.Fatal(err)
			}
			var out []int
			for _, record := range list {
				var n int
				fmt.Sscanf(record.Endpoint[strings.LastIndex(record.Endpoint, "/")+1:], "%d", &n)
				out = append(out, n)
			}
			slices.Sort(out)
			return out
		}
		span := func(from, to int) []int {
			var out []int
			for n := from; n <= to; n++ {
				out = append(out, n)
			}
			return out
		}
		for n := range int64(20) {
			subscribe(n, n)
		}
		if got := numbers(); !slices.Equal(got, span(0, 19)) {
			t.Fatalf("first twenty: %v", got)
		}
		// One more: the oldest goes.
		subscribe(20, 20)
		if got := numbers(); !slices.Equal(got, span(1, 20)) {
			t.Fatalf("after one more: %v", got)
		}
		// The oldest browser subscribes again: it keeps its row, and nothing goes.
		subscribe(1, 30)
		if got := numbers(); !slices.Equal(got, span(1, 20)) {
			t.Fatalf("after a resubscribe: %v", got)
		}
		// A new browser whose clock is behind keeps its row: the oldest other one goes.
		subscribe(21, -100)
		if got := numbers(); !slices.Equal(got, span(2, 21)) {
			t.Fatalf("after an older new one: %v", got)
		}
		// Somebody else's subscriptions do not count and do not go.
		if list, _ := f.push.Subscriptions(ctx, ada); len(list) != 1 {
			t.Fatalf("ada has %d", len(list))
		}
	})
}

func TestALongTitleAndBodyAreCutBeforeTheyAreSent(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		f.subscribe(f.ownerTok, "https://fcm.googleapis.com/fcm/send/one")
		long := testNotice()
		long.Title, long.Body = strings.Repeat("T", 2000), strings.Repeat("é", 2000)
		if err := f.push.Notify(ctx, f.owner, Mentions, long); err != nil {
			t.Fatal(err)
		}
		if _, err := f.push.Push(ctx, f.owner, long); err != nil {
			t.Fatal(err)
		}
		sent := f.sender.take()
		if len(sent) != 2 {
			t.Fatalf("sent %d", len(sent))
		}
		for _, s := range sent {
			title, body := s.payload["title"].(string), s.payload["body"].(string)
			if len([]rune(title)) != 120 || len([]rune(body)) != 180 || !strings.HasSuffix(title, "…") || !strings.HasSuffix(body, "…") {
				t.Fatalf("title %d body %d", len([]rune(title)), len([]rune(body)))
			}
		}
		// An open tab gets the same short notice.
		tab := live.Of(database).Connect(f.ws, f.owner, false, live.DefaultStatus())
		if err := f.push.Notify(ctx, f.owner, Mentions, long); err != nil {
			t.Fatal(err)
		}
		frame, ok := notifyFrame(tab)
		if !ok || len([]rune(frame["event"].(map[string]any)["body"].(string))) != 180 {
			t.Fatalf("frame %v", frame)
		}
	})
}

func TestABusyPushServiceGetsThePushAgainAndASubscriptionThatKeepsFailingGoes(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		busyEndpoint := "https://fcm.googleapis.com/fcm/send/busy"
		refused := "https://fcm.googleapis.com/fcm/send/refused"
		f.subscribe(f.ownerTok, busyEndpoint)
		f.subscribe(f.ownerTok, refused)
		failures := func(endpoint string) int64 {
			var n int64 = -1
			_ = database.Pool().QueryRow("SELECT failures FROM push_subscriptions WHERE endpoint = $1", endpoint).Scan(&n)
			return n
		}
		push := func() int {
			n, err := f.push.Push(ctx, f.owner, testNotice())
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		// The busy one takes the push at the second try and does not count as failed.
		if n := push(); n != 1 {
			t.Fatalf("sent %d", n)
		}
		if sent := f.sender.take(); sent[0].endpoint != busyEndpoint {
			t.Fatalf("sent %v", sent)
		}
		if f.sender.tries(busyEndpoint) != 2 || f.sender.tries(refused) != 1 {
			t.Fatalf("tries busy %d refused %d", f.sender.tries(busyEndpoint), f.sender.tries(refused))
		}
		if failures(busyEndpoint) != 0 || failures(refused) != 1 {
			t.Fatalf("failures %d %d", failures(busyEndpoint), failures(refused))
		}
		// The refused one is removed at its fifth failure in a row.
		for range 3 {
			push()
		}
		if failures(refused) != 4 {
			t.Fatalf("failures %d", failures(refused))
		}
		push()
		if failures(refused) != -1 || failures(busyEndpoint) != 0 {
			t.Fatalf("after the fifth: %d %d", failures(refused), failures(busyEndpoint))
		}
		// A push that goes through sets the count back.
		f.exec("UPDATE push_subscriptions SET failures = 3")
		push()
		if failures(busyEndpoint) != 0 {
			t.Fatalf("failures not reset: %d", failures(busyEndpoint))
		}
	})
}

func TestPhonesRegisterWithTheRelayGetPushesAndGoWithTheirDeviceOrSession(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		owner := f.ownerTok
		goodKey, deadKey, busyKey := strings.Repeat("AB", 32), strings.Repeat("cd", 32), strings.Repeat("ef", 32)
		good := "good-" + strings.Repeat("Q_9", 600)
		dead := "dead" + strings.Repeat("A", 60)
		busyDevice := "b0" + strings.Repeat("B", 60)
		register := func(token, deviceKey, device string) (int, map[string]any) {
			status, body := f.call("POST", "/api/v1/push/apns", token,
				map[string]any{"device": device, "device_key": deviceKey, "label": "iPhone · iOS 26.1"})
			record, _ := body.(map[string]any)
			return status, record
		}

		// A server with the relay off says so.
		if status, problem := register(owner, goodKey, good); status != 503 || problem["code"] != "push_not_configured" {
			t.Fatalf("relay off: %d %v", status, problem)
		}
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		for _, bad := range []struct{ key, device string }{
			{"abc", good}, {strings.Repeat("zz", 32), good}, {strings.Repeat("a", 63), good}, {"", good},
			{goodKey, ""}, {goodKey, strings.Repeat("A", 2049)}, {goodKey, "not+base64/url="}, {goodKey, "a b"},
		} {
			if status, problem := register(owner, bad.key, bad.device); status != 422 || problem["code"] != "invalid_token" {
				t.Fatalf("%q %q: %d %v", bad.key, bad.device[:min(len(bad.device), 20)], status, problem)
			}
		}
		status, record := register(owner, goodKey, "old"+good[:100])
		if status != 200 || record["label"] != "iPhone · iOS 26.1" || len(record) != 3 {
			t.Fatalf("register: %d %v", status, record)
		}
		if _, ok := record["created_at"].(string); !ok {
			t.Fatalf("created_at %v", record["created_at"])
		}
		// The same phone again, with a new blob: still one row, the same id, and the new blob.
		if _, again := register(owner, strings.ToLower(goodKey), good); again["id"] != record["id"] {
			t.Fatalf("again %v", again)
		}
		register(owner, deadKey, dead)
		register(owner, busyKey, busyDevice)
		if n := len(f.list("/api/v1/push/apns", owner)); n != 3 {
			t.Fatalf("%d phones", n)
		}
		if n := len(f.list("/api/v1/push/apns", adaTok)); n != 0 {
			t.Fatalf("ada sees %d", n)
		}

		// A test push reaches the good phone and, on the second try, the busy one; the dead device goes.
		if _, result := f.call("POST", "/api/v1/push/test", owner, nil); result.(map[string]any)["sent"] != 2.0 {
			t.Fatalf("test push %v", result)
		}
		phones.mu.Lock()
		devices, messages := phones.apns, phones.apnsM
		phones.apns, phones.apnsM = nil, nil
		phones.mu.Unlock()
		if len(devices) != 2 {
			t.Fatalf("sent to %d phones", len(devices))
		}
		i := slices.IndexFunc(devices, func(d ApnsDevice) bool { return d.Device == good })
		want := ApnsMessage{Title: "Orbit", Body: "Push notifications work on this device.", ThreadID: "test",
			URL: "/profile/notifications", UserID: f.owner.String()}
		if i < 0 || messages[i] != want {
			t.Fatalf("good phone: %d %v", i, messages)
		}
		if n := len(f.list("/api/v1/push/apns", owner)); n != 2 {
			t.Fatalf("%d phones after the dead one", n)
		}

		// Somebody else cannot remove a phone; its owner can.
		path := "/api/v1/push/apns/" + record["id"].(string)
		if status, _ := f.call("DELETE", path, adaTok, nil); status != 204 {
			t.Fatalf("delete by ada %d", status)
		}
		if n := len(f.list("/api/v1/push/apns", owner)); n != 2 {
			t.Fatal("ada removed a phone")
		}
		f.call("DELETE", path, owner, nil)
		if n := len(f.list("/api/v1/push/apns", owner)); n != 1 {
			t.Fatalf("%d after delete", n)
		}

		// A phone signed in to another account: the row moves to that user and session.
		register(adaTok, busyKey, busyDevice)
		if n := len(f.list("/api/v1/push/apns", owner)); n != 0 {
			t.Fatalf("owner still has %d", n)
		}
		takeApns := func() []ApnsMessage {
			phones.mu.Lock()
			defer phones.mu.Unlock()
			taken := phones.apnsM
			phones.apns, phones.apnsM = nil, nil
			return taken
		}
		if err := f.push.Notify(ctx, ada, DirectMessages, testNotice()); err != nil {
			t.Fatal(err)
		}
		if n := len(takeApns()); n != 1 {
			t.Fatalf("ada's phone got %d", n)
		}
		// An active live tab gets the signal and no phone gets a push; then the app goes to the background.
		hub := live.Of(database)
		tab := hub.Connect(f.ws, ada, false, live.DefaultStatus())
		_ = f.push.Notify(ctx, ada, DirectMessages, testNotice())
		if n := len(takeApns()); n != 0 {
			t.Fatal("pushed to a phone while a tab is active")
		}
		hub.SetAway(f.ws, tab.ID, ada, true)
		_ = f.push.Notify(ctx, ada, DirectMessages, testNotice())
		if got := takeApns(); len(got) != 1 || got[0].ThreadID != "chat:1" {
			t.Fatalf("away: %v", got)
		}
		hub.Disconnect(f.ws, tab.ID, ada)

		// A revoked session gets no pushes; a deleted one takes its phone with it.
		f.exec("UPDATE sessions SET revoked_at = 1 WHERE user_id = $1", ada)
		if n, err := f.push.Push(ctx, ada, testNotice()); err != nil || n != 0 || len(takeApns()) != 0 {
			t.Fatalf("revoked: %d %v", n, err)
		}
		f.exec("DELETE FROM sessions WHERE user_id = $1", ada)
		var left int64
		_ = database.Pool().QueryRow("SELECT COUNT(*) FROM apns_devices").Scan(&left)
		if left != 0 {
			t.Fatalf("%d phones left", left)
		}
	})
}

func TestAndroidPhonesRegisterWithFcmGetPushesAndGoWithTheirTokenOrSession(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		owner := f.ownerTok
		good := "cX9good:APA91b" + strings.Repeat("Z-_9", 36)
		dead := "dead:APA91b" + strings.Repeat("a", 140)
		busyToken := "busy:APA91b" + strings.Repeat("b", 140)
		register := func(token, tokenOf string) (int, map[string]any) {
			status, body := f.call("POST", "/api/v1/push/fcm", token, map[string]any{"token": tokenOf, "label": "Pixel 9 · Android 16"})
			record, _ := body.(map[string]any)
			return status, record
		}
		if status, problem := register(owner, good); status != 503 || problem["code"] != "push_not_configured" {
			t.Fatalf("no account: %d %v", status, problem)
		}
		phones := fakeFcm{&fakePhones{}}
		f.push.SetFcmSender(phones)
		for _, token := range []string{"short", strings.Repeat("a", 40) + "/../x", strings.Repeat("a", 1025)} {
			if status, problem := register(owner, token); status != 422 || problem["code"] != "invalid_token" {
				t.Fatalf("%s: %d %v", token, status, problem)
			}
		}
		if status, _ := f.call("POST", "/api/v1/push/fcm", owner, map[string]any{"token": good, "label": "x", "user_id": ada.String()}); status != 400 {
			t.Fatalf("unknown field: %d", status)
		}
		status, record := register(owner, good)
		if status != 200 || record["label"] != "Pixel 9 · Android 16" {
			t.Fatalf("register: %d %v", status, record)
		}
		if _, again := register(owner, good); again["id"] != record["id"] {
			t.Fatal("the same token made a second row")
		}
		register(owner, dead)
		register(owner, busyToken)
		if n := len(f.list("/api/v1/push/fcm", owner)); n != 3 {
			t.Fatalf("%d phones", n)
		}
		if _, result := f.call("POST", "/api/v1/push/test", owner, nil); result.(map[string]any)["sent"] != 2.0 {
			t.Fatalf("test push %v", result)
		}
		take := func() ([]FcmDevice, []FcmMessage) {
			phones.mu.Lock()
			defer phones.mu.Unlock()
			devices, messages := phones.fcm, phones.fcmM
			phones.fcm, phones.fcmM = nil, nil
			return devices, messages
		}
		devices, messages := take()
		i := slices.IndexFunc(devices, func(d FcmDevice) bool { return d.Token == good })
		if len(devices) != 2 || i < 0 {
			t.Fatalf("sent to %v", devices)
		}
		body, _ := json.Marshal(messages[i].Body(good))
		if string(body) != `{"message":{"android":{"notification":{"channel_id":"default","sound":"default","tag":"test"},"priority":"high","ttl":"86400s"},"data":{"url":"/profile/notifications","user_id":"`+f.owner.String()+`"},"notification":{"body":"Push notifications work on this device.","title":"Orbit"},"token":"`+good+`"}}` {
			t.Fatalf("body %s", body)
		}
		if n := len(f.list("/api/v1/push/fcm", owner)); n != 2 {
			t.Fatalf("%d after the dead one", n)
		}
		path := "/api/v1/push/fcm/" + record["id"].(string)
		f.call("DELETE", path, adaTok, nil)
		if n := len(f.list("/api/v1/push/fcm", owner)); n != 2 {
			t.Fatal("ada removed a phone")
		}
		f.call("DELETE", path, owner, nil)
		register(adaTok, busyToken)
		if n := len(f.list("/api/v1/push/fcm", owner)); n != 0 {
			t.Fatalf("owner still has %d", n)
		}
		tab := live.Of(database).Connect(f.ws, ada, false, live.DefaultStatus())
		_ = f.push.Notify(ctx, ada, DirectMessages, testNotice())
		if devices, _ := take(); len(devices) != 0 {
			t.Fatal("pushed while a tab is active")
		}
		live.Of(database).Disconnect(f.ws, tab.ID, ada)
		_ = f.push.Notify(ctx, ada, DirectMessages, testNotice())
		if _, messages := take(); len(messages) != 1 || messages[0].Message["data"].(map[string]any)["url"] != "/chat/1" {
			t.Fatalf("after disconnect: %v", messages)
		}
		f.exec("UPDATE sessions SET revoked_at = 1 WHERE user_id = $1", ada)
		if n, _ := f.push.Push(ctx, ada, testNotice()); n != 0 {
			t.Fatalf("revoked got %d", n)
		}
		f.exec("DELETE FROM sessions WHERE user_id = $1", ada)
		var left int64
		_ = database.Pool().QueryRow("SELECT COUNT(*) FROM fcm_devices").Scan(&left)
		if left != 0 {
			t.Fatalf("%d phones left", left)
		}
	})
}

func TestANoticeAnActiveTabHeldGoesToTheOtherDevicesWhenTheUserLeftTheTab(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		owner := f.owner
		other := testdb.Session(t, database, owner)
		f.subscribe(f.ownerTok, "https://fcm.googleapis.com/fcm/send/this-browser")
		f.subscribe(other, "https://fcm.googleapis.com/fcm/send/other-browser")
		var thisSession id.ID
		if err := database.Pool().QueryRow("SELECT session_id FROM push_subscriptions WHERE endpoint LIKE '%this-browser'").
			Scan(&thisSession); err != nil {
			t.Fatal(err)
		}
		hub := live.Of(database)
		tab := hub.Connect(f.ws, owner, false, live.DefaultStatus())
		defer hub.Disconnect(f.ws, tab.ID, owner)
		before := time.Now()
		if err := f.push.Notify(ctx, owner, DirectMessages, testNotice()); err != nil {
			t.Fatal(err)
		}
		if len(f.sender.take()) != 0 {
			t.Fatal("pushed while a tab is active")
		}
		// The user left the tab after the notice came: the tab gives it back once.
		if held := hub.TakeHeld(f.ws, tab.ID, time.Now()); len(held) != 0 {
			t.Fatalf("a notice from before the user left: %s", held)
		}
		if err := f.push.Notify(ctx, owner, DirectMessages, testNotice()); err != nil {
			t.Fatal(err)
		}
		held := hub.TakeHeld(f.ws, tab.ID, before)
		if len(held) != 1 || len(hub.TakeHeld(f.ws, tab.ID, before)) != 0 {
			t.Fatalf("held %s", held)
		}
		if err := f.push.Held(ctx, owner, thisSession, held); err != nil {
			t.Fatal(err)
		}
		sent := f.sender.take()
		if len(sent) != 1 || !strings.Contains(sent[0].endpoint, "other-browser") || sent[0].payload["url"] != "/chat/1" {
			t.Fatalf("sent %v", sent)
		}
		f.exec("INSERT INTO user_status (user_id, presence, updated_at) VALUES ($1, 'dnd', 1)", owner)
		if err := f.push.Held(ctx, owner, thisSession, held); err != nil || len(f.sender.take()) != 0 {
			t.Fatalf("pushed during do not disturb: %v", err)
		}
	})
}
