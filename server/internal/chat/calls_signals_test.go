package chat_test

// calls_signals_test.go: the WebRTC signals between the devices of a call, and declining a ring (calls_api.rs).

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// twoInACall is owner and bea in #general's call, with bea's socket open: (a, b, bea's socket, call id).
func twoInACall(owner, bea user) (map[string]any, map[string]any, *lvSock, string) {
	owner.w.t.Helper()
	general := a1General(owner)
	bea.joinChannel(general)
	a := owner.joinCall(general, "a")
	b := bea.joinCall(general, "b")
	socket, _ := lvClient(bea)
	return a, b, socket, callID(a)
}

func (u user) signal(call string, from, to any, payload string) int {
	u.w.t.Helper()
	status, _ := u.call("POST", "/chat/calls/"+call+"/signals",
		map[string]any{"from": from, "to": to, "kind": "description", "payload": payload})
	return status
}

func (u user) storedSignals(call string, participant any, after string) (int, []map[string]any) {
	u.w.t.Helper()
	path := "/chat/calls/" + call + "/signals?participant_id=" + participant.(string)
	if after != "" {
		path += "&after=" + after
	}
	status, decoded := u.call("GET", path, nil)
	list := []map[string]any{}
	if items, ok := decoded.([]any); ok {
		for _, item := range items {
			list = append(list, item.(map[string]any))
		}
	}
	return status, list
}

func (u user) decline(call string) {
	u.w.t.Helper()
	u.must(http.StatusOK, "POST", "/chat/calls/"+call+"/decline", nil)
}

// stopRings records the StopRing calls (the push side of a ring stop) until the test ends.
type stoppedRing struct {
	call, user id.ID
	session    *id.ID
}

func stopRings(t *testing.T) func() []stoppedRing {
	t.Helper()
	var mu sync.Mutex
	var stopped []stoppedRing
	before := chat.StopRing
	chat.StopRing = func(ctx context.Context, database *db.Database, workspaceID, callID, userID id.ID, except *id.ID) {
		mu.Lock()
		defer mu.Unlock()
		stopped = append(stopped, stoppedRing{callID, userID, except})
	}
	t.Cleanup(func() { chat.StopRing = before })
	return func() []stoppedRing {
		mu.Lock()
		defer mu.Unlock()
		return append([]stoppedRing(nil), stopped...)
	}
}

func TestSignalReachesTargetDeviceOnly(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		cleo := w.join("cleo", "member")
		a, b, beaSocket, call := twoInACall(owner, bea)
		cleoSocket, _ := lvClient(cleo)
		ownerSocket, _ := lvClient(owner)
		if status := owner.signal(call, a["participant_id"], b["participant_id"], `{"sdp":"x"}`); status != http.StatusNoContent {
			t.Fatalf("status %d", status)
		}
		frames := callFrames(beaSocket)
		i := slices.IndexFunc(frames, func(f map[string]any) bool { return f["type"] == "call.signal" })
		if i < 0 {
			t.Fatalf("bea gets no signal: %v", frames)
		}
		signal := frames[i]
		inner := signal["signal"].(map[string]any)
		if signal["to"] != b["participant_id"] || signal["call_id"] != call || inner["from"] != a["participant_id"] ||
			inner["payload"] != `{"sdp":"x"}` || inner["kind"] != "description" {
			t.Fatalf("signal %v", signal)
		}
		if got := callFrames(cleoSocket); len(got) != 0 {
			t.Fatalf("cleo got %v", got)
		}
		if got := callFrames(ownerSocket); len(got) != 0 {
			t.Fatalf("the sender got %v", got)
		}
	})
}

// Review focus 2 (large_signal_sent_without_payload_and_fetched): a signal over InlineSignalBytes goes on the
// live socket without its payload, and the device reads it in full; one over 64 KiB is refused.
func TestLongSignalGoesWithoutPayload(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		a, b, beaSocket, call := twoInACall(owner, bea)
		long := strings.Repeat("x", chat.InlineSignalBytes+1000)
		if status := owner.signal(call, a["participant_id"], b["participant_id"], long); status != http.StatusNoContent {
			t.Fatalf("status %d", status)
		}
		frames := callFrames(beaSocket)
		i := slices.IndexFunc(frames, func(f map[string]any) bool { return f["type"] == "call.signal" })
		if i < 0 {
			t.Fatalf("no signal: %v", frames)
		}
		inner := frames[i]["signal"].(map[string]any)
		if payload, present := inner["payload"]; !present || payload != nil {
			t.Fatalf("the live signal carries %v", inner)
		}
		status, stored := bea.storedSignals(call, b["participant_id"], "")
		if status != http.StatusOK || len(stored) != 1 || len(stored[0]["payload"].(string)) != len(long) ||
			stored[0]["id"] != inner["id"] {
			t.Fatalf("stored %d %v", status, stored)
		}
		// One exactly at the limit still goes inline.
		exact := strings.Repeat("y", chat.InlineSignalBytes)
		owner.signal(call, a["participant_id"], b["participant_id"], exact)
		frames = callFrames(beaSocket)
		if len(frames) != 1 || frames[0]["signal"].(map[string]any)["payload"] != exact {
			t.Fatal("a signal at the limit is not inline")
		}
		if status := owner.signal(call, a["participant_id"], b["participant_id"], strings.Repeat("x", 70_000)); status != http.StatusUnprocessableEntity {
			t.Fatalf("too big: %d", status)
		}
	})
}

func TestSignalsAfterCursor(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		a, b, _, call := twoInACall(owner, bea)
		for _, payload := range []string{"1", "2", "3"} {
			owner.signal(call, a["participant_id"], b["participant_id"], payload)
		}
		_, all := bea.storedSignals(call, b["participant_id"], "")
		var payloads []string
		for _, signal := range all {
			payloads = append(payloads, signal["payload"].(string))
		}
		if !slices.Equal(payloads, []string{"1", "2", "3"}) {
			t.Fatalf("payloads %v", payloads)
		}
		_, after := bea.storedSignals(call, b["participant_id"], all[0]["id"].(string))
		if len(after) != 2 {
			t.Fatalf("after %v", after)
		}
		if status, _ := bea.storedSignals(call, b["participant_id"], "nope"); status != http.StatusUnprocessableEntity {
			t.Fatalf("a bad cursor: %d", status)
		}
	})
}

func TestCannotSignalOtherCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		cleo := w.join("cleo", "member")
		a, b, _, call := twoInACall(owner, bea)
		dm := cleo.dm(owner)
		other := cleo.joinCall(dm, "c")
		// From someone else's device, or to a device of another call.
		if status := owner.signal(call, b["participant_id"], a["participant_id"], "x"); status != http.StatusNotFound {
			t.Fatalf("from bea's device: %d", status)
		}
		if status := owner.signal(call, a["participant_id"], other["participant_id"], "x"); status != http.StatusNotFound {
			t.Fatalf("to another call: %d", status)
		}
		if status := cleo.signal(callID(other), other["participant_id"], b["participant_id"], "x"); status != http.StatusNotFound {
			t.Fatalf("into another call: %d", status)
		}
		status, _ := owner.call("POST", "/chat/calls/"+call+"/signals", map[string]any{"from": a["participant_id"],
			"to": b["participant_id"], "kind": "offer", "payload": "x"})
		if status != http.StatusUnprocessableEntity {
			t.Fatalf("a bad kind: %d", status)
		}
	})
}

func TestCannotReadOtherParticipantsSignals(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		a, b, _, call := twoInACall(owner, bea)
		owner.signal(call, a["participant_id"], b["participant_id"], "secret")
		if status, _ := owner.storedSignals(call, b["participant_id"], ""); status != http.StatusNotFound {
			t.Fatalf("status %d", status)
		}
	})
}

func TestOldSignalsDeletedAfter60s(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		a, b, _, call := twoInACall(owner, bea)
		owner.signal(call, a["participant_id"], b["participant_id"], "old")
		c2Exec(t, database, "UPDATE call_signals SET created_at = $1", timestamp.Now().Int64()-120_000)
		if err := chat.SweepCalls(context.Background(), database); err != nil {
			t.Fatal(err)
		}
		if _, stored := bea.storedSignals(call, b["participant_id"], ""); len(stored) != 0 {
			t.Fatalf("stored %v", stored)
		}
	})
}

func TestRemovedWorkspaceMemberCannotSignal(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		a, b, _, call := twoInACall(owner, bea)
		c2Exec(t, database, "DELETE FROM memberships WHERE user_id = $1", bea.id)
		if status := bea.signal(call, b["participant_id"], a["participant_id"], "x"); status != http.StatusNotFound {
			t.Fatalf("no signals after removal: %d", status)
		}
	})
}

func TestDmDeclineEndsCallAsMissed(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		stopped := stopRings(t)
		dm := owner.dm(bea)
		started := owner.joinCall(dm, "a")
		if owner.callRow(dm)["call"].(map[string]any)["ended_at"] != nil {
			t.Fatal("ended")
		}
		beaSocket, _ := lvClient(bea)
		bea.decline(callID(started))
		if len(owner.calls()) != 0 {
			t.Fatal("still open")
		}
		row := bea.callRow(dm)
		if row["call"].(map[string]any)["missed"] != true || row["call"].(map[string]any)["ended_at"] == nil ||
			row["body"] != "Missed call" {
			t.Fatalf("row %v", row)
		}
		if !hasFrame(callFrames(beaSocket), func(f map[string]any) bool {
			return f["type"] == "call.ring.stop" && f["call_id"] == callID(started)
		}) {
			t.Fatal("bea's tabs do not stop ringing")
		}
		// The push side stops the ring on bea's phones, except the phone (session) that declined.
		waitFor(t, func() bool { return len(stopped()) == 1 })
		stop := stopped()[0]
		if stop.user != bea.id || stop.call.String() != callID(started) || stop.session == nil {
			t.Fatalf("stopped %+v", stop)
		}
		// Declining again changes nothing.
		bea.decline(callID(started))
	})
}

func TestGroupDmContinuesAfterOneDecline(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		cleo := w.join("cleo", "member")
		dm := owner.dm(bea, cleo)
		started := owner.joinCall(dm, "a")
		bea.decline(callID(started))
		open := owner.calls()
		if len(open) != 1 {
			t.Fatalf("open %v", open)
		}
		states := map[string]string{}
		for _, invite := range open[0]["invites"].([]any) {
			states[invite.(map[string]any)["user_id"].(string)] = invite.(map[string]any)["state"].(string)
		}
		if states[bea.id.String()] != "declined" || states[cleo.id.String()] != "ringing" {
			t.Fatalf("states %v", states)
		}
		cleo.decline(callID(started))
		if len(owner.calls()) != 0 || owner.callRow(dm)["call"].(map[string]any)["missed"] != true {
			t.Fatal("the call did not end as missed")
		}
	})
}

// An Android phone declines a ring from its call screen while the app does not run: no session, a token that the
// ring push gave it for that user and call (decline_call_ring).
func TestARingIsDeclinedWithItsTokenWithoutASession(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		stopped := stopRings(t)
		before := chat.CheckRingToken
		chat.CheckRingToken = func(_ *db.Database, call, userID id.ID, token string) bool {
			return userID == bea.id && token == "bea-token-"+call.String()
		}
		t.Cleanup(func() { chat.CheckRingToken = before })
		dm := owner.dm(bea)
		started := owner.joinCall(dm, "a")
		call := callID(started)
		anonymous := user{w, id.ID{}, ""}
		decline := func(call, userID, token string) (int, any) {
			return anonymous.raw("POST", "/api/v1/call-rings/"+call+"/decline",
				map[string]any{"user_id": userID, "token": token})
		}
		for _, attempt := range [][3]string{
			{call, bea.id.String(), "wrong"},
			{call, owner.id.String(), "bea-token-" + call},
			{"not-an-id", bea.id.String(), "bea-token-" + call},
			{call, "not-an-id", "bea-token-" + call},
		} {
			status, body := decline(attempt[0], attempt[1], attempt[2])
			if status != http.StatusForbidden || body.(map[string]any)["code"] != "invalid_token" {
				t.Fatalf("%v: %d %v", attempt, status, body)
			}
		}
		if len(owner.calls()) != 1 {
			t.Fatal("a refused token stopped the ring")
		}
		other := id.New().String()
		chat.CheckRingToken = func(*db.Database, id.ID, id.ID, string) bool { return true }
		if status, body := decline(other, bea.id.String(), "x"); status != http.StatusNotFound ||
			body.(map[string]any)["code"] != "not_found" {
			t.Fatalf("an unknown call: %d %v", status, body)
		}
		chat.CheckRingToken = func(_ *db.Database, call, userID id.ID, token string) bool {
			return userID == bea.id && token == "bea-token-"+call.String()
		}
		if status, body := decline(call, bea.id.String(), "bea-token-"+call); status != http.StatusNoContent {
			t.Fatalf("%d %v", status, body)
		}
		if len(owner.calls()) != 0 {
			t.Fatal("a 1:1 call that its one invitee declined goes on")
		}
		waitFor(t, func() bool { return len(stopped()) == 1 })
		if stop := stopped()[0]; stop.user != bea.id || stop.session != nil {
			t.Fatalf("stopped %+v", stop)
		}
		// Again, now that the ring is over: nothing to do.
		if status, _ := decline(call, bea.id.String(), "bea-token-"+call); status != http.StatusNoContent {
			t.Fatalf("status %d", status)
		}
	})
}

// A guest reaches no signal or decline of #general's call (guest_access.rs).
func TestAGuestCannotSignalOrDeclineACallItCannotRead(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		admin := w.join("admin", "admin")
		guest := w.join("guest", "guest")
		general := a1General(owner)
		a := admin.joinCall(general, "admin-tab")
		o := owner.joinCall(general, "owner-tab")
		call := callID(a)
		for _, request := range []struct {
			method, path string
			body         any
		}{
			{"POST", "/chat/calls/" + call + "/signals", map[string]any{"from": a["participant_id"],
				"to": o["participant_id"], "kind": "candidate", "payload": "{}"}},
			{"GET", "/chat/calls/" + call + "/signals?participant_id=" + a["participant_id"].(string), nil},
			{"POST", "/chat/calls/" + call + "/decline", nil},
		} {
			if status, body := guest.call(request.method, request.path, request.body); status != http.StatusNotFound {
				t.Fatalf("%s %s: %d %v", request.method, request.path, status, body)
			}
		}
	})
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out")
}
