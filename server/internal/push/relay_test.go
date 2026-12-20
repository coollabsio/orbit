package push

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/db"
)

// fakeRelay answers each push by the start of its device blob: "s<status>-…" answers that status, "slow" never
// answers in time, anything else 204. It records the bodies it got.
type fakeRelay struct {
	mu     sync.Mutex
	bodies []map[string]any
}

func (f *fakeRelay) start(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/push/v1/push" || r.Header.Get("content-type") != "application/json" {
			http.Error(w, "wrong request", http.StatusNotFound)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusTeapot)
			return
		}
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		device, _ := body["device"].(string)
		switch {
		case strings.HasPrefix(device, "slow"):
			<-r.Context().Done()
		case strings.HasPrefix(device, "redirect"):
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case strings.HasPrefix(device, "s") && len(device) >= 4:
			status := 0
			for _, c := range device[1:4] {
				status = status*10 + int(c-'0')
			}
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"code"}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestTheRelayClientMapsTheRelayAnswersToSendKinds(t *testing.T) {
	relay := &fakeRelay{}
	client := NewRelayClient(relay.start(t).URL)
	message := ApnsMessage{Title: "Ada", Body: "Hi", ThreadID: "chat:1", URL: "/chat/1", UserID: "u1"}
	send := func(ctx context.Context, device string) error {
		return client.Send(ctx, ApnsDevice{Device: device}, message)
	}
	if err := send(context.Background(), "ok"); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"device": "ok", "title": "Ada", "body": "Hi", "thread_id": "chat:1", "url": "/chat/1",
		"user_id": "u1"}
	relay.mu.Lock()
	got := relay.bodies[0]
	relay.mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("body %v", got)
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("body %v", got)
		}
	}
	for device, kind := range map[string]SendKind{
		"s410-gone": Gone, "s400-bad": Failed, "s503-busy": Busy,
		"s502-apns": Failed, "s429-limit": Failed, "s500-other": Failed, "redirect": Failed,
	} {
		if got, _ := sendKind(send(context.Background(), device)); got != kind {
			t.Errorf("%s: kind %v, want %v", device, got, kind)
		}
	}
	// A relay that does not answer in time is busy, as a network error.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got, _ := sendKind(send(ctx, "slow")); got != Busy {
		t.Fatalf("timeout: kind %v", got)
	}
}

func TestADeviceTheRelayRefusesForGoodIsRemovedAndAFailedOneStays(t *testing.T) {
	eachBackend(t, func(t *testing.T, database *db.Database) {
		f := newFixture(t, database)
		relay := &fakeRelay{}
		f.push.SetApnsSender(NewRelayClient(relay.start(t).URL))
		for i, device := range []string{"ok", "s410-gone", "s400-bad", "s502-apns"} {
			status, _ := f.call("POST", "/api/v1/push/apns", f.ownerTok, map[string]any{
				"device": device, "device_key": strings.Repeat(string(rune('a'+i)), 64), "label": device})
			if status != 200 {
				t.Fatalf("%s: %d", device, status)
			}
		}
		if _, result := f.call("POST", "/api/v1/push/test", f.ownerTok, nil); result.(map[string]any)["sent"] != 1.0 {
			t.Fatalf("test push %v", result)
		}
		var labels []string
		for _, record := range f.list("/api/v1/push/apns", f.ownerTok) {
			labels = append(labels, record.(map[string]any)["label"].(string))
		}
		slices.Sort(labels)
		if strings.Join(labels, ",") != "ok,s400-bad,s502-apns" {
			t.Fatalf("left %v", labels)
		}
	})
}
