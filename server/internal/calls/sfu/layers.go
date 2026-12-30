package sfu

// layers.go: which simulcast layer of each camera a receiver gets.

import (
	"fmt"
	"time"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// Layer is a camera layer, as the client names its simulcast encodings (rid). The order is Off < Low < Medium <
// High.
type Layer uint8

const (
	Off Layer = iota
	Low
	Medium
	High
)

const (
	// LowKbps is what the Low layer sends.
	LowKbps uint64 = 150
	// MediumMinKbps is the least the Medium layer counts for.
	MediumMinKbps uint64 = 300
	// A camera layer with no packets for this long counts as gone: the receiver gets the best lower layer that
	// comes.
	layerGoneAfter = 1500 * time.Millisecond
	// The most a screen share may need.
	screenMaxKbps uint64 = 1500
)

// rids are the camera layers' rids, lowest first.
var rids = [3]string{"l", "m", "h"}

// Rid is the rid of the layer's encoding ("" for Off).
func (l Layer) Rid() string {
	if l == Off || l > High {
		return ""
	}
	return rids[l-1]
}

func (l Layer) String() string {
	if l == Off {
		return "off"
	}
	return l.Rid()
}

// layerOfRid is the layer of a rid; Off for none or an unknown one.
func layerOfRid(rid string) Layer {
	for i, r := range rids {
		if r == rid {
			return Layer(i + 1)
		}
	}
	return Off
}

// UnmarshalText reads a layer as the clients write it: off, l, m or h.
func (l *Layer) UnmarshalText(text []byte) error {
	value := string(text)
	if value == "off" {
		*l = Off
		return nil
	}
	if layer := layerOfRid(value); layer != Off {
		*l = layer
		return nil
	}
	return fmt.Errorf("unknown layer %q", value)
}

func (l Layer) lower() Layer {
	if l <= Low {
		return Off
	}
	return l - 1
}

// Kbps is the most this layer sends, in kb/s, for a camera capped at capKbps (the client's sendEncodings).
func (l Layer) Kbps(capKbps uint64) uint64 {
	switch l {
	case Low:
		return LowKbps
	case Medium:
		return max(capKbps/3, MediumMinKbps)
	case High:
		return capKbps
	}
	return 0
}

// Pick is the layers a receiver gets for the cameras it wants (wants, in order), within budgetKbps. Each starts at
// what it wants; while the total is over the budget, the most expensive one goes down a layer. Low layers turn off
// last, so a slow receiver keeps seeing faces before it loses any.
func Pick(wants []Layer, budgetKbps, capKbps uint64) []Layer {
	picked := append([]Layer{}, wants...)
	total := func() uint64 {
		var sum uint64
		for _, layer := range picked {
			sum += layer.Kbps(capKbps)
		}
		return sum
	}
	for total() > budgetKbps {
		// The most expensive above Low first (the first of equals); then the Low layers, from the last.
		index := -1
		for i, layer := range picked {
			if layer > Low && (index < 0 || layer.Kbps(capKbps) > picked[index].Kbps(capKbps)) {
				index = i
			}
		}
		if index < 0 {
			for i := len(picked) - 1; i >= 0; i-- {
				if picked[i] == Low {
					index = i
					break
				}
			}
		}
		if index < 0 {
			break
		}
		picked[index] = picked[index].lower()
	}
	return picked
}

// LayerGoal is the layer to forward for the wish target: it, or the best lower one that comes (a sender short of
// bandwidth stops its top layers). When none comes, target (wait for it). seen is when a packet of each layer (low,
// medium, high) last came; the zero time is never.
func LayerGoal(seen [3]time.Time, target Layer, now time.Time) Layer {
	wanted := 0
	if target >= Low && target <= High {
		wanted = int(target) - 1
	}
	for i := wanted; i >= 0; i-- {
		if !seen[i].IsZero() && now.Sub(seen[i]) < layerGoneAfter {
			return Layer(i + 1)
		}
	}
	return target
}

// ScreenNeed is what a screen share needs of a connection, in kb/s: a quarter more than it sent in the last second
// (now), at once when that is more than before, and half the way down when it is less.
func ScreenNeed(before, now uint64) uint64 {
	need := min(now*5/4, screenMaxKbps)
	if need >= before {
		return need
	}
	return (before + need) / 2
}

// StreamID is the stream a receiver sees another device's track in: the device's id, with .screen for its screen
// share. (A ':' would not survive: SDP stream ids are tokens.)
func StreamID(origin id.ID, screen bool) string {
	if screen {
		return origin.String() + ".screen"
	}
	return origin.String()
}
