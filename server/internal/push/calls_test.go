package push

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/live"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// takeApns is what the fake phones got through APNs since the last take.
func (f *fakePhones) takeApns() ([]ApnsDevice, []ApnsMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	devices, messages := f.apns, f.apnsM
	f.apns, f.apnsM = nil, nil
	return devices, messages
}

// takeFcm is what the fake phones got through FCM since the last take.
func (f *fakePhones) takeFcm() ([]FcmDevice, []FcmMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	devices, messages := f.fcm, f.fcmM
	f.fcm, f.fcmM = nil, nil
	return devices, messages
}

// settle waits for the pushes that a ring sends after it returns.
func settle() { time.Sleep(200 * time.Millisecond) }

// waitApns is the APNs pushes sent until now: it waits up to 2 s for the first one on its way, then a moment for the
// others.
func waitApns(phones *fakePhones) []ApnsMessage {
	for range 40 {
		phones.mu.Lock()
		n := len(phones.apnsM)
		phones.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	_, messages := phones.takeApns()
	return messages
}

// waitFcm is waitApns for FCM; it gives the token and the message body of each push.
func waitFcm(phones *fakePhones) ([]FcmDevice, []map[string]any) {
	for range 40 {
		phones.mu.Lock()
		n := len(phones.fcmM)
		phones.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	devices, messages := phones.takeFcm()
	bodies := make([]map[string]any, len(messages))
	for i, message := range messages {
		encoded, _ := json.Marshal(message.Body(devices[i].Token))
		var decoded map[string]any
		_ = json.Unmarshal(encoded, &decoded)
		bodies[i] = decoded["message"].(map[string]any)
	}
	return devices, bodies
}

// orbitOf is the call push of a VoIP push as the phone reads it.
func orbitOf(t *testing.T, message ApnsMessage) map[string]any {
	t.Helper()
	if message.Call == nil {
		t.Fatalf("not a call push: %+v", message)
	}
	encoded, _ := json.Marshal(message.Call)
	var orbit map[string]any
	if err := json.Unmarshal(encoded, &orbit); err != nil {
		t.Fatal(err)
	}
	return orbit
}

// relayKey is a device key for a fake relay blob: one per blob, as the relay gives one per token.
func relayKey(device string) string {
	sum := sha256.Sum256([]byte(device))
	return hex.EncodeToString(sum[:])
}

func testRing(f *fixture) CallPush {
	return CallPush{
		Kind: CallRing, CallID: id.New(), WorkspaceID: f.ws, ConversationID: id.New(), Caller: "Owner",
		Title: "Owner", RingUntil: timestamp.Now().Int64() + 30_000,
	}
}

// registerVoip registers device, a fake relay blob of a VoIP token, for the user of token.
func (f *fixture) registerVoip(token, device string) (int, map[string]any) {
	f.t.Helper()
	status, body := f.call("POST", "/api/v1/push/voip", token,
		map[string]any{"device": device, "device_key": relayKey(device), "label": "iPhone · iOS 26.1"})
	record, _ := body.(map[string]any)
	return status, record
}

func (f *fixture) voipOwners() []string {
	f.t.Helper()
	rows, err := f.database.Pool().Query("SELECT user_id FROM apns_voip_devices ORDER BY id")
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	owners := []string{}
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			f.t.Fatal(err)
		}
		owners = append(owners, owner)
	}
	return owners
}

func TestVoipTokensRegisterMoveToTheLastUserAndAreRemovedByTheirOwnerOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ada, adaTok := f.member("ada")
		token := strings.Repeat("cd", 32)
		// A server without the push relay says so.
		if status, problem := f.registerVoip(f.ownerTok, token); status != 503 || problem["code"] != "push_not_configured" {
			t.Fatalf("no key: %d %v", status, problem)
		}
		f.push.SetApnsSender(&fakePhones{})
		if status, problem := f.call("POST", "/api/v1/push/voip", f.ownerTok,
			map[string]any{"device": token, "device_key": "nope", "label": "x"}); status != 422 ||
			problem.(map[string]any)["code"] != "invalid_token" {
			t.Fatalf("bad device key: %d %v", status, problem)
		}
		status, record := f.registerVoip(f.ownerTok, token)
		if status != 200 || record["label"] != "iPhone · iOS 26.1" {
			t.Fatalf("register: %d %v", status, record)
		}
		if owners := f.voipOwners(); len(owners) != 1 || owners[0] != f.owner.String() {
			t.Fatalf("owners %v", owners)
		}
		// The VoIP token is not an alert token: the phone list stays empty.
		if n := len(f.list("/api/v1/push/apns", f.ownerTok)); n != 0 {
			t.Fatalf("%d alert phones", n)
		}
		// Somebody else cannot remove it.
		path := "/api/v1/push/voip/" + record["id"].(string)
		if status, _ := f.call("DELETE", path, adaTok, nil); status != 204 {
			t.Fatalf("delete by ada: %d", status)
		}
		if n := len(f.voipOwners()); n != 1 {
			t.Fatal("ada removed the owner's phone")
		}
		// The phone signs in to Ada: the token moves to her.
		f.registerVoip(adaTok, token)
		if owners := f.voipOwners(); len(owners) != 1 || owners[0] != ada.String() {
			t.Fatalf("owners after the move %v", owners)
		}
		// Her session ends: the token goes with it.
		f.exec("DELETE FROM sessions WHERE user_id = $1", ada)
		if n := len(f.voipOwners()); n != 0 {
			t.Fatalf("%d left after the session", n)
		}
		// Its owner removes it.
		_, record = f.registerVoip(f.ownerTok, token)
		path = "/api/v1/push/voip/" + record["id"].(string)
		if status, _ := f.call("DELETE", path, f.ownerTok, nil); status != 204 {
			t.Fatalf("delete: %d", status)
		}
		if n := len(f.voipOwners()); n != 0 {
			t.Fatalf("%d left after delete", n)
		}
		// Without a session, the problem names the route template.
		if status, problem := f.call("DELETE", path, "nope", nil); status != 401 ||
			problem.(map[string]any)["instance"] != "/api/v1/push/voip/{id}" {
			t.Fatalf("no session: %d %v", status, problem)
		}
	})
}

func TestTheCallsPreferenceIsOnUntilTurnedOffAndOldClientsDoNotChangeIt(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		_, prefs := f.call("GET", "/api/v1/notification-preferences", f.ownerTok, nil)
		if prefs.(map[string]any)["calls"] != true {
			t.Fatalf("default %v", prefs)
		}
		off := withField(prefs.(map[string]any), "calls", false)
		if status, body := f.call("PUT", "/api/v1/notification-preferences", f.ownerTok, off); status != 200 ||
			body.(map[string]any)["calls"] != false {
			t.Fatalf("off: %d %v", status, body)
		}
		_, stored := f.call("GET", "/api/v1/notification-preferences", f.ownerTok, nil)
		if stored.(map[string]any)["calls"] != false {
			t.Fatalf("stored %v", stored)
		}
		// A client that does not know the field yet.
		old := map[string]any{"direct_messages": true, "chat_mentions": true, "thread_replies": true,
			"channel_messages": true, "task_assigned": true, "mentions": true}
		if status, body := f.call("PUT", "/api/v1/notification-preferences", f.ownerTok, old); status != 200 ||
			body.(map[string]any)["calls"] != false {
			t.Fatalf("old client: %d %v", status, body)
		}
		_, stored = f.call("GET", "/api/v1/notification-preferences", f.ownerTok, nil)
		if stored.(map[string]any)["calls"] != false {
			t.Fatal("a change without calls keeps the stored value")
		}
	})
}

func TestARingReachesTheIphonesAlwaysAndTheBrowsersWhenNotActiveInItsWorkspace(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		f.subscribe(adaTok, "https://fcm.googleapis.com/fcm/send/ada")
		ring := testRing(f)
		// No iPhone yet: only the browser rings.
		if system, err := f.push.CallRing(ctx, ada, ring); err != nil || system {
			t.Fatalf("ring: %v %v", system, err)
		}
		settle()
		sent := f.sender.take()
		if len(sent) != 1 {
			t.Fatalf("sent %v", sent)
		}
		payload := sent[0].payload
		url := "/chat/" + ring.ConversationID.String() + "?call=" + ring.CallID.String() + "&workspace=" + ring.WorkspaceID.String()
		if payload["kind"] != "call" || payload["title"] != "Owner is calling" || payload["caller"] != "Owner" ||
			payload["body"] != "Voice call · Orbit" || payload["tag"] != "call:"+ring.CallID.String() ||
			payload["url"] != url || payload["ring_until"] != float64(ring.RingUntil) ||
			payload["call_id"] != ring.CallID.String() || payload["workspace_id"] != ring.WorkspaceID.String() {
			t.Fatalf("payload %v", payload)
		}
		// The browser keeps a ring only while it rings, and wakes up for it.
		if d := f.sender.deliveries(); len(d) != 1 || !d[0].Urgent || d[0].TTLSeconds < 1 || d[0].TTLSeconds > 30 {
			t.Fatalf("delivery %v", d)
		}
		// An alert token does not ring; a VoIP token does.
		alert := strings.Repeat("ab", 32)
		if status, _ := f.call("POST", "/api/v1/push/apns", adaTok,
			map[string]any{"device": alert, "device_key": relayKey(alert), "label": "x"}); status != 200 {
			t.Fatalf("alert phone: %d", status)
		}
		if system, _ := f.push.CallRing(ctx, ada, ring); system {
			t.Fatal("an alert token rang")
		}
		settle()
		if _, messages := phones.takeApns(); len(messages) != 0 {
			t.Fatalf("alert token got %d", len(messages))
		}
		f.sender.take()
		f.registerVoip(adaTok, strings.Repeat("ef", 32))
		if system, _ := f.push.CallRing(ctx, ada, ring); !system {
			t.Fatal("the iPhone does not ring")
		}
		settle()
		if _, messages := phones.takeApns(); len(messages) != 1 || messages[0].Call == nil {
			t.Fatalf("phones %v", messages)
		}
		if n := len(f.sender.take()); n != 1 {
			t.Fatalf("browser got %d", n)
		}
		// Active in the call's workspace: the phone rings, the browser does not (the open tab rings).
		hub := live.Of(database)
		tab := hub.Connect(f.ws, ada, false, live.DefaultStatus())
		if system, _ := f.push.CallRing(ctx, ada, ring); !system {
			t.Fatal("the iPhone does not ring while a tab is open")
		}
		settle()
		if _, messages := phones.takeApns(); len(messages) != 1 {
			t.Fatalf("phones %d", len(messages))
		}
		if n := len(f.sender.take()); n != 0 {
			t.Fatal("the browser rang while a tab of the workspace is active")
		}
		hub.Disconnect(f.ws, tab.ID, ada)
		// Active in another workspace only: the browser rings too (that tab shows only its own workspace's rings).
		other := id.New()
		tab = hub.Connect(other, ada, false, live.DefaultStatus())
		_, _ = f.push.CallRing(ctx, ada, ring)
		settle()
		if n := len(f.sender.take()); n != 1 {
			t.Fatalf("browser got %d while active elsewhere", n)
		}
		phones.takeApns()
		hub.Disconnect(other, tab.ID, ada)
	})
}

func TestDoNotDisturbAndTheCallsSwitchStopTheRingPushes(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		f.subscribe(adaTok, "https://fcm.googleapis.com/fcm/send/ada")
		f.registerVoip(adaTok, strings.Repeat("ef", 32))
		ring := testRing(f)
		f.exec("INSERT INTO user_status (user_id, presence, updated_at) VALUES ($1, 'dnd', 1)", ada)
		if system, err := f.push.CallRing(ctx, ada, ring); err != nil || system {
			t.Fatalf("dnd: %v %v", system, err)
		}
		f.exec("UPDATE user_status SET presence = 'online' WHERE user_id = $1", ada)
		_, prefs := f.call("GET", "/api/v1/notification-preferences", adaTok, nil)
		f.call("PUT", "/api/v1/notification-preferences", adaTok, withField(prefs.(map[string]any), "calls", false))
		if system, err := f.push.CallRing(ctx, ada, ring); err != nil || system {
			t.Fatalf("calls off: %v %v", system, err)
		}
		settle()
		if _, messages := phones.takeApns(); len(messages) != 0 {
			t.Fatalf("phones got %d", len(messages))
		}
		if n := len(f.sender.take()); n != 0 {
			t.Fatalf("browsers got %d", n)
		}
	})
}

func TestAVoipTokenApnsNoLongerTakesGoesAndARevokedSessionDoesNotRing(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		ctx := context.Background()
		ada, adaTok := f.member("ada")
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		good := strings.Repeat("ef", 32)
		for _, token := range []string{"dead" + strings.Repeat("00", 30), good} {
			f.registerVoip(adaTok, token)
		}
		ring := testRing(f)
		if system, err := f.push.CallRing(ctx, ada, ring); err != nil || !system {
			t.Fatalf("ring: %v %v", system, err)
		}
		if _, messages := phones.takeApns(); len(messages) != 1 {
			t.Fatalf("phones got %d", len(messages))
		}
		var tokens []string
		rows, _ := database.Pool().Query("SELECT device FROM apns_voip_devices")
		for rows.Next() {
			var token string
			_ = rows.Scan(&token)
			tokens = append(tokens, token)
		}
		rows.Close()
		if len(tokens) != 1 || tokens[0] != good {
			t.Fatalf("the gone token stayed: %v", tokens)
		}
		f.exec("UPDATE sessions SET revoked_at = 1 WHERE user_id = $1", ada)
		if system, _ := f.push.CallRing(ctx, ada, ring); system {
			t.Fatal("a revoked session rang")
		}
		if _, messages := phones.takeApns(); len(messages) != 0 {
			t.Fatal("a revoked session got a push")
		}
	})
}

func TestARingIsACallPushWithNoAlertThatExpiresWithTheRing(t *testing.T) {
	ring := CallPush{
		Kind: CallRing, CallID: id.New(), WorkspaceID: id.New(), ConversationID: id.New(), Caller: "Dana",
		Title: "Dana, Ali and 2 more", Video: true, RingUntil: 1_763_380_000_123,
	}
	message := apnsCallMessage(ring)
	if message.ExpiresAt != 1_763_380_000 || message.Title != "" || message.ThreadID != "" {
		t.Fatalf("message %+v", message)
	}
	// What the relay gets: no alert, the call.
	encoded, _ := json.Marshal(message)
	var sent map[string]any
	_ = json.Unmarshal(encoded, &sent)
	if _, ok := sent["title"]; ok {
		t.Fatalf("a ring has a title: %s", encoded)
	}
	orbit := sent["call"].(map[string]any)
	if orbit["kind"] != "ring" || orbit["call_id"] != ring.CallID.String() || orbit["title"] != "Dana, Ali and 2 more" ||
		orbit["video"] != true {
		t.Fatalf("orbit %v", orbit)
	}
	for _, absent := range []string{"reason", "decline_url", "decline_token", "decline_user"} {
		if _, ok := orbit[absent]; ok {
			t.Fatalf("a ring has %s", absent)
		}
	}
	end := ring
	end.Kind = CallEnd
	message = apnsCallMessage(end)
	if orbitOf(t, message)["kind"] != "end" || message.ExpiresAt > timestamp.Now().Int64()/1000+30 {
		t.Fatalf("end %+v", message)
	}
	// An alert stays an alert.
	if alert := apnsMessage(testNotice(), id.New()); alert.Call != nil || alert.ExpiresAt != 0 {
		t.Fatalf("alert %+v", alert)
	}
}

func TestAnFcmRingIsADataMessageKeptWhileItRings(t *testing.T) {
	ring := CallPush{Kind: CallRing, CallID: id.New(), Title: "Owner", RingUntil: timestamp.Now().Int64() + 20_500}
	body, _ := json.Marshal(fcmCallMessage(ring).Body("t"))
	var decoded map[string]any
	_ = json.Unmarshal(body, &decoded)
	message := decoded["message"].(map[string]any)
	if _, ok := message["notification"]; ok {
		t.Fatalf("a ring is a data message: %s", body)
	}
	android := message["android"].(map[string]any)
	if android["priority"] != "high" || android["ttl"] != "20s" {
		t.Fatalf("android %v", android)
	}
	var orbit map[string]any
	if err := json.Unmarshal([]byte(message["data"].(map[string]any)["orbit_call"].(string)), &orbit); err != nil ||
		orbit["kind"] != "ring" || orbit["call_id"] != ring.CallID.String() {
		t.Fatalf("orbit_call %v %v", orbit, err)
	}
	// A ring whose time is over is still kept a second; an end 30 s.
	ring.RingUntil = timestamp.Now().Int64() - 5_000
	if ttl := fcmCallMessage(ring).Message["android"].(map[string]any)["ttl"]; ttl != "1s" {
		t.Fatalf("late ring ttl %v", ttl)
	}
	ring.Kind = CallEnd
	if ttl := fcmCallMessage(ring).Message["android"].(map[string]any)["ttl"]; ttl != "30s" {
		t.Fatalf("end ttl %v", ttl)
	}
}

func TestDeclineTokenOfOtherUserRefused(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		call, ada, bea := id.New(), id.New(), id.New()
		// Without an app key there are no tokens, and none is taken.
		if _, ok := f.push.DeclineToken(call, ada); ok {
			t.Fatal("a token without an app key")
		}
		if f.push.CheckDeclineToken(call, ada, "") {
			t.Fatal("an empty token passed without an app key")
		}
		f.push.SetCallDecline("https://orbit.test/", [32]byte{9})
		// The first key set stays.
		f.push.SetCallDecline("https://other.test", [32]byte{8})
		token, ok := f.push.DeclineToken(call, ada)
		if !ok || len(token) != 43 || strings.ContainsAny(token, "+/=") {
			t.Fatalf("token %q", token)
		}
		if !f.push.CheckDeclineToken(call, ada, token) {
			t.Fatal("the token does not decline its own ring")
		}
		for name, check := range map[string]bool{
			"another user": f.push.CheckDeclineToken(call, bea, token),
			"another call": f.push.CheckDeclineToken(id.New(), ada, token),
			"cut":          f.push.CheckDeclineToken(call, ada, token[:42]),
			"empty":        f.push.CheckDeclineToken(call, ada, ""),
			"other":        f.push.CheckDeclineToken(call, ada, strings.Repeat("x", 43)),
		} {
			if check {
				t.Errorf("%s: passed", name)
			}
		}
	})
}

// callFixture is a fixture with the chat routes too, and the ring hooks wired as the server wires them.
func callFixture(t *testing.T, database *db.Database) *fixture {
	t.Helper()
	f := newFixture(t, database)
	key := [32]byte{7}
	chat.Register(f.router, session.NewAuthenticator(database, session.SecureCookies()), chat.NewStore(database),
		chat.Services{PublicOrigin: "https://orbit.test", AppKey: &key, Development: true})
	f.push.SetCallDecline("https://orbit.test", key)
	// Calls are off until the root user turns them on.
	f.exec("UPDATE instance_settings SET calls_enabled = 1 WHERE id = 1")
	ring, stop, check := chat.RingCall, chat.StopRing, chat.CheckRingToken
	HookCalls()
	t.Cleanup(func() { chat.RingCall, chat.StopRing, chat.CheckRingToken = ring, stop, check })
	return f
}

func (f *fixture) wsPath(rest string) string {
	return "/api/v1/workspaces/" + f.ws.String() + rest
}

func (f *fixture) must(status int, method, path, token string, body any) map[string]any {
	f.t.Helper()
	got, decoded := f.call(method, path, token, body)
	if got != status {
		f.t.Fatalf("%s %s: %d %v", method, path, got, decoded)
	}
	result, _ := decoded.(map[string]any)
	// A chat write answers with its result and the events it made.
	if inner, ok := result["result"].(map[string]any); ok {
		return inner
	}
	return result
}

func (f *fixture) dm(token string, with ...id.ID) string {
	f.t.Helper()
	ids := []string{}
	for _, userID := range with {
		ids = append(ids, userID.String())
	}
	return f.must(200, "POST", f.wsPath("/chat/dms"), token, map[string]any{"user_ids": ids})["id"].(string)
}

func (f *fixture) join(token, conversation, device string) map[string]any {
	f.t.Helper()
	return f.must(200, "POST", f.wsPath("/chat/conversations/"+conversation+"/call"), token,
		map[string]any{"device_id": device, "video": false})
}

func callIDOf(joined map[string]any) string { return joined["call"].(map[string]any)["id"].(string) }

func (f *fixture) leave(token string, joined map[string]any) {
	f.t.Helper()
	f.must(200, "POST", f.wsPath("/chat/calls/"+callIDOf(joined)+"/leave"), token,
		map[string]any{"participant_id": joined["participant_id"]})
}

// ringFrame is the call.ring signal a tab got, waiting up to 2 s for it.
func ringFrame(t *testing.T, tab *live.Attached) map[string]any {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case frame := <-tab.Frames:
			var decoded map[string]any
			_ = json.Unmarshal([]byte(frame.Text), &decoded)
			if event, _ := decoded["event"].(map[string]any); decoded["topic"] == "call" && event["type"] == "call.ring" {
				return event
			}
		case <-deadline:
			t.Fatal("no call.ring")
			return nil
		}
	}
}

func TestADmCallRingsTheInviteesIphoneAndItsStopEndsItThere(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := callFixture(t, database)
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		bea, beaTok := f.member("bea")
		f.registerVoip(beaTok, strings.Repeat("ab", 32))
		dm := f.dm(f.ownerTok, bea)
		tab := live.Of(database).Connect(f.ws, bea, false, live.DefaultStatus())
		started := f.join(f.ownerTok, dm, "a")
		if ring := ringFrame(t, tab); ring["system"] != true {
			t.Fatalf("bea's iPhone rings: her app keeps its in-app ring quiet: %v", ring)
		}
		sent := waitApns(phones)
		if len(sent) != 1 {
			t.Fatalf("sent %d", len(sent))
		}
		orbit := orbitOf(t, sent[0])
		if orbit["kind"] != "ring" || orbit["call_id"] != callIDOf(started) || orbit["conversation_id"] != dm ||
			orbit["caller"] != "Owner" || orbit["title"] != "Owner" || orbit["video"] != false {
			t.Fatalf("ring %v", orbit)
		}
		if _, ok := orbit["reason"]; ok {
			t.Fatal("a ring has a reason")
		}
		// The caller hangs up: Bea's iPhone ends the call screen.
		f.leave(f.ownerTok, started)
		sent = waitApns(phones)
		if len(sent) != 1 {
			t.Fatalf("ends %d", len(sent))
		}
		if orbit := orbitOf(t, sent[0]); orbit["kind"] != "end" || orbit["call_id"] != callIDOf(started) ||
			orbit["reason"] != "ended" {
			t.Fatalf("end %v", orbit)
		}
	})
}

func TestARingAnsweredOnAnotherDeviceEndsOnTheIphoneAsAnsweredElsewhere(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := callFixture(t, database)
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		bea, beaTok := f.member("bea")
		f.registerVoip(beaTok, strings.Repeat("ab", 32))
		dm := f.dm(f.ownerTok, bea)
		f.join(f.ownerTok, dm, "a")
		if n := len(waitApns(phones)); n != 1 {
			t.Fatalf("rings %d", n)
		}
		// Bea answers in a browser.
		f.join(beaTok, dm, "browser")
		sent := waitApns(phones)
		if len(sent) != 1 || orbitOf(t, sent[0])["reason"] != "answered" {
			t.Fatalf("end %v", sent)
		}
	})
}

func TestThePhoneThatDeclinedGetsNoEndAndAPhoneThatNeverRangNoneEither(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := callFixture(t, database)
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		bea, beaTok := f.member("bea")
		f.registerVoip(beaTok, strings.Repeat("ab", 32))
		dm := f.dm(f.ownerTok, bea)
		started := f.join(f.ownerTok, dm, "a")
		if n := len(waitApns(phones)); n != 1 {
			t.Fatalf("rings %d", n)
		}
		// Bea declines on the call screen of that iPhone (its session): it ended the call itself.
		f.must(200, "POST", f.wsPath("/chat/calls/"+callIDOf(started)+"/decline"), beaTok, nil)
		if n := len(waitApns(phones)); n != 0 {
			t.Fatalf("the phone that declined got %d", n)
		}
		// Calls off: a ring sends nothing, and so does its end.
		prefs := map[string]any{"direct_messages": true, "chat_mentions": true, "thread_replies": true,
			"channel_messages": true, "task_assigned": true, "mentions": true, "calls": false}
		f.must(200, "PUT", "/api/v1/notification-preferences", beaTok, prefs)
		started = f.join(f.ownerTok, dm, "a")
		f.leave(f.ownerTok, started)
		if n := len(waitApns(phones)); n != 0 {
			t.Fatalf("calls off got %d", n)
		}
	})
}

func TestWithoutAVoipPhoneOrWithCallsOffTheInAppRingStays(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := callFixture(t, database)
		phones := &fakePhones{}
		f.push.SetApnsSender(phones)
		bea, beaTok := f.member("bea")
		dm := f.dm(f.ownerTok, bea)
		tab := live.Of(database).Connect(f.ws, bea, false, live.DefaultStatus())
		started := f.join(f.ownerTok, dm, "a")
		if ring := ringFrame(t, tab); ring["system"] != false {
			t.Fatalf("ring %v", ring)
		}
		f.leave(f.ownerTok, started)
		// A phone, but calls turned off.
		f.registerVoip(beaTok, strings.Repeat("cd", 32))
		prefs := map[string]any{"direct_messages": true, "chat_mentions": true, "thread_replies": true,
			"channel_messages": true, "task_assigned": true, "mentions": true, "calls": false}
		f.must(200, "PUT", "/api/v1/notification-preferences", beaTok, prefs)
		f.join(f.ownerTok, dm, "a")
		if ring := ringFrame(t, tab); ring["system"] != false {
			t.Fatalf("ring with calls off %v", ring)
		}
		if n := len(waitApns(phones)); n != 0 {
			t.Fatalf("phones got %d", n)
		}
	})
}

func TestADmCallRingsAnAndroidPhoneThatRingsAndNotAnOlderApp(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := callFixture(t, database)
		phones := &fakePhones{}
		f.push.SetFcmSender(fakeFcm{phones})
		bea, beaTok := f.member("bea")
		old := "old:APA91b" + strings.Repeat("a", 140)
		fresh := "new:APA91b" + strings.Repeat("b", 140)
		register := func(token string, rings *bool) {
			body := map[string]any{"token": token, "label": "Pixel"}
			if rings != nil {
				body["rings"] = *rings
			}
			f.must(200, "POST", "/api/v1/push/fcm", beaTok, body)
		}
		yes := true
		register(old, nil)
		register(fresh, &yes)
		// The app registers again without the field (alerts): the phone still rings.
		register(fresh, nil)
		dm := f.dm(f.ownerTok, bea)
		tab := live.Of(database).Connect(f.ws, bea, false, live.DefaultStatus())
		started := f.join(f.ownerTok, dm, "a")
		callID := callIDOf(started)
		if ring := ringFrame(t, tab); ring["system"] != true {
			t.Fatalf("bea's Android phone rings: %v", ring)
		}
		devices, sent := waitFcm(phones)
		if len(sent) != 1 || devices[0].Token != fresh {
			t.Fatalf("only the phone whose app rings: %v", devices)
		}
		message := sent[0]
		if _, ok := message["notification"]; ok {
			t.Fatal("not a data message")
		}
		android := message["android"].(map[string]any)
		ttl, _ := strconv.Atoi(strings.TrimSuffix(android["ttl"].(string), "s"))
		if android["priority"] != "high" || ttl < 1 || ttl > 30 {
			t.Fatalf("android %v", android)
		}
		var orbit map[string]any
		_ = json.Unmarshal([]byte(message["data"].(map[string]any)["orbit_call"].(string)), &orbit)
		if orbit["kind"] != "ring" || orbit["call_id"] != callID || orbit["title"] != "Owner" ||
			orbit["decline_url"] != "https://orbit.test/api/v1/call-rings/"+callID+"/decline" ||
			orbit["decline_user"] != bea.String() {
			t.Fatalf("orbit %v", orbit)
		}
		token := orbit["decline_token"].(string)

		// The phone declines from its call screen without the app: a wrong token, or Bea's token for another user,
		// fails.
		decline := func(user id.ID, token string) int {
			status, _ := f.call("POST", "/api/v1/call-rings/"+callID+"/decline", "",
				map[string]any{"user_id": user.String(), "token": token})
			return status
		}
		if status := decline(bea, strings.Repeat("x", 43)); status != http.StatusForbidden {
			t.Fatalf("wrong token: %d", status)
		}
		if status := decline(f.owner, token); status != http.StatusForbidden {
			t.Fatalf("another user's token: %d", status)
		}
		if _, list := f.call("GET", f.wsPath("/chat/calls"), f.ownerTok, nil); !strings.Contains(jsonText(list), callID) {
			t.Fatal("a refused token ended the call")
		}
		if status := decline(bea, token); status != http.StatusNoContent {
			t.Fatalf("decline: %d", status)
		}
		// A 1:1 call that its one invitee declined ends as missed; the phones get its end.
		_, list := f.call("GET", f.wsPath("/chat/calls"), f.ownerTok, nil)
		if strings.Contains(jsonText(list), callID) {
			t.Fatalf("the call is still open: %v", list)
		}
		_, ends := waitFcm(phones)
		if len(ends) != 1 {
			t.Fatalf("ends %v", ends)
		}
		orbit = nil
		_ = json.Unmarshal([]byte(ends[0]["data"].(map[string]any)["orbit_call"].(string)), &orbit)
		if orbit["kind"] != "end" || orbit["reason"] != "declined" {
			t.Fatalf("end %v", orbit)
		}
		if _, ok := orbit["decline_token"]; ok {
			t.Fatal("an end has a token")
		}
		// Again, now that the ring is over: nothing to do.
		if status := decline(bea, token); status != http.StatusNoContent {
			t.Fatalf("decline again: %d", status)
		}
	})
}
