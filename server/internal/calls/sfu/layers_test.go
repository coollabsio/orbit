package sfu

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

func TestLayersDropTheMostExpensiveFirstAndLowLayersLast(t *testing.T) {
	for _, c := range []struct {
		name   string
		wants  []Layer
		budget uint64
		want   []Layer
	}{
		{"plenty of room: what each receiver wants", []Layer{High, Medium, Low}, 10_000, []Layer{High, Medium, Low}},
		// 2500 + 833 + 150 = 3483 > 2000: the High one steps down first.
		{"the High one steps down first", []Layer{High, Medium, Low}, 2000, []Layer{Medium, Medium, Low}},
		{"very little: everything ends at Low before any camera turns off", []Layer{High, High, High}, 450,
			[]Layer{Low, Low, Low}},
		{"less than three Low layers: the last ones turn off", []Layer{High, High, High}, 300, []Layer{Low, Low, Off}},
		{"off stays off", []Layer{Off, Medium}, 10_000, []Layer{Off, Medium}},
		{"nothing at all", []Layer{Low, Low}, 0, []Layer{Off, Off}},
		{"no cameras", nil, 100, []Layer{}},
	} {
		if got := Pick(c.wants, c.budget, 2500); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// The input is not changed.
	wants := []Layer{High}
	Pick(wants, 0, 2500)
	if wants[0] != High {
		t.Fatal("Pick changed its input")
	}
}

func TestLayerKbps(t *testing.T) {
	for _, c := range []struct {
		layer Layer
		cap   uint64
		want  uint64
	}{
		{Off, 2500, 0}, {Low, 2500, 150}, {Medium, 2500, 833}, {Medium, 600, 300}, {High, 2500, 2500},
	} {
		if got := c.layer.Kbps(c.cap); got != c.want {
			t.Errorf("%v at %d: %d, want %d", c.layer, c.cap, got, c.want)
		}
	}
}

func TestAReceiverGetsTheBestLowerLayerWhileTheWantedOneDoesNotCome(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-100 * time.Millisecond)
	stale := now.Add(-5 * time.Second)
	var never time.Time
	for _, c := range []struct {
		name   string
		seen   [3]time.Time
		target Layer
		want   Layer
	}{
		{"high comes: high", [3]time.Time{fresh, fresh, fresh}, High, High},
		{"the sender stopped high: medium", [3]time.Time{fresh, fresh, stale}, High, Medium},
		{"only low comes", [3]time.Time{fresh, never, never}, High, Low},
		{"never a higher layer than wished", [3]time.Time{stale, fresh, fresh}, Low, Low},
		{"nothing comes yet: wait for the wish", [3]time.Time{never, never, never}, Medium, Medium},
	} {
		if got := LayerGoal(c.seen, c.target, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

func TestAStillScreenShareLeavesRoomForCameras(t *testing.T) {
	for _, c := range []struct{ before, now, want uint64 }{
		{0, 80, 100},
		// More at once, less slowly, and never more than a share may need.
		{100, 800, 1000},
		{1000, 0, 500},
		{0, 9000, 1500},
	} {
		if got := ScreenNeed(c.before, c.now); got != c.want {
			t.Errorf("ScreenNeed(%d, %d) = %d, want %d", c.before, c.now, got, c.want)
		}
	}
}

func TestStreamIDNamesTheScreenShare(t *testing.T) {
	origin := id.New()
	if got := StreamID(origin, false); got != origin.String() {
		t.Fatalf("camera stream %q", got)
	}
	if got := StreamID(origin, true); got != origin.String()+".screen" {
		t.Fatalf("screen stream %q", got)
	}
}

func TestLayersReadAsTheClientsWriteThem(t *testing.T) {
	var wishes struct {
		Want map[string]Layer `json:"want"`
	}
	if err := json.Unmarshal([]byte(`{"want":{"a":"h","b":"m","c":"l","d":"off"}}`), &wishes); err != nil {
		t.Fatal(err)
	}
	if wishes.Want["a"] != High || wishes.Want["b"] != Medium || wishes.Want["c"] != Low || wishes.Want["d"] != Off {
		t.Fatalf("wishes %v", wishes.Want)
	}
	if err := json.Unmarshal([]byte(`{"want":{"a":"x"}}`), &wishes); err == nil {
		t.Fatal("an unknown layer was read")
	}
	for layer, rid := range map[Layer]string{Off: "", Low: "l", Medium: "m", High: "h"} {
		if layer.Rid() != rid {
			t.Errorf("%v: rid %q", layer, layer.Rid())
		}
		if layerOfRid(rid) != layer {
			t.Errorf("rid %q: %v", rid, layerOfRid(rid))
		}
	}
}
