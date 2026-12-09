package live

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Two servers on one Postgres database share events, presence and replay: each server is its own database handle, with its own hub and cluster member.

func twoServers(t *testing.T) (a, b *db.Database) {
	t.Helper()
	server := os.Getenv("ORBIT_TEST_POSTGRES_URL")
	if server == "" {
		t.Skip("several servers share a Postgres database only; SQLite has one server")
	}
	ctx := context.Background()
	name := fmt.Sprintf("go_d6_cluster_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' "+
		"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"); err != nil {
		t.Fatal(err)
	}
	open := func() *db.Database {
		config := db.NewConfig(filepath.Join(t.TempDir(), "orbit.sqlite"))
		config.PostgresURL = server[:strings.LastIndex(server, "/")+1] + name
		config.Access = db.Shared
		database, err := db.Open(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		return database
	}
	a = open()
	runner, err := db.Embedded("test")
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Run(ctx, a); err != nil {
		t.Fatal(err)
	}
	b = open()
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{}, 2)
	for _, database := range []*db.Database{a, b} {
		WithOfflineGrace(database, 300*time.Millisecond)
		member, err := cluster.Join(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		go func() { member.Run(runCtx); done <- struct{}{} }()
	}
	t.Cleanup(func() {
		stop()
		<-done
		<-done
		a.Close()
		b.Close()
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	// Both members run and heard each other's first beat.
	waitFor(t, "both servers hear each other", func() bool {
		return cluster.Of(a).Others() == 1 && cluster.Of(b).Others() == 1
	})
	return a, b
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// next waits for the next frame of a connection, for less than a cluster tick: a frame that comes only with the
// tick's catch-up did not come through its message.
func next(t *testing.T, a *Attached) map[string]any {
	t.Helper()
	select {
	case f := <-a.Frames:
		var v map[string]any
		if err := json.Unmarshal([]byte(f.Text), &v); err != nil {
			t.Fatal(err)
		}
		return v
	case <-time.After(cluster.Tick / 3):
		t.Fatal("no frame")
		return nil
	}
}

func TestServersOfOneDatabaseShareEventsPresenceSignalsAndAccessChecks(t *testing.T) {
	first, second := twoServers(t)
	hubA, hubB := Of(first), Of(second)
	ctx := context.Background()
	workspace, ada, bob := id.New(), id.New(), id.New()

	// Ada is on server A. Bob connects to server B and sees her in his presence list.
	adaTab := hubA.Connect(workspace, ada, false, DefaultStatus())
	hubA.StartDelivery(ctx, workspace, 0)
	waitFor(t, "B learns that Ada is online", func() bool { return len(hubB.Online(workspace)) == 1 })
	bobTab := hubB.Connect(workspace, bob, false, DefaultStatus())
	hubB.StartDelivery(ctx, workspace, 0)
	if len(bobTab.Presence) != 2 {
		t.Fatalf("Bob's presence list %+v", bobTab.Presence)
	}
	// Ada sees Bob come online, through the cluster.
	if got := next(t, adaTab); got["event"].(map[string]any)["user_id"] != bob.String() {
		t.Fatalf("Ada got %v", got)
	}

	// An event written on B reaches Ada on A, with its number.
	if _, err := hubB.Publish(ctx, workspace, []NewEvent{event(Users(ada), 7)}); err != nil {
		t.Fatal(err)
	}
	if got := next(t, adaTab); got["seq"] != float64(1) || got["event"].(map[string]any)["n"] != float64(7) {
		t.Fatalf("Ada got %v", got)
	}
	// A signal from A (typing) reaches Bob on B.
	hubA.Signal(workspace, Users(bob), "chat", map[string]any{"type": "typing"})
	if got := next(t, bobTab); got["event"].(map[string]any)["type"] != "typing" {
		t.Fatalf("Bob got %v", got)
	}
	// A notice for the tabs Bob is at, sent from A, reaches him on B.
	if !hubA.SignalUser(bob, true, "notify", map[string]any{"x": 1}) {
		t.Fatal("A did not know that Bob is at a tab on B")
	}
	if got := next(t, bobTab); got["topic"] != "notify" {
		t.Fatalf("Bob got %v", got)
	}
	// Bob's status change on B shows on A.
	hubB.SetStatus(bob, UserStatus{Presence: PresenceDnd})
	if got := next(t, adaTab); got["event"].(map[string]any)["status"] != "dnd" {
		t.Fatalf("Ada got %v", got)
	}

	// Access changed on B (collab's revalidation message): A's sockets check now.
	checks, stop := hubA.Revalidations()
	defer stop()
	cluster.Of(second).Send(cluster.KindCollab, map[string]any{"type": "revalidate", "workspace_id": workspace})
	select {
	case got := <-checks:
		if got == nil || *got != workspace {
			t.Fatalf("revalidation %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no revalidation on A")
	}

	// Bob leaves B: Ada sees him go offline only after the delay, never before it.
	frames(adaTab)
	hubB.Disconnect(workspace, bobTab.ID, bob)
	time.Sleep(200 * time.Millisecond)
	for _, f := range frames(adaTab) {
		if e := f["event"].(map[string]any); e["user_id"] == bob.String() && e["status"] == "offline" {
			t.Fatalf("Bob shown offline on A before the delay: %v", e)
		}
	}
	if online := hubA.Online(workspace); len(online) != 2 {
		t.Fatalf("online on A during the delay %v", online)
	}
	time.Sleep(300*time.Millisecond + time.Second)
	if online := hubA.Online(workspace); len(online) != 1 || online[0] != ada {
		t.Fatalf("online on A %v", online)
	}
	var last map[string]any
	for _, f := range frames(adaTab) {
		if e := f["event"].(map[string]any); e["user_id"] == bob.String() {
			last = e
		}
	}
	if last == nil || last["status"] != "offline" {
		t.Fatalf("Bob's last presence on A %v", last)
	}
}

// The live messages keep the JSON of Orbit 0.5.1 servers, so old and new servers can share one database.
func TestLiveMessagesUseTheRustJSON(t *testing.T) {
	workspace := id.MustParse("01934f5e-0000-7000-8000-000000000001")
	raw, _ := json.Marshal(liveMessage{Type: "events", WorkspaceID: &workspace})
	if string(raw) != `{"type":"events","workspace_id":"01934f5e-0000-7000-8000-000000000001"}` {
		t.Fatalf("events %s", raw)
	}
	user := workspace
	status := DefaultStatus()
	raw, _ = json.Marshal(liveMessage{Type: "tabs", WorkspaceID: &workspace, UserID: &user,
		Tabs: json.RawMessage("null"), Status: &status})
	want := `{"type":"tabs","workspace_id":"01934f5e-0000-7000-8000-000000000001",` +
		`"user_id":"01934f5e-0000-7000-8000-000000000001","tabs":null,` +
		`"status":{"presence":"online","emoji":null,"text":null,"expires_at":null}}`
	if string(raw) != want {
		t.Fatalf("tabs %s", raw)
	}
	var r Recipients
	if err := json.Unmarshal([]byte(`{"to":"workspace_except","users":["01934f5e-0000-7000-8000-000000000001"]}`), &r); err != nil ||
		r.Includes(user, false) || !r.Includes(id.New(), false) {
		t.Fatalf("recipients %+v %v", r, err)
	}
}
