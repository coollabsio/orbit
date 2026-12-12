package chat_test

// calls_test.go: voice and video calls (calls_api.rs): join, list, leave, flags, heartbeat, limits, Relay and
// P2P routing, the call row, the live call events and signals, and the sweeper.

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/calls/sfu"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// callWorld is newWorld with the call settings of instance_settings changed by sets ("calls_p2p_limit = 2", …).
func callWorld(t *testing.T, database *db.Database, sets ...string) (*world, user) {
	t.Helper()
	for _, set := range append([]string{"calls_enabled = 1"}, sets...) {
		c2Exec(t, database, "UPDATE instance_settings SET "+set+" WHERE id = 1")
	}
	return newWorld(t, database)
}

// withSfu makes this server run an SFU for database, as calls.sfu does when ORBIT_CALLS_SFU is on.
func withSfu(t *testing.T, database *db.Database) {
	t.Helper()
	sfu.Install(database, &sfu.SFU{})
	t.Cleanup(func() { sfu.Install(database, nil) })
}

// joinCall starts or joins the call of conversation from device: the CallJoinView.
func (u user) joinCall(conversation, device string) map[string]any {
	u.w.t.Helper()
	return result(u.must(http.StatusOK, "POST", "/chat/conversations/"+conversation+"/call",
		map[string]any{"device_id": device, "video": false}))
}

func (u user) tryJoin(conversation, device string) (int, any) {
	u.w.t.Helper()
	return u.call("POST", "/chat/conversations/"+conversation+"/call",
		map[string]any{"device_id": device, "video": false})
}

// rejoin is a device that was dropped from call coming back to it.
func (u user) rejoin(conversation, device string, call any) (int, any) {
	u.w.t.Helper()
	return u.call("POST", "/chat/conversations/"+conversation+"/call",
		map[string]any{"device_id": device, "video": false, "call_id": call})
}

// answer joins call from device, as an answer to its ring.
func (u user) answer(conversation, device string, call any) (int, any) {
	u.w.t.Helper()
	return u.call("POST", "/chat/conversations/"+conversation+"/call",
		map[string]any{"device_id": device, "video": false, "call_id": call, "answer": true})
}

func (u user) leaveCall(joined map[string]any) {
	u.w.t.Helper()
	u.must(http.StatusOK, "POST", "/chat/calls/"+callID(joined)+"/leave",
		map[string]any{"participant_id": joined["participant_id"]})
}

func (u user) calls() []map[string]any {
	u.w.t.Helper()
	status, decoded := u.call("GET", "/chat/calls", nil)
	if status != http.StatusOK {
		u.w.t.Fatalf("GET /chat/calls: %d %v", status, decoded)
	}
	list := []map[string]any{}
	for _, item := range decoded.([]any) {
		list = append(list, item.(map[string]any))
	}
	return list
}

func (u user) heartbeat(joined map[string]any) int {
	u.w.t.Helper()
	status, _ := u.call("POST", "/chat/calls/"+callID(joined)+"/participants/"+
		joined["participant_id"].(string)+"/heartbeat", nil)
	return status
}

func (u user) joinChannel(conversation string) {
	u.w.t.Helper()
	u.must(http.StatusOK, "POST", "/chat/conversations/"+conversation+"/join", nil)
}

// callRow is the chat row of the call in conversation.
func (u user) callRow(conversation string) map[string]any {
	u.w.t.Helper()
	page := u.must(http.StatusOK, "GET", "/chat/conversations/"+conversation+"/messages", nil)
	var rows []map[string]any
	for _, item := range page["items"].([]any) {
		if message := item.(map[string]any); message["call"] != nil {
			rows = append(rows, message)
		}
	}
	if len(rows) != 1 {
		u.w.t.Fatalf("want one call row: %v", page)
	}
	return rows[0]
}

func callID(joined map[string]any) string { return joined["call"].(map[string]any)["id"].(string) }

func callOf(joined map[string]any) map[string]any { return joined["call"].(map[string]any) }

// participantUsers is the user ids of a call's devices, in join order.
func participantUsers(call map[string]any) []string {
	out := []string{}
	for _, item := range call["participants"].([]any) {
		out = append(out, item.(map[string]any)["user_id"].(string))
	}
	return out
}

func participantIDs(call map[string]any) []string {
	out := []string{}
	for _, item := range call["participants"].([]any) {
		out = append(out, item.(map[string]any)["id"].(string))
	}
	return out
}

// callEvents is the chat events about calls that wait on the socket.
func callEvents(s *lvSock) []map[string]any {
	var out []map[string]any
	for _, frame := range s.rest() {
		if event := lvEvent(frame); frame["topic"] == "chat" && event != nil {
			if kind, _ := event["type"].(string); len(kind) > 5 && kind[:5] == "call." {
				out = append(out, event)
			}
		}
	}
	return out
}

// callFrames is the unkept signals on the call topic that wait on the socket.
func callFrames(s *lvSock) []map[string]any {
	var out []map[string]any
	for _, frame := range s.rest() {
		if frame["topic"] == "call" {
			out = append(out, lvEvent(frame))
		}
	}
	return out
}

func hasFrame(frames []map[string]any, match func(map[string]any) bool) bool {
	return slices.ContainsFunc(frames, match)
}

// sweepAfter sets a column of one row two minutes back, then runs one round of the call sweeper.
func sweepAfter(t *testing.T, database *db.Database, query, rowID string) {
	t.Helper()
	c2Exec(t, database, query, timestamp.Now().Int64()-120_000, rowID)
	if err := chat.SweepCalls(context.Background(), database); err != nil {
		t.Fatal(err)
	}
}

func TestStartAndJoinChannelCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		bea.joinChannel(general)
		beaSocket, _ := lvClient(bea)

		started := owner.joinCall(general, "owner-tab")
		if callOf(started)["conversation_id"] != general {
			t.Fatalf("started %v", started)
		}
		if got := participantUsers(callOf(started)); !slices.Equal(got, []string{owner.id.String()}) {
			t.Fatalf("participants %v", got)
		}
		if _, ok := started["participant_id"].(string); !ok {
			t.Fatalf("participant_id %v", started)
		}
		if num(started["limits"].(map[string]any), "p2p_limit") != 4 {
			t.Fatalf("limits %v", started["limits"])
		}
		if _, ok := started["ice_servers"].([]any); !ok {
			t.Fatalf("ice_servers %v", started)
		}
		events := callEvents(beaSocket)
		if len(events) != 1 || events[0]["type"] != "call.updated" ||
			!slices.Equal(participantUsers(events[0]["call"].(map[string]any)), []string{owner.id.String()}) {
			t.Fatalf("events %v", events)
		}

		joined := bea.joinCall(general, "bea-tab")
		if callID(joined) != callID(started) {
			t.Fatal("a second call")
		}
		if got := participantUsers(callOf(joined)); !slices.Equal(got, []string{owner.id.String(), bea.id.String()}) {
			t.Fatalf("participants %v", got)
		}
		listed := owner.calls()
		if len(listed) != 1 || len(participantUsers(listed[0])) != 2 {
			t.Fatalf("listed %v", listed)
		}
	})
}

func TestSimultaneousStartGivesOneCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		dm := owner.dm(bea)
		var first, second map[string]any
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); first = owner.joinCall(dm, "owner-tab") }()
		go func() { defer wg.Done(); second = bea.joinCall(dm, "bea-tab") }()
		wg.Wait()
		if callID(first) != callID(second) {
			t.Fatal("two calls")
		}
		listed := owner.calls()
		if len(listed) != 1 || len(participantUsers(listed[0])) != 2 {
			t.Fatalf("listed %v", listed)
		}
	})
}

func TestSecondDeviceReplacesFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database)
		general := a1General(owner)
		socket, _ := lvClient(owner)
		laptop := owner.joinCall(general, "laptop")
		callFrames(socket)
		phone := owner.joinCall(general, "phone")
		if callID(phone) != callID(laptop) || phone["participant_id"] == laptop["participant_id"] {
			t.Fatalf("phone %v laptop %v", phone, laptop)
		}
		if got := participantUsers(callOf(phone)); !slices.Equal(got, []string{owner.id.String()}) {
			t.Fatalf("participants %v", got)
		}
		frames := callFrames(socket)
		if !hasFrame(frames, func(f map[string]any) bool {
			return f["type"] == "call.replaced" && f["participant_id"] == laptop["participant_id"] &&
				f["call_id"] == callID(laptop)
		}) {
			t.Fatalf("frames %v", frames)
		}
	})
}

func TestJoiningSecondCallLeavesFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		dm := owner.dm(bea)
		first := owner.joinCall(general, "tab")
		second := owner.joinCall(dm, "tab")
		if callID(first) == callID(second) {
			t.Fatal("one call")
		}
		listed := owner.calls()
		if len(listed) != 1 || listed[0]["conversation_id"] != dm {
			t.Fatalf("the empty channel call ended: %v", listed)
		}
	})
}

// A device of the caller in a call of another workspace leaves that call first, with that workspace's events.
func TestJoiningACallInAnotherWorkspaceLeavesTheFirst(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		other := &world{t: t, database: database, server: w.server,
			workspace: testdb.Workspace(t, database, owner.id, "Other")}
		ownerThere := user{other, owner.id, owner.token}
		first := ownerThere.joinCall(a1General(ownerThere), "tab")
		second := owner.joinCall(a1General(owner), "tab")
		if callID(first) == callID(second) {
			t.Fatal("one call")
		}
		if listed := ownerThere.calls(); len(listed) != 0 {
			t.Fatalf("the call of the other workspace ended: %v", listed)
		}
		if listed := owner.calls(); len(listed) != 1 {
			t.Fatalf("listed %v", listed)
		}
	})
}

func TestNonMemberJoinsPublicChannelCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		cleo := w.join("cleo", "member")
		channel := owner.channel("design", "public", bea)
		owner.joinCall(channel, "owner-tab")
		joined := cleo.joinCall(channel, "cleo-tab")
		if len(participantUsers(callOf(joined))) != 2 {
			t.Fatalf("joined %v", joined)
		}
		var found map[string]any
		for _, conversation := range cleo.list("GET", "/chat/conversations") {
			if conversation["id"] == channel {
				found = conversation
			}
		}
		if found == nil {
			t.Fatal("cleo does not list the channel")
		}
		if !slices.Contains(found["member_ids"].([]any), any(cleo.id.String())) {
			t.Fatalf("cleo is not a member: %v", found)
		}
	})
}

func TestPrivateCallHiddenFromNonMembers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		cleo := w.join("cleo", "member")
		channel := owner.channel("secret", "private", bea)
		cleoSocket, _ := lvClient(cleo)
		owner.joinCall(channel, "owner-tab")
		if status, _ := cleo.tryJoin(channel, "cleo-tab"); status != http.StatusNotFound {
			t.Fatalf("status %d", status)
		}
		if events := callEvents(cleoSocket); len(events) != 0 {
			t.Fatalf("cleo got %v", events)
		}
		if len(cleo.calls()) != 0 || len(bea.calls()) != 1 {
			t.Fatal("listed calls")
		}
	})
}

func TestCallFullAtP2PLimit(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database, "calls_p2p_limit = 2")
		bea := w.join("bea", "member")
		cleo := w.join("cleo", "member")
		general := a1General(owner)
		owner.joinCall(general, "a")
		bea.joinCall(general, "b")
		if status, body := cleo.tryJoin(general, "c"); status != http.StatusConflict {
			t.Fatalf("status %d %v", status, body)
		}
	})
}

func TestOnlyTheOwnerOfADeviceMakesItLeave(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		joined := owner.joinCall(general, "a")
		if status, _ := bea.call("POST", "/chat/calls/"+callID(joined)+"/leave",
			map[string]any{"participant_id": joined["participant_id"]}); status != http.StatusNotFound {
			t.Fatalf("status %d", status)
		}
		if len(owner.calls()) != 1 {
			t.Fatal("the call ended")
		}
		// Leaving twice changes nothing.
		owner.leaveCall(joined)
		owner.leaveCall(joined)
	})
}

func TestLastLeaveEndsCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		bea.joinChannel(general)
		a := owner.joinCall(general, "a")
		b := bea.joinCall(general, "b")
		socket, _ := lvClient(bea)
		owner.leaveCall(a)
		if events := callEvents(socket); len(events) == 0 || events[len(events)-1]["type"] != "call.updated" {
			t.Fatalf("events %v", events)
		}
		bea.leaveCall(b)
		events := callEvents(socket)
		if len(events) == 0 || events[len(events)-1]["type"] != "call.ended" ||
			events[len(events)-1]["call_id"] != callID(a) || events[len(events)-1]["conversation_id"] != general {
			t.Fatalf("events %v", events)
		}
		if len(owner.calls()) != 0 {
			t.Fatal("still open")
		}
		if c2Count(t, database, "SELECT COUNT(*) FROM calls WHERE id = $1 AND ended_at IS NOT NULL", callID(a)) != 1 {
			t.Fatal("not ended")
		}
	})
}

func TestCallsDisabled(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database, "calls_enabled = 0")
		if status, _ := owner.tryJoin(a1General(owner), "a"); status != http.StatusForbidden {
			t.Fatalf("status %d", status)
		}
	})
}

func TestDmCallRingsAndAcceptStopsRing(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		dm := owner.dm(bea)
		beaSocket, _ := lvClient(bea)
		started := owner.joinCall(dm, "a")
		frames := callFrames(beaSocket)
		i := slices.IndexFunc(frames, func(f map[string]any) bool { return f["type"] == "call.ring" })
		if i < 0 {
			t.Fatalf("no ring: %v", frames)
		}
		ring := frames[i]
		if ring["call"].(map[string]any)["id"] != callID(started) || ring["from"] != owner.id.String() ||
			ring["workspace_id"] != w.workspace.String() || ring["to"] != bea.id.String() || ring["system"] != false {
			t.Fatalf("ring %v", ring)
		}
		invites := callOf(started)["invites"].([]any)
		if len(invites) != 1 || invites[0].(map[string]any)["state"] != "ringing" {
			t.Fatalf("invites %v", invites)
		}

		joined := bea.joinCall(dm, "b")
		if callOf(joined)["invites"].([]any)[0].(map[string]any)["state"] != "joined" {
			t.Fatalf("invites %v", callOf(joined)["invites"])
		}
		frames = callFrames(beaSocket)
		if !hasFrame(frames, func(f map[string]any) bool {
			return f["type"] == "call.ring.stop" && f["call_id"] == callID(started)
		}) {
			t.Fatalf("frames %v", frames)
		}
	})
}

func TestRingTimeoutEnds1to1AsMissed(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		dm := owner.dm(bea)
		started := owner.joinCall(dm, "a")
		beaSocket, _ := lvClient(bea)
		sweepAfter(t, database, "UPDATE calls SET ring_until = $1 WHERE id = $2", callID(started))
		if len(owner.calls()) != 0 {
			t.Fatal("still open")
		}
		row := owner.callRow(dm)
		if row["call"].(map[string]any)["missed"] != true || row["body"] != "Missed call" {
			t.Fatalf("row %v", row)
		}
		if !hasFrame(callFrames(beaSocket), func(f map[string]any) bool { return f["type"] == "call.ring.stop" }) {
			t.Fatal("no ring stop")
		}
	})
}

func TestChannelCallPostsOneRowUpdatedOnEnd(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		owner.joinCall(general, "laptop")
		b := bea.joinCall(general, "b")
		// The owner moves to another device: still one person.
		a := owner.joinCall(general, "phone")
		row := owner.callRow(general)
		if row["body"] != "started a call" || row["call"].(map[string]any)["ended_at"] != nil ||
			row["call"].(map[string]any)["call_id"] != callID(a) {
			t.Fatalf("row %v", row)
		}
		owner.leaveCall(a)
		bea.leaveCall(b)
		row = owner.callRow(general)
		summary := row["call"].(map[string]any)
		if num(summary, "participant_count") != 2 || summary["missed"] != false || summary["ended_at"] == nil ||
			row["body"] != "Call ended" {
			t.Fatalf("row %v", row)
		}
		if status, _ := owner.call("PATCH", "/chat/messages/"+row["id"].(string),
			map[string]any{"body": "edited"}); status != http.StatusForbidden {
			t.Fatalf("a call row was edited: %d", status)
		}
	})
}

// The others count the call row as unread, so a missed call shows.
func TestTheCallRowIsUnreadForTheOthers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		dm := owner.dm(bea)
		owner.joinCall(dm, "a")
		if num(bea.state(dm), "unread_count") != 1 || num(owner.state(dm), "unread_count") != 0 {
			t.Fatalf("bea %v owner %v", bea.state(dm), owner.state(dm))
		}
		assertCountersExact(t, database, "after the call row")
	})
}

func TestStaleParticipantRemovedAfter30s(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		owner.joinCall(general, "a")
		b := bea.joinCall(general, "b")
		if bea.heartbeat(b) != http.StatusNoContent {
			t.Fatal("heartbeat")
		}
		sweepAfter(t, database, "UPDATE call_participants SET last_seen_at = $1 WHERE id = $2",
			b["participant_id"].(string))
		open := owner.calls()
		if len(open) != 1 || !slices.Equal(participantUsers(open[0]), []string{owner.id.String()}) {
			t.Fatalf("open %v", open)
		}
		if bea.heartbeat(b) != http.StatusNotFound {
			t.Fatal("a dropped device learns it from its heartbeat")
		}
	})
}

// A call that nobody is in any more (a device's leave was lost with its server) ends at the next sweep.
func TestEmptyCallEndsAtTheNextSweep(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database)
		general := a1General(owner)
		a := owner.joinCall(general, "a")
		sweepAfter(t, database, "UPDATE call_participants SET left_at = $1 WHERE id = $2", a["participant_id"].(string))
		if len(owner.calls()) != 0 {
			t.Fatal("still open")
		}
		if owner.callRow(general)["body"] != "Call ended" {
			t.Fatal("row")
		}
	})
}

func TestRemovedMemberLeavesCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		channel := owner.channel("secret", "private", bea)
		owner.joinCall(channel, "a")
		bea.joinCall(channel, "b")
		owner.must(http.StatusOK, "DELETE", "/chat/conversations/"+channel+"/members/"+bea.id.String(), nil)
		open := owner.calls()
		if len(open) != 1 || !slices.Equal(participantUsers(open[0]), []string{owner.id.String()}) {
			t.Fatalf("open %v", open)
		}
	})
}

func TestRemovedWorkspaceMemberLeavesCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		bea.joinChannel(general)
		owner.joinCall(general, "a")
		b := bea.joinCall(general, "b")
		c2Exec(t, database, "DELETE FROM memberships WHERE user_id = $1", bea.id)
		if bea.heartbeat(b) != http.StatusNotFound {
			t.Fatal("a heartbeat after the removal")
		}
		if err := chat.SweepCalls(context.Background(), database); err != nil {
			t.Fatal(err)
		}
		open := owner.calls()
		if len(open) != 1 || !slices.Equal(participantUsers(open[0]), []string{owner.id.String()}) {
			t.Fatalf("the sweeper drops the removed member: %v", open)
		}
	})
}

func TestSameDeviceRejoinIsANewParticipant(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		bea.joinChannel(general)
		first := owner.joinCall(general, "tab")
		bea.joinCall(general, "b")
		beaSocket, _ := lvClient(bea)
		again := owner.joinCall(general, "tab")
		if callID(again) != callID(first) || again["participant_id"] == first["participant_id"] {
			t.Fatal("a reloaded tab gets a fresh participant in the same call")
		}
		events := callEvents(beaSocket)
		if len(events) == 0 {
			t.Fatal("the others do not learn of it")
		}
		ids := participantIDs(events[len(events)-1]["call"].(map[string]any))
		if !slices.Contains(ids, again["participant_id"].(string)) || slices.Contains(ids, first["participant_id"].(string)) {
			t.Fatalf("participants %v", ids)
		}
	})
}

func TestStartingCallsIsRateLimited(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		dm := owner.dm(bea)
		for range 10 {
			owner.leaveCall(owner.joinCall(dm, "a"))
		}
		if status, body := owner.tryJoin(dm, "a"); status != http.StatusConflict {
			t.Fatalf("the 11th call in a minute: %d %v", status, body)
		}
		// Joining a call that someone else started is not limited.
		other := bea.joinCall(dm, "b")
		if status, _ := owner.tryJoin(dm, "a"); status != http.StatusOK {
			t.Fatalf("status %d", status)
		}
		bea.leaveCall(other)
	})
}

func TestCallFlagsChangeTheDeviceAndTellTheOthers(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		bea.joinChannel(general)
		a := owner.joinCall(general, "a")
		b := bea.joinCall(general, "b")
		socket, _ := lvClient(bea)
		path := "/chat/calls/" + callID(a) + "/participants/" + a["participant_id"].(string)
		owner.must(http.StatusOK, "PATCH", path, map[string]any{"muted": true, "camera": true})
		owner.must(http.StatusOK, "PATCH", path, map[string]any{"screen": true})
		events := callEvents(socket)
		if len(events) != 2 {
			t.Fatalf("events %v", events)
		}
		device := events[1]["call"].(map[string]any)["participants"].([]any)[0].(map[string]any)
		if device["muted"] != true || device["camera"] != true || device["screen"] != true || device["deafened"] != false {
			t.Fatalf("device %v", device)
		}
		// Only the device's owner changes it.
		if status, _ := bea.call("PATCH", path, map[string]any{"muted": false}); status != http.StatusNotFound {
			t.Fatalf("status %d", status)
		}
		if status, _ := bea.call("PATCH", "/chat/calls/"+callID(b)+"/participants/"+b["participant_id"].(string),
			map[string]any{"muted": "yes"}); status != http.StatusBadRequest {
			t.Fatalf("status %d", status)
		}
	})
}

func TestRelayCallsStartOnTheSfu(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database, "calls_route = 'relay'")
		withSfu(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		if callOf(joined)["route"] != "sfu" {
			t.Fatalf("route %v", callOf(joined)["route"])
		}
		node := c2Strings(t, database, "SELECT sfu_node FROM calls WHERE id = $1", callID(joined))
		if len(node) != 1 || node[0] != cluster.Of(database).Server() {
			t.Fatalf("sfu_node %v", node)
		}
	})
}

// Without an SFU on this server, Relay mode keeps a call peer to peer.
func TestRelayWithoutAnSfuStaysPeerToPeer(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database, "calls_route = 'relay'")
		if route := callOf(owner.joinCall(a1General(owner), "a"))["route"]; route != "p2p" {
			t.Fatalf("route %v", route)
		}
	})
}

func TestP2PCallMovesToTheSfuPastItsLimit(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database, "calls_p2p_limit = 2")
		withSfu(t, database)
		bea := w.join("bea", "member")
		cleo := w.join("cleo", "member")
		general := a1General(owner)
		bea.joinChannel(general)
		first := owner.joinCall(general, "a")
		if callOf(first)["route"] != "p2p" {
			t.Fatalf("route %v", callOf(first)["route"])
		}
		bea.joinCall(general, "b")
		beaSocket, _ := lvClient(bea)
		third := cleo.joinCall(general, "c")
		if callOf(third)["route"] != "sfu" || num(callOf(third), "sfu_epoch") != 1 {
			t.Fatalf("call %v", callOf(third))
		}
		events := callEvents(beaSocket)
		if len(events) == 0 || events[len(events)-1]["call"].(map[string]any)["route"] != "sfu" {
			t.Fatalf("the others learn of the move: %v", events)
		}
	})
}

func TestSfuCallIsFullAtItsMostPeople(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database, "calls_p2p_limit = 2", "calls_max_people = 3")
		withSfu(t, database)
		general := a1General(owner)
		for _, name := range []string{"b", "c"} {
			w.join(name, "member").joinCall(general, name)
		}
		owner.joinCall(general, "a")
		if status, _ := w.join("dana", "member").tryJoin(general, "d"); status != http.StatusConflict {
			t.Fatalf("status %d", status)
		}
	})
}

// An SFU call whose node stopped moves to this server's SFU when a device joins: the devices reconnect on the new
// epoch. A call on a live node stays there.
func TestAJoinMovesACallOffAStoppedSfu(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database, "calls_route = 'relay'")
		withSfu(t, database)
		general := a1General(owner)
		first := owner.joinCall(general, "a")
		c2Exec(t, database, "UPDATE calls SET sfu_node = 'stopped' WHERE id = $1", callID(first))
		joined := w.join("bea", "member").joinCall(general, "b")
		if num(callOf(joined), "sfu_epoch") != 1 {
			t.Fatalf("call %v", callOf(joined))
		}
		node := c2Strings(t, database, "SELECT sfu_node FROM calls WHERE id = $1", callID(first))
		if node[0] != cluster.Of(database).Server() {
			t.Fatalf("sfu_node %v", node)
		}
		cleo := w.join("cleo", "member").joinCall(general, "c")
		if num(callOf(cleo), "sfu_epoch") != 1 {
			t.Fatalf("a call on a live node moved: %v", callOf(cleo))
		}
	})
}

func TestADroppedDeviceComesBackToItsCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		joined := owner.joinCall(general, "tab")
		bea.joinCall(general, "b")
		owner.leaveCall(joined)
		status, back := owner.rejoin(general, "tab", callID(joined))
		if status != http.StatusOK {
			t.Fatalf("status %d %v", status, back)
		}
		again := result(back.(map[string]any))
		if callID(again) != callID(joined) || again["participant_id"] == joined["participant_id"] {
			t.Fatalf("back %v", again)
		}
	})
}

func TestADroppedDeviceNeverStartsANewCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		dm := owner.dm(bea)
		joined := owner.joinCall(dm, "tab")
		owner.leaveCall(joined)
		if status, _ := owner.rejoin(dm, "tab", callID(joined)); status != http.StatusNotFound {
			t.Fatalf("the call ended: %d", status)
		}
		if len(owner.calls()) != 0 {
			t.Fatal("and nobody rings")
		}
		// Another call of the conversation is not the one it was in, either.
		bea.joinCall(dm, "b")
		if status, _ := owner.rejoin(dm, "tab", callID(joined)); status != http.StatusNotFound {
			t.Fatalf("status %d", status)
		}
	})
}

func TestALateAnswerNeverStartsANewCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		dm := owner.dm(bea)
		started := owner.joinCall(dm, "a")
		owner.leaveCall(started)
		if status, _ := bea.answer(dm, "b", callID(started)); status != http.StatusNotFound {
			t.Fatalf("the call ended: %d", status)
		}
		if len(owner.calls()) != 0 {
			t.Fatal("a new call started")
		}
		if status, _ := bea.call("POST", "/chat/conversations/"+dm+"/call",
			map[string]any{"device_id": "b", "answer": true}); status != http.StatusUnprocessableEntity {
			t.Fatalf("an answer without call_id: %d", status)
		}
	})
}

func TestAnAnswerTakesTheUserFromAnotherDevice(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		bea.joinCall(general, "bea-phone")
		started := owner.joinCall(owner.dm(bea), "a")
		status, body := bea.answer(owner.dm(bea), "bea-laptop", callID(started))
		if status != http.StatusOK {
			t.Fatalf("status %d %v", status, body)
		}
		for _, call := range bea.calls() {
			if call["conversation_id"] == general && len(participantIDs(call)) != 0 {
				t.Fatalf("still in the channel call: %v", call)
			}
		}
	})
}

func TestADeletedCallRowShowsAsDeleted(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		joined := owner.joinCall(general, "a")
		row := owner.callRow(general)
		bea.send(general, "a reply", map[string]any{"thread_root_id": row["id"]})
		owner.leaveCall(joined)
		owner.must(http.StatusOK, "DELETE", "/chat/messages/"+row["id"].(string), nil)
		page := owner.must(http.StatusOK, "GET", "/chat/conversations/"+general+"/messages", nil)
		for _, item := range page["items"].([]any) {
			if message := item.(map[string]any); message["id"] == row["id"] {
				if message["deleted"] != true || message["call"] != nil {
					t.Fatalf("row %v", message)
				}
				return
			}
		}
		t.Fatalf("the deleted root with a reply is gone: %v", page)
	})
}

func TestADroppedDeviceDoesNotTakeTheCallFromAnotherDevice(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database)
		general := a1General(owner)
		laptop := owner.joinCall(general, "laptop")
		phone := owner.joinCall(general, "phone")
		if status, _ := owner.rejoin(general, "laptop", callID(laptop)); status != http.StatusConflict {
			t.Fatalf("status %d", status)
		}
		listed := owner.calls()
		if participantIDs(listed[0])[0] != phone["participant_id"] {
			t.Fatalf("listed %v", listed)
		}
	})
}

func TestADeviceIDIsCheckedAndBodiesAreStrict(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database)
		general := a1General(owner)
		for _, device := range []string{"", "   ", fmt.Sprintf("%065d", 0)} {
			if status, _ := owner.tryJoin(general, device); status != http.StatusUnprocessableEntity {
				t.Fatalf("device %q: %d", device, status)
			}
		}
		if status, _ := owner.call("POST", "/chat/conversations/"+general+"/call",
			map[string]any{"device_id": "a", "extra": 1}); status != http.StatusBadRequest {
			t.Fatalf("unknown field: %d", status)
		}
		if status, _ := owner.rejoin(general, "a", "not-an-id"); status != http.StatusUnprocessableEntity {
			t.Fatalf("call_id: %d", status)
		}
	})
}

// A guest reaches only the calls of its own conversations (guest_access.rs): it lists none of #general's, and
// every call route that names #general's call or a device in it refuses it.
func TestAGuestReachesOnlyCallsOfItsConversations(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database)
		admin := w.join("admin", "admin")
		guest := w.join("guest", "guest")
		general := a1General(owner)
		a := admin.joinCall(general, "admin-tab")
		owner.joinCall(general, "owner-tab")
		if listed := guest.calls(); len(listed) != 0 {
			t.Fatalf("the guest lists %v", listed)
		}
		participant := a["participant_id"].(string)
		call := callID(a)
		for _, request := range []struct {
			method, path string
			body         any
		}{
			{"POST", "/chat/conversations/" + general + "/call", map[string]any{"device_id": "guest"}},
			{"POST", "/chat/calls/" + call + "/leave", map[string]any{"participant_id": participant}},
			{"PATCH", "/chat/calls/" + call + "/participants/" + participant, map[string]any{"muted": true}},
			{"POST", "/chat/calls/" + call + "/participants/" + participant + "/heartbeat", nil},
		} {
			if status, body := guest.call(request.method, request.path, request.body); status != http.StatusNotFound {
				t.Fatalf("%s %s: %d %v", request.method, request.path, status, body)
			}
		}
		if len(owner.calls()[0]["participants"].([]any)) != 2 {
			t.Fatal("the guest changed the call")
		}
		// In a channel of its own, the guest calls like anyone.
		channel := owner.channel("guests", "private", guest)
		if callOf(guest.joinCall(channel, "guest"))["conversation_id"] != channel {
			t.Fatal("the guest's call")
		}
		if listed := guest.calls(); len(listed) != 1 {
			t.Fatalf("the guest lists %v", listed)
		}
	})
}

// Review focus 1: on SQLite every write is BEGIN IMMEDIATE. Two users with two devices each join, heartbeat and
// leave from eight goroutines while the sweeper runs: no write fails, and each user ends with one open device.
func TestConcurrentJoinLeaveSweepOnSqlite(t *testing.T) {
	database := testdb.Sqlite(t) // it tests the contention of BEGIN IMMEDIATE, which only SQLite has
	w, owner := callWorld(t, database)
	bea := w.join("bea", "member")
	general := a1General(owner)
	bea.joinChannel(general)
	stop := make(chan struct{})
	sweeps := make(chan error, 1)
	go func() {
		for {
			select {
			case <-stop:
				sweeps <- nil
				return
			default:
			}
			if err := chat.SweepCalls(context.Background(), database); err != nil {
				sweeps <- err
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for _, u := range []user{owner, bea} {
		for _, device := range []string{"laptop", "phone"} {
			for g := range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range 6 {
						status, body := u.call("POST", "/chat/conversations/"+general+"/call",
							map[string]any{"device_id": device})
						if status != http.StatusOK {
							errs <- fmt.Sprintf("join %s: %d %v", device, status, body)
							return
						}
						joined := result(body.(map[string]any))
						path := "/chat/calls/" + callID(joined) + "/participants/" + joined["participant_id"].(string)
						// A replaced device gets 404 on its heartbeat; nothing else is allowed.
						if status, body := u.call("POST", path+"/heartbeat", nil); status != http.StatusNoContent &&
							status != http.StatusNotFound {
							errs <- fmt.Sprintf("heartbeat: %d %v", status, body)
						}
						if i < 5 && (i+g)%3 == 2 {
							if status, body := u.call("POST", "/chat/calls/"+callID(joined)+"/leave",
								map[string]any{"participant_id": joined["participant_id"]}); status != http.StatusOK {
								errs <- fmt.Sprintf("leave: %d %v", status, body)
							}
						}
					}
				}()
			}
		}
	}
	wg.Wait()
	close(stop)
	if err := <-sweeps; err != nil {
		t.Fatalf("sweep: %v", err)
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for _, u := range []user{owner, bea} {
		open := c2Count(t, database, "SELECT COUNT(*) FROM call_participants WHERE user_id = $1 AND left_at IS NULL", u.id)
		if open != 1 {
			t.Fatalf("%s has %d open devices, want the one that joined last", u.id, open)
		}
	}
	if open := c2Count(t, database, "SELECT COUNT(*) FROM calls WHERE ended_at IS NULL"); open != 1 {
		t.Fatalf("%d open calls", open)
	}
}
