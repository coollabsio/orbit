package assistant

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

	"github.com/coollabsio/orbit/server/internal/assistant/wire"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func text(delta string) wire.Chunk {
	return wire.Chunk{Type: wire.ChunkTextDelta, ID: "t", Delta: delta}
}

// drain reads a subscription until it closes or a second passes.
func drain(t *testing.T, chunks <-chan wire.Chunk) []wire.Chunk {
	t.Helper()
	var out []wire.Chunk
	timeout := time.After(5 * time.Second)
	for {
		select {
		case c, ok := <-chunks:
			if !ok {
				return out
			}
			out = append(out, c)
		case <-timeout:
			t.Fatalf("the subscription did not close; got %d chunks", len(out))
		}
	}
}

func types(chunks []wire.Chunk) string {
	names := make([]string, 0, len(chunks))
	for _, c := range chunks {
		names = append(names, string(c.Type)+c.Delta)
	}
	return strings.Join(names, " ")
}

func TestHubFanOutAndUnsubscribe(t *testing.T) {
	hub := NewHub(nil)
	run := id.New()
	a, stopA := hub.Subscribe(run)
	b, stopB := hub.Subscribe(run)
	defer stopB()
	hub.Publish(run, wire.Start("m1"))
	hub.Publish(run, text("Hel"))
	if c := <-a; c.Type != wire.ChunkStart {
		t.Fatalf("a got %v", c.Type)
	}
	if c := <-a; c.Delta != "Hel" {
		t.Fatalf("a got %v", c)
	}
	stopA()
	if _, ok := <-a; ok {
		t.Error("a still receives after unsubscribing")
	}
	hub.Publish(run, text("lo"))
	hub.Publish(run, wire.Finish("stop"))
	if got := types(drain(t, b)); got != "start text-deltaHel text-deltalo finish" {
		t.Errorf("b got %s", got)
	}
	// A subscriber that comes after the end gets the whole segment, its deltas merged, then the end.
	late, stopLate := hub.Subscribe(run)
	defer stopLate()
	if got := types(drain(t, late)); got != "start text-deltaHello finish" {
		t.Errorf("late got %s", got)
	}
	// A new segment of the run (a continued run) starts over.
	hub.Publish(run, wire.Start("m1"))
	again, stopAgain := hub.Subscribe(run)
	hub.Publish(run, wire.Finish("stop"))
	if got := types(drain(t, again)); got != "start finish" {
		t.Errorf("second segment got %s", got)
	}
	stopAgain()
}

// SubscribeNext skips a segment that has ended: it waits for the run's next segment (a continued run).
func TestHubSubscribeNextSkipsEndedSegment(t *testing.T) {
	hub := NewHub(nil)
	run := id.New()
	hub.Publish(run, wire.Start("m1"))
	hub.Publish(run, text("old"))
	hub.Publish(run, wire.Finish("tool-calls"))
	next, stop := hub.SubscribeNext(run)
	defer stop()
	hub.Publish(run, wire.Start("m1"))
	hub.Publish(run, text("new"))
	hub.Publish(run, wire.Finish("stop"))
	if got := types(drain(t, next)); got != "start text-deltanew finish" {
		t.Errorf("next got %s", got)
	}
	// While a segment is under way, SubscribeNext is Subscribe.
	hub.Publish(run, wire.Start("m1"))
	hub.Publish(run, text("live"))
	current, stopCurrent := hub.SubscribeNext(run)
	defer stopCurrent()
	hub.Publish(run, wire.Finish("stop"))
	if got := types(drain(t, current)); got != "start text-deltalive finish" {
		t.Errorf("current got %s", got)
	}
}

// twoServers opens one Postgres database twice, as two servers do, each with its own cluster member and hub.
func twoServers(t *testing.T) (a, b *Hub) {
	t.Helper()
	_, hubs := twoServerDatabases(t)
	return hubs[0], hubs[1]
}

// twoServerDatabases is two servers on one new Postgres database: each with its own pool, cluster member and hub.
func twoServerDatabases(t *testing.T) ([]*db.Database, []*Hub) {
	t.Helper()
	server := os.Getenv("ORBIT_TEST_POSTGRES_URL")
	if server == "" {
		t.Skip("several servers share a Postgres database only; SQLite has one server")
	}
	ctx := context.Background()
	name := fmt.Sprintf("go_assistant_cluster_%d", time.Now().UnixNano())
	admin, err := pgx.Connect(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE template0 ENCODING 'UTF8' "+
		"LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"); err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan struct{}, 2)
	var databases []*db.Database
	var hubs []*Hub
	for range 2 {
		config := db.NewConfig(filepath.Join(t.TempDir(), "orbit.sqlite"))
		config.PostgresURL = server[:strings.LastIndex(server, "/")+1] + name
		config.Access = db.Shared
		database, err := db.Open(ctx, config)
		if err != nil {
			t.Fatal(err)
		}
		if len(databases) == 0 {
			migrations, err := db.Embedded("test")
			if err == nil {
				err = migrations.Run(ctx, database)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		hub := NewHub(cluster.Of(database))
		cluster.Of(database).Subscribe(hub.Subscriber())
		member, err := cluster.Join(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		go func() { member.Run(runCtx); done <- struct{}{} }()
		databases, hubs = append(databases, database), append(hubs, hub)
	}
	t.Cleanup(func() {
		stop()
		<-done
		<-done
		for _, database := range databases {
			database.Close()
		}
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	deadline := time.Now().Add(10 * time.Second)
	for cluster.Of(databases[0]).Others() != 1 || cluster.Of(databases[1]).Others() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the servers do not hear each other")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return databases, hubs
}

func TestClusterDeliversChunksAcrossServers(t *testing.T) {
	a, b := twoServers(t)
	run := id.New()
	chunks, stop := b.Subscribe(run)
	defer stop()
	a.Publish(run, wire.Start("m1"))
	a.Publish(run, text("Hello"))
	long := strings.Repeat("x", 9000) // above one message's limit: sent in pieces
	a.Publish(run, wire.Chunk{Type: wire.ChunkTextDelta, ID: "u", Delta: long})
	a.Publish(run, wire.Finish("stop"))
	if got := types(drain(t, chunks)); got != "start text-deltaHello text-delta"+long+" finish" {
		t.Errorf("the other server got %.120s", got)
	}
	if !a.Alive(a.server) {
		t.Error("a server is not alive to itself")
	}
	if !a.Alive(b.server) || a.Alive("gone") {
		t.Error("Alive does not follow the servers heard")
	}
}

// linked is two hubs of two servers whose messages reach each other at once: the cluster without Postgres.
func linked() (a, b *Hub) {
	a, b = NewHub(nil), NewHub(nil)
	a.server, b.server = "server-a", "server-b"
	a.send = func(body json.RawMessage) { b.Subscriber().Receive(context.Background(), a.server, body) }
	b.send = func(body json.RawMessage) { a.Subscriber().Receive(context.Background(), b.server, body) }
	return a, b
}

// A chunk longer than one cluster message reaches the other servers whole, in pieces.
func TestHubSendsALongChunkInPieces(t *testing.T) {
	a, b := linked()
	sent := 0
	send := a.send
	a.send = func(body json.RawMessage) {
		if len(body) > hubPayloadLimit {
			t.Errorf("a message of %d bytes", len(body))
		}
		sent++
		send(body)
	}
	run := id.New()
	chunks, stop := b.Subscribe(run)
	defer stop()
	output := json.RawMessage(`{"text":"` + strings.Repeat("é\\\"x", 10_000) + `"}`)
	a.Publish(run, wire.Start("m1"))
	a.Publish(run, wire.Chunk{Type: wire.ChunkToolOutputAvailable, ToolCallID: "c1", Output: output})
	a.Publish(run, wire.Finish("stop"))
	got := drain(t, chunks)
	if len(got) != 3 || got[1].Type != wire.ChunkToolOutputAvailable || string(got[1].Output) != string(output) {
		t.Fatalf("the other server got %s", types(got))
	}
	if sent < 4 {
		t.Errorf("%d messages: the chunk was not split", sent)
	}
}

// Text deltas go to the other servers in few messages, in order, with nothing lost.
func TestHubBatchesDeltasForOtherServers(t *testing.T) {
	a, b := linked()
	var sent []hubMessage
	send := a.send
	a.send = func(body json.RawMessage) {
		var m hubMessage
		_ = json.Unmarshal(body, &m)
		sent = append(sent, m)
		send(body)
	}
	run := id.New()
	chunks, stop := b.Subscribe(run)
	defer stop()
	a.Publish(run, wire.Start("m1"))
	var want strings.Builder
	for i := range 500 {
		delta := fmt.Sprintf("w%d ", i)
		want.WriteString(delta)
		a.Publish(run, text(delta))
	}
	a.Publish(run, wire.Chunk{Type: wire.ChunkTextEnd, ID: "t"})
	a.Publish(run, wire.Finish("stop"))
	var got strings.Builder
	var order []string
	for _, c := range drain(t, chunks) {
		got.WriteString(c.Delta)
		if len(order) == 0 || order[len(order)-1] != string(c.Type) {
			order = append(order, string(c.Type))
		}
	}
	if got.String() != want.String() {
		t.Errorf("the other server's text differs: %d bytes, want %d", got.Len(), want.Len())
	}
	if strings.Join(order, " ") != "start text-delta text-end finish" {
		t.Errorf("order %v", order)
	}
	if len(sent) > 10 {
		t.Errorf("%d cluster messages for 500 deltas", len(sent))
	}
}

// A late subscriber gets the deltas merged, and a long segment keeps its start and its last marks, so a resume
// finds the mark of the saved message.
func TestHubKeepsALongSegmentSmall(t *testing.T) {
	hub := NewHub(nil)
	hub.segmentLimit = 20
	run := id.New()
	hub.Publish(run, wire.Start("m1"))
	hub.Publish(run, markChunk(run, RunRunning, 0, "", 0))
	for range 1000 {
		hub.Publish(run, text("a"))
	}
	late, stopLate := hub.Subscribe(run)
	stopLate()
	if got := types(drain(t, late)); got != "start data text-delta"+strings.Repeat("a", 1000) {
		t.Errorf("late got %.80s", got)
	}
	for saves := 1; saves <= 30; saves++ {
		hub.Publish(run, wire.Chunk{Type: wire.ChunkToolOutputAvailable, ToolCallID: fmt.Sprint("c", saves), Output: json.RawMessage("1")})
		hub.Publish(run, markChunk(run, RunRunning, saves, "", 0))
	}
	hub.Publish(run, text("tail"))
	ch, stop := hub.Subscribe(run)
	defer stop()
	resumed := skipSaved(ch, run, 30)
	hub.Publish(run, wire.Finish("stop"))
	if got := types(drain(t, resumed)); got != "data text-deltatail finish" {
		t.Errorf("resumed got %s", got)
	}
}

// The runs of a server that stopped are forgotten, and their streams end.
func TestHubForgetsRunsOfStoppedServers(t *testing.T) {
	a, b := linked()
	now := time.Now()
	b.now = func() time.Time { return now }
	run := id.New()
	b.Subscriber().Heard(a.server)
	a.Publish(run, wire.Start("m1"))
	a.Publish(run, text("Hel"))
	a.Publish(run, wire.Chunk{Type: wire.ChunkTextEnd, ID: "t"})
	chunks, stop := b.Subscribe(run)
	defer stop()
	b.Subscriber().Tick(context.Background())
	if len(b.runs) != 1 {
		t.Fatal("a run of a live server was forgotten")
	}
	now = now.Add(cluster.ServerTimeout + time.Second)
	b.Subscriber().Tick(context.Background())
	if got := types(drain(t, chunks)); got != "start text-deltaHel text-end" {
		t.Errorf("got %s", got)
	}
	if len(b.runs) != 0 {
		t.Errorf("%d runs kept", len(b.runs))
	}
}

// A cancel sent by one server reaches the runner of the other.
func TestHubDeliversCancels(t *testing.T) {
	a, b := linked()
	run := id.New()
	var stopped []id.ID
	b.OnCancel(func(r id.ID) { stopped = append(stopped, r) })
	a.SendCancel(run)
	if len(stopped) != 1 || stopped[0] != run {
		t.Errorf("stopped %v", stopped)
	}
}
