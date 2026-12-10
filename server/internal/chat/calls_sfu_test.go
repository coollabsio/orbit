package chat_test

// calls_sfu_test.go: the signals between the devices and the SFU of their call, and the service beside the SFU
// (calls_api.rs): answers, the inbox of another server, closing devices that left, taking over the calls of a
// stopped SFU, and a restart of this server's SFU.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pion/webrtc/v4"

	"github.com/coollabsio/orbit/server/internal/calls/sfu"
	"github.com/coollabsio/orbit/server/internal/chat"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/live/cluster"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/session"
)

// realSfu runs an SFU on loopback for database, and the service beside it, until stop or the test's end.
func realSfu(t *testing.T, database *db.Database) (*sfu.SFU, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	address := netip.MustParseAddrPort("127.0.0.1:0")
	s, out, err := sfu.Start(ctx, sfu.Options{Bind: address, Public: address, CapKbps: 2500})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	sfu.Install(database, s)
	done := make(chan struct{})
	go func() {
		_ = chat.RunSfuService(ctx, database, s, out)
		close(done)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-done
			if sfu.Of(database) == s {
				sfu.Install(database, nil)
			}
		})
	}
	t.Cleanup(stop)
	return s, stop
}

// sfuOffer is a device's offer to the SFU: a microphone, as the apps send it.
func sfuOffer(t *testing.T, connection string) string {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	payload := map[string]any{"type": "offer", "sdp": offer.SDP}
	if connection != "" {
		payload["connection"] = connection
	}
	text, _ := json.Marshal(payload)
	return string(text)
}

func (u user) sfuSignal(call string, from any, kind, payload string) (int, any) {
	u.w.t.Helper()
	return u.call("POST", "/chat/calls/"+call+"/sfu", map[string]any{"from": from, "kind": kind, "payload": payload})
}

// within waits up to limit for ok.
func within(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// sfuAnswers is the SFU's answers kept for a device.
func sfuAnswers(t *testing.T, database *db.Database, participant any) []string {
	t.Helper()
	var answers []string
	for _, payload := range c2Strings(t, database, "SELECT payload FROM call_sfu_signals WHERE participant_id = $1 "+
		"AND direction = 'out' ORDER BY id", participant) {
		if strings.Contains(payload, `"type":"answer"`) {
			answers = append(answers, payload)
		}
	}
	return answers
}

func TestADeviceSignalsTheSfuAndReadsItsAnswer(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database, "calls_route = 'relay'")
		realSfu(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		call := callID(joined)
		socket, _ := lvClient(owner)
		if status, body := owner.sfuSignal(call, joined["participant_id"], "description", sfuOffer(t, "")); status !=
			http.StatusNoContent {
			t.Fatalf("status %d %v", status, body)
		}
		var signal map[string]any
		within(t, 3*time.Second, "the SFU answers on the socket", func() bool {
			for _, frame := range callFrames(socket) {
				if frame["type"] == "call.signal" {
					signal = frame["signal"].(map[string]any)
					return true
				}
			}
			return false
		})
		if signal["from"] != "sfu" {
			t.Fatalf("signal %v", signal)
		}
		_, stored := owner.storedSignals(call, joined["participant_id"], "")
		var answer map[string]any
		if len(stored) == 0 || json.Unmarshal([]byte(stored[0]["payload"].(string)), &answer) != nil ||
			answer["type"] != "answer" || !strings.Contains(answer["sdp"].(string), "a=ice-lite") {
			t.Fatalf("stored %v", stored)
		}
		// Another device cannot post for this one.
		bea := w.join("bea", "member")
		if status, _ := bea.sfuSignal(call, joined["participant_id"], "description", "{}"); status !=
			http.StatusNotFound {
			t.Fatalf("another user's device: %d", status)
		}
	})
}

func TestSfuSignalIsADescriptionOrACandidateOfACallOnTheSfu(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database, "calls_route = 'relay'")
		withSfu(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		call, from := callID(joined), joined["participant_id"]
		if status, _ := owner.sfuSignal(call, from, "candidate", `{"candidate":""}`); status != http.StatusNoContent {
			t.Fatalf("candidate: %d", status)
		}
		status, body := owner.sfuSignal(call, from, "hello", "{}")
		if status != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(body), "kind") {
			t.Fatalf("kind: %d %v", status, body)
		}
		long := strings.Repeat("x", sfu.MaxSignalBytes+1)
		status, body = owner.sfuSignal(call, from, "description", long)
		if status != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(body), "payload") {
			t.Fatalf("long payload: %d %v", status, body)
		}
		if status, _ := owner.sfuSignal(call, "nope", "description", "{}"); status != http.StatusUnprocessableEntity {
			t.Fatalf("from: %d", status)
		}
	})
}

func TestSfuSignalOfAPeerToPeerCallConflicts(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		status, body := owner.sfuSignal(callID(joined), joined["participant_id"], "description", "{}")
		if status != http.StatusConflict {
			t.Fatalf("status %d %v", status, body)
		}
	})
}

// A call whose SFU runs on another server: the signal waits for that server.
func TestSfuSignalForAnotherServerIsKeptInItsInbox(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database, "calls_route = 'relay'")
		withSfu(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		call := callID(joined)
		c2Exec(t, database, "UPDATE calls SET sfu_node = 'another-server' WHERE id = $1", call)
		if status, _ := owner.sfuSignal(call, joined["participant_id"], "description", `{"type":"offer"}`); status !=
			http.StatusNoContent {
			t.Fatalf("status %d", status)
		}
		kept := c2Strings(t, database, "SELECT direction || ' ' || kind || ' ' || payload FROM call_sfu_signals "+
			"WHERE call_id = $1", call)
		if len(kept) != 1 || kept[0] != `in description {"type":"offer"}` {
			t.Fatalf("kept %v", kept)
		}
		// Kept or not, a payload is at most MaxSignalBytes.
		status, body := owner.sfuSignal(call, joined["participant_id"], "description",
			strings.Repeat("x", sfu.MaxSignalBytes+1))
		if status != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(body), "payload") {
			t.Fatalf("long payload: %d %v", status, body)
		}
	})
}

func TestTheSfuClosesTheConnectionOfADeviceThatLeft(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database, "calls_route = 'relay'")
		s, _ := realSfu(t, database)
		bea := w.join("bea", "member")
		general := a1General(owner)
		bea.joinChannel(general)
		a := owner.joinCall(general, "a")
		b := bea.joinCall(general, "b")
		call := callID(a)
		owner.sfuSignal(call, a["participant_id"], "description", sfuOffer(t, ""))
		bea.sfuSignal(call, b["participant_id"], "description", sfuOffer(t, ""))
		callUUID, _ := id.Parse(call)
		within(t, 3*time.Second, "both connect to the SFU", func() bool { return s.Count()[callUUID] == 2 })
		// Bea's device drops out without a leave on this server: the 2 s check closes its connection.
		c2Exec(t, database, "UPDATE call_participants SET left_at = $1 WHERE id = $2", time.Now().UnixMilli(),
			b["participant_id"])
		within(t, 4*time.Second, "the SFU closes bea's connection", func() bool { return s.Count()[callUUID] == 1 })
	})
}

func TestCallsOfAStoppedSfuMoveHereAndDevicesReconnect(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database, "calls_route = 'relay'")
		realSfu(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		call := callID(joined)
		socket, _ := lvClient(owner)
		// As after a restart: the call's SFU server is one that no longer runs.
		c2Exec(t, database, "UPDATE calls SET sfu_node = 'a-stopped-server' WHERE id = $1", call)
		var moved map[string]any
		within(t, 4*time.Second, "the devices learn of the move", func() bool {
			for _, event := range callEvents(socket) {
				if event["type"] == "call.updated" {
					moved = event
					return true
				}
			}
			return false
		})
		if num(moved["call"].(map[string]any), "sfu_epoch") != num(callOf(joined), "sfu_epoch")+1 {
			t.Fatalf("moved %v, joined %v", moved["call"], callOf(joined))
		}
		if node := c2Strings(t, database, "SELECT sfu_node FROM calls WHERE id = $1", call); node[0] !=
			cluster.Of(database).Server() {
			t.Fatalf("sfu_node %v", node)
		}
	})
}

// This server restarts during a call: the SFU's rooms are gone. The device's next offer makes a new connection on
// the new SFU, and the heartbeat keeps the device in the call.
func TestOfferAfterSfuRestartMakesNewPeer(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		_, owner := callWorld(t, database, "calls_route = 'relay'")
		before, stop := realSfu(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		call, device := callID(joined), joined["participant_id"]
		callUUID, _ := id.Parse(call)
		owner.sfuSignal(call, device, "description", sfuOffer(t, "first"))
		within(t, 3*time.Second, "the first SFU answers", func() bool {
			return before.Count()[callUUID] == 1 && len(sfuAnswers(t, database, device)) == 1
		})
		stop()
		after, _ := realSfu(t, database)
		if got := after.Count()[callUUID]; got != 0 {
			t.Fatalf("the new SFU starts with %d connections", got)
		}
		if status, _ := owner.sfuSignal(call, device, "description", sfuOffer(t, "second")); status !=
			http.StatusNoContent {
			t.Fatalf("offer after the restart: %d", status)
		}
		within(t, 3*time.Second, "the new SFU answers", func() bool {
			return after.Count()[callUUID] == 1 && len(sfuAnswers(t, database, device)) == 2
		})
		if !strings.Contains(sfuAnswers(t, database, device)[1], `"connection":"second"`) {
			t.Fatalf("answers %v", sfuAnswers(t, database, device))
		}
		if status := owner.heartbeat(joined); status != http.StatusNoContent {
			t.Fatalf("heartbeat %d", status)
		}
		open := c2Strings(t, database, "SELECT id FROM call_participants WHERE id = $1 AND left_at IS NULL", device)
		if len(open) != 1 {
			t.Fatal("the device left the call")
		}
	})
}

// reopened is database closed and opened again, as a server that restarts: a new handle, so a new cluster member.
func reopened(t *testing.T, database *db.Database) *db.Database {
	t.Helper()
	ctx := context.Background()
	config := db.NewConfig(database.Path())
	if database.Backend() == db.Postgres {
		var name string
		if err := database.Pool().QueryRowContext(ctx, "SELECT current_database()").Scan(&name); err != nil {
			t.Fatal(err)
		}
		server := os.Getenv("ORBIT_TEST_POSTGRES_URL")
		config.PostgresURL = server[:strings.LastIndex(server, "/")+1] + name
	}
	database.Close()
	again, err := db.Open(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { again.Close() })
	return again
}

// A server that restarts is a new cluster member: a call on the SFU of the server it was moves to its own SFU (a
// new epoch, so the devices connect again), and the device's next offer makes a peer there.
func TestACallMovesToTheSfuOfARestartedServer(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		w, owner := callWorld(t, database, "calls_route = 'relay'")
		_, stop := realSfu(t, database)
		joined := owner.joinCall(a1General(owner), "a")
		call, device := callID(joined), joined["participant_id"]
		callUUID, _ := id.Parse(call)
		owner.sfuSignal(call, device, "description", sfuOffer(t, "first"))
		within(t, 3*time.Second, "the first SFU answers", func() bool {
			return len(sfuAnswers(t, database, device)) == 1
		})
		stop()
		w.server.Close()
		restarted := reopened(t, database)
		after, _ := realSfu(t, restarted)
		again := user{w: onServer(w, restarted), id: owner.id, token: owner.token}
		within(t, 5*time.Second, "the call moves to the restarted server", func() bool {
			node := c2Strings(t, restarted, "SELECT sfu_node FROM calls WHERE id = $1", call)
			return len(node) == 1 && node[0] == cluster.Of(restarted).Server()
		})
		if epoch := c2Strings(t, restarted, "SELECT CAST(sfu_epoch AS TEXT) FROM calls WHERE id = $1", call); epoch[0] !=
			fmt.Sprint(num(callOf(joined), "sfu_epoch")+1) {
			t.Fatalf("epoch %v", epoch)
		}
		if status, body := again.sfuSignal(call, device, "description", sfuOffer(t, "second")); status !=
			http.StatusNoContent {
			t.Fatalf("offer after the restart: %d %v", status, body)
		}
		within(t, 3*time.Second, "the new SFU answers", func() bool {
			return after.Count()[callUUID] == 1 && len(sfuAnswers(t, restarted, device)) == 2
		})
		if status := again.heartbeat(joined); status != http.StatusNoContent {
			t.Fatalf("heartbeat %d", status)
		}
		open := c2Strings(t, restarted, "SELECT id FROM call_participants WHERE id = $1 AND left_at IS NULL", device)
		if len(open) != 1 {
			t.Fatal("the device left the call")
		}
	})
}

// twoChatServers is two servers on one Postgres database: each its own database handle and cluster member.
func twoChatServers(t *testing.T) (a, b *db.Database) {
	t.Helper()
	server := os.Getenv("ORBIT_TEST_POSTGRES_URL")
	if server == "" {
		t.Skip("several servers share a Postgres database only; SQLite has one server")
	}
	ctx := context.Background()
	name := fmt.Sprintf("go_calls_sfu_%d", time.Now().UnixNano())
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
		member, err := cluster.Join(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		go func() { _ = member.Run(runCtx); done <- struct{}{} }()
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
	within(t, 15*time.Second, "both servers hear each other", func() bool {
		return cluster.Of(a).Others() == 1 && cluster.Of(b).Others() == 1
	})
	return a, b
}

// onServer is w's workspace and users, served by another server of its database.
func onServer(w *world, database *db.Database) *world {
	router := httpx.NewRouter()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(w.t.TempDir()),
		files.NewAttachmentMutationCoordinator(), files.DefaultUploadLimits())
	chat.Register(router, session.NewAuthenticator(database, session.SecureCookies()),
		chat.NewStore(database).WithUploads(uploads), chat.Services{PublicOrigin: "https://orbit.test",
			AppKey: &testAppKey, Development: true})
	server := httptest.NewServer(router)
	w.t.Cleanup(server.Close)
	return &world{t: w.t, database: database, server: server, workspace: w.workspace}
}

// Server B takes a device's signal for the SFU of server A; A's service takes it from the inbox and answers. B
// does not take over a call of A while A runs.
func TestSfuSignalReachesNodeOnOtherServer(t *testing.T) {
	first, second := twoChatServers(t)
	w, owner := callWorld(t, first, "calls_route = 'relay'")
	sfuA, _ := realSfu(t, first)
	realSfu(t, second)
	joined := owner.joinCall(a1General(owner), "a")
	call, device := callID(joined), joined["participant_id"]
	if node := c2Strings(t, first, "SELECT sfu_node FROM calls WHERE id = $1", call); node[0] !=
		cluster.Of(first).Server() {
		t.Fatalf("sfu_node %v", node)
	}
	onB := user{w: onServer(w, second), id: owner.id, token: owner.token}
	if status, body := onB.sfuSignal(call, device, "description", sfuOffer(t, "")); status != http.StatusNoContent {
		t.Fatalf("status %d %v", status, body)
	}
	callUUID, _ := id.Parse(call)
	within(t, time.Second, "A takes the signal from its inbox and answers", func() bool {
		return sfuA.Count()[callUUID] == 1 && len(sfuAnswers(t, first, device)) == 1
	})
	if kept := c2Strings(t, first, "SELECT id FROM call_sfu_signals WHERE direction = 'in'"); len(kept) != 0 {
		t.Fatalf("the inbox keeps %v", kept)
	}
	// B's checks run every 2 s: A runs, so the call stays on A.
	time.Sleep(2500 * time.Millisecond)
	if node := c2Strings(t, first, "SELECT sfu_node FROM calls WHERE id = $1", call); node[0] !=
		cluster.Of(first).Server() {
		t.Fatalf("B took over a call of a running server: %v", node)
	}
}
