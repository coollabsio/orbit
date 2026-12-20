package live

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

func frames(a *Attached) []map[string]any {
	var out []map[string]any
	for {
		select {
		case f, ok := <-a.Frames:
			if !ok {
				return out
			}
			var v map[string]any
			if err := json.Unmarshal([]byte(f.Text), &v); err != nil {
				panic(err)
			}
			out = append(out, v)
		default:
			return out
		}
	}
}

func event(r Recipients, n int) NewEvent {
	return NewEvent{Recipients: r, Topic: "chat", Event: map[string]any{"n": n}}
}

func TestEventsReachTheirRecipientsOnlyAndAreKeptInOrder(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		hub := Of(database)
		workspace, ada, bob := id.New(), id.New(), id.New()
		adaTab := hub.Connect(workspace, ada, false, DefaultStatus())
		bobTab := hub.Connect(workspace, bob, false, DefaultStatus())
		hub.StartDelivery(ctx, workspace, 0)
		// Ada saw Bob come online; nobody is told about themselves.
		if got := frames(adaTab); len(got) != 1 || got[0]["event"].(map[string]any)["status"] != "online" {
			t.Fatalf("ada frames %v", got)
		}
		if got := frames(bobTab); len(got) != 0 {
			t.Fatalf("bob frames %v", got)
		}
		last, err := hub.Publish(ctx, workspace, []NewEvent{
			event(Workspace(), 1), event(Users(ada), 2), event(WorkspaceExcept(ada), 3)})
		if err != nil || last != 3 {
			t.Fatalf("publish %d %v", last, err)
		}
		seen := func(fs []map[string]any) [][2]float64 {
			var out [][2]float64
			for _, f := range fs {
				out = append(out, [2]float64{f["seq"].(float64), f["event"].(map[string]any)["n"].(float64)})
			}
			return out
		}
		if got := seen(frames(adaTab)); len(got) != 2 || got[0] != [2]float64{1, 1} || got[1] != [2]float64{2, 2} {
			t.Fatalf("ada saw %v", got)
		}
		if got := seen(frames(bobTab)); len(got) != 2 || got[0] != [2]float64{1, 1} || got[1] != [2]float64{3, 3} {
			t.Fatalf("bob saw %v", got)
		}
		kept, err := After(ctx, database.Pool(), workspace, 1)
		if err != nil || len(kept) != 2 || kept[0].Seq != 2 || kept[0].Recipients.Includes(bob, false) {
			t.Fatalf("kept %+v %v", kept, err)
		}
		// The kept frame has sorted keys.
		if kept[0].Frame != `{"event":{"n":2},"seq":2,"topic":"chat"}` {
			t.Fatalf("frame %s", kept[0].Frame)
		}
		oldest, newest, err := Range(ctx, database.Pool(), workspace)
		if err != nil || oldest != 1 || newest != 3 {
			t.Fatalf("range %d %d %v", oldest, newest, err)
		}
		if last, _ := hub.Publish(ctx, workspace, nil); last != 3 {
			t.Fatalf("no events: %d", last)
		}
	})
}

func TestOnlyTheNewestEventsAreKept(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		ctx := context.Background()
		workspace := id.New()
		batch := make([]NewEvent, BufferedEvents+1)
		for n := range batch {
			batch[n] = event(Workspace(), n)
		}
		if _, err := Of(database).Publish(ctx, workspace, batch); err != nil {
			t.Fatal(err)
		}
		if oldest, newest, _ := Range(ctx, database.Pool(), workspace); oldest != 2 || newest != 1001 {
			t.Fatalf("range %d %d", oldest, newest)
		}
	})
}

func TestAMemberGoesOfflineAfterTheDelayUnlessItConnectsAgain(t *testing.T) {
	database := testdb.Sqlite(t)
	hub := WithOfflineGrace(database, 40*time.Millisecond)
	workspace, ada, bob := id.New(), id.New(), id.New()
	adaTab := hub.Connect(workspace, ada, false, DefaultStatus())
	bobTab := hub.Connect(workspace, bob, false, DefaultStatus())
	frames(adaTab)
	// A reload: the connection closes and a new one opens inside the delay.
	hub.Disconnect(workspace, bobTab.ID, bob)
	bobTab = hub.Connect(workspace, bob, false, DefaultStatus())
	time.Sleep(80 * time.Millisecond)
	if got := frames(adaTab); len(got) != 0 || len(hub.Online(workspace)) != 2 {
		t.Fatalf("reload showed %v", got)
	}
	hub.Disconnect(workspace, bobTab.ID, bob)
	if len(hub.Online(workspace)) != 2 {
		t.Fatal("still online during the delay")
	}
	time.Sleep(80 * time.Millisecond)
	offline := frames(adaTab)
	if len(offline) != 1 {
		t.Fatalf("offline %v", offline)
	}
	want := `{"status":"offline","type":"presence","user_id":"` + bob.String() + `"}`
	if got, _ := json.Marshal(offline[0]["event"]); string(got) != want {
		t.Fatalf("offline event %s", got)
	}
	if online := hub.Online(workspace); len(online) != 1 || online[0] != ada {
		t.Fatalf("online %v", online)
	}
}

func TestTheOthersSeeTheStatusAMemberSetAndIdleOnlyWhenEveryTabIs(t *testing.T) {
	database := testdb.Sqlite(t)
	hub := Of(database)
	workspace, ada, bob := id.New(), id.New(), id.New()
	adaTab := hub.Connect(workspace, ada, false, DefaultStatus())
	lunch := "Lunch"
	status := func(p Presence) UserStatus { return UserStatus{Presence: p, Text: &lunch} }
	presence := func(a *Attached) []map[string]any {
		var out []map[string]any
		for _, f := range frames(a) {
			if e := f["event"].(map[string]any); e["type"] == "presence" {
				out = append(out, e)
			}
		}
		return out
	}
	// Invisible: Bob connects and nobody is told; the presence list does not have him.
	first := hub.Connect(workspace, bob, false, status(PresenceInvisible))
	if len(first.Presence) != 1 || len(presence(adaTab)) != 0 || len(hub.Online(workspace)) != 2 {
		t.Fatal("invisible member was shown")
	}
	hub.SetStatus(bob, status(PresenceDnd))
	if got := presence(adaTab); len(got) != 1 || got[0]["status"] != "dnd" || got[0]["text"] != "Lunch" {
		t.Fatalf("dnd %v", got)
	}
	hub.SetStatus(bob, status(PresenceDnd))
	if got := presence(adaTab); len(got) != 0 {
		t.Fatalf("same status again %v", got)
	}
	hub.SetStatus(bob, DefaultStatus())
	second := hub.Connect(workspace, bob, false, DefaultStatus())
	if got := presence(adaTab); got[0]["status"] != "online" {
		t.Fatalf("online %v", got)
	}
	hub.SetIdle(workspace, first.ID, bob, true)
	if got := presence(adaTab); len(got) != 0 {
		t.Fatalf("one idle tab %v", got)
	}
	hub.SetIdle(workspace, second.ID, bob, true)
	if got := presence(adaTab); got[0]["status"] != "idle" {
		t.Fatalf("all idle %v", got)
	}
	hub.SetIdle(workspace, second.ID, bob, false)
	if got := presence(adaTab); got[0]["status"] != "online" {
		t.Fatalf("input again %v", got)
	}
	hub.Disconnect(workspace, second.ID, bob)
	if got := presence(adaTab); got[0]["status"] != "idle" {
		t.Fatalf("tab with input closed %v", got)
	}
	own := 0
	for _, f := range frames(first) {
		if f["event"].(map[string]any)["type"] == "self" {
			own++
		}
	}
	if own != 3 {
		t.Fatalf("own tabs told %d times", own)
	}
}

func TestACustomStatusThatEndedIsNotShown(t *testing.T) {
	database := testdb.Sqlite(t)
	hub := Of(database)
	workspace, ada, bob := id.New(), id.New(), id.New()
	emoji, text := "🍜", "Lunch"
	end := timestamp.FromMillis(timestamp.Now().Int64() + 300)
	bobTab := hub.Connect(workspace, bob, false, UserStatus{Presence: PresenceOnline, Emoji: &emoji, Text: &text, ExpiresAt: &end})
	adaTab := hub.Connect(workspace, ada, false, DefaultStatus())
	bobIn := func(p []Shown) string {
		for _, s := range p {
			if s.UserID == bob {
				raw, _ := Canonical(s)
				return string(raw)
			}
		}
		return ""
	}
	if got := bobIn(adaTab.Presence); got == "" || !json.Valid([]byte(got)) || !strings.Contains(got, "Lunch") {
		t.Fatalf("presence %s", got)
	}
	time.Sleep(450 * time.Millisecond)
	later := hub.Connect(workspace, ada, false, DefaultStatus())
	want := `{"emoji":null,"expires_at":null,"status":"online","text":null,"user_id":"` + bob.String() + `"}`
	if got := bobIn(later.Presence); got != want {
		t.Fatalf("later presence %s", got)
	}
	hub.SetIdle(workspace, bobTab.ID, bob, true)
	events := frames(adaTab)
	if len(events) != 1 {
		t.Fatalf("events %v", events)
	}
	got, _ := Canonical(events[0]["event"])
	if string(got) != `{"emoji":null,"expires_at":null,"status":"idle","text":null,"type":"presence","user_id":"`+bob.String()+`"}` {
		t.Fatalf("idle event %s", got)
	}
}

func TestAConnectionThatIsSilentIsNotATabTheUserIsAt(t *testing.T) {
	database := testdb.Sqlite(t)
	hub := WithHeardWindow(database, 60*time.Millisecond)
	workspace, ada := id.New(), id.New()
	tab := hub.Connect(workspace, ada, false, DefaultStatus())
	atATab := func() bool { return hub.SignalUser(ada, true, "notify", map[string]any{}) }
	if !atATab() {
		t.Fatal("a new connection was heard from")
	}
	time.Sleep(120 * time.Millisecond)
	if atATab() {
		t.Fatal("a silent connection is a tab the user is at")
	}
	if len(frames(tab)) != 1 {
		t.Fatal("frames")
	}
	if !hub.SignalUser(ada, false, "notify", map[string]any{}) {
		t.Fatal("it still gets what is for every tab")
	}
	hub.Heard(workspace, tab.ID)
	if !atATab() || len(frames(tab)) != 2 {
		t.Fatal("heard again")
	}
}

func TestAnOldOfflineTimerDoesNotEndALaterDelay(t *testing.T) {
	database := testdb.Sqlite(t)
	hub := WithOfflineGrace(database, 200*time.Millisecond)
	workspace, ada := id.New(), id.New()
	first := hub.Connect(workspace, ada, false, DefaultStatus())
	hub.Disconnect(workspace, first.ID, ada)
	time.Sleep(120 * time.Millisecond)
	second := hub.Connect(workspace, ada, false, DefaultStatus())
	hub.Disconnect(workspace, second.ID, ada)
	time.Sleep(120 * time.Millisecond)
	if len(hub.Online(workspace)) != 1 {
		t.Fatal("the first timer ended the second delay")
	}
	time.Sleep(160 * time.Millisecond)
	if len(hub.Online(workspace)) != 0 {
		t.Fatal("still online")
	}
}

func TestAWriteLockLeavesNoEntryAndStillKeepsTheOrder(t *testing.T) {
	database := testdb.Sqlite(t)
	hub := Of(database)
	ctx := context.Background()
	for range 100 {
		unlock, _ := hub.WriteLock(ctx, id.New())
		unlock()
	}
	if n := hub.writeLocks.len(); n != 0 {
		t.Fatalf("%d locks left", n)
	}
	workspace := id.New()
	held, _ := hub.WriteLock(ctx, workspace)
	done := make(chan struct{})
	go func() {
		unlock, _ := hub.WriteLock(ctx, workspace)
		unlock()
		close(done)
	}()
	time.Sleep(40 * time.Millisecond)
	unlock, _ := hub.WriteLock(ctx, id.New())
	unlock()
	select {
	case <-done:
		t.Fatal("the first write still has the lock")
	default:
	}
	held()
	<-done
	if n := hub.writeLocks.len(); n != 0 {
		t.Fatalf("%d locks left", n)
	}
}

func TestAConnectionThatDoesNotReadIsDropped(t *testing.T) {
	database := testdb.Sqlite(t)
	hub := Of(database)
	ctx := context.Background()
	workspace, ada := id.New(), id.New()
	slow := hub.Connect(workspace, ada, false, DefaultStatus())
	hub.StartDelivery(ctx, workspace, 0)
	batch := make([]NewEvent, QueuedFrames+1)
	for n := range batch {
		batch[n] = event(Workspace(), n)
	}
	if _, err := hub.Publish(ctx, workspace, batch); err != nil {
		t.Fatal(err)
	}
	// frames stops at the closed queue: the socket ends and the client reconnects.
	if got := len(frames(slow)); got != QueuedFrames {
		t.Fatalf("%d frames", got)
	}
	if _, ok := <-slow.Frames; ok {
		t.Fatal("queue not closed")
	}
}

func TestATabHoldsTheNewestSignalsUntilTheyAreTakenAndTheUserIsActiveAtAnyTab(t *testing.T) {
	database := testdb.Sqlite(t) // the hub is in memory; the backend does not matter
	hub := Of(database)
	workspace, ada := id.New(), id.New()
	tab := hub.Connect(workspace, ada, false, DefaultStatus())
	other := hub.Connect(workspace, ada, false, DefaultStatus())
	hub.SignalUser(ada, true, "notify", map[string]any{"n": 0})
	for n := 1; n <= heldSignals+1; n++ {
		hub.SignalActiveAndHold(ada, "notify", map[string]any{"n": n})
	}
	held := hub.TakeHeld(workspace, tab.ID, time.Time{})
	if len(held) != heldSignals || string(held[0]) != `{"n":2}` || string(held[heldSignals-1]) != `{"n":21}` {
		t.Fatalf("held %s", held)
	}
	if len(hub.TakeHeld(workspace, tab.ID, time.Time{})) != 0 {
		t.Fatal("taken twice")
	}
	hub.SetAway(workspace, tab.ID, ada, true)
	if !hub.Active(ada) {
		t.Fatal("the other tab is active")
	}
	hub.SetIdle(workspace, other.ID, ada, true)
	if hub.Active(ada) {
		t.Fatal("no tab is active")
	}
	// An away tab gets no held signal.
	hub.SignalActiveAndHold(ada, "notify", map[string]any{})
	if len(hub.TakeHeld(workspace, tab.ID, time.Time{})) != 0 {
		t.Fatal("an away tab held a signal")
	}
}
