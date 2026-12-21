package sfu

import (
	"slices"
	"sync"
	"time"

	"github.com/pion/rtcp"
)

const (
	// ackHistory is how many packets the tracker keeps (seconds of a call's traffic).
	ackHistory = 4096
	// A window of fewer packets measures nothing.
	minProbePackets = 10
	// wireOverhead is what each packet takes on the link besides its RTP bytes: the IPv4 and UDP headers and the
	// SRTP tag. A link's limit counts them, and a padding packet (255 bytes at most) has 14 % more.
	wireOverhead = 20 + 8 + 10
)

// ackTracker keeps what the SFU sent a device (by transport-wide sequence number) and when the device says each
// packet arrived (its transport-cc feedback): how fast a probe went out, and how fast the link delivered it.
type ackTracker struct {
	mu      sync.Mutex
	packets [ackHistory]sentPacket
}

type sentPacket struct {
	seq     uint16
	at      time.Time
	size    int
	arrival time.Time // on the device's clock
	used    bool
	// reported: a feedback said whether it arrived.
	reported bool
}

func newAckTracker() *ackTracker { return &ackTracker{} }

// sent records a packet of size RTP bytes going out.
func (a *ackTracker) sent(seq uint16, at time.Time, size int) {
	a.mu.Lock()
	a.packets[seq%ackHistory] = sentPacket{seq: seq, at: at, size: size + wireOverhead, used: true}
	a.mu.Unlock()
}

// feedback records the arrivals a feedback reports.
func (a *ackTracker) feedback(fb *rtcp.TransportLayerCC) {
	a.mu.Lock()
	defer a.mu.Unlock()
	// The device's clock: the reference time (64 ms units), then a delta for each packet that arrived.
	arrival := time.Unix(0, 0).Add(time.Duration(fb.ReferenceTime) * 64 * time.Millisecond)
	seq, count, delta := fb.BaseSequenceNumber, 0, 0
	status := func(symbol uint16) {
		if count >= int(fb.PacketStatusCount) {
			return
		}
		p := &a.packets[seq%ackHistory]
		mine := p.used && p.seq == seq
		if mine {
			p.reported = true
		}
		if symbol == rtcp.TypeTCCPacketReceivedSmallDelta || symbol == rtcp.TypeTCCPacketReceivedLargeDelta {
			if delta < len(fb.RecvDeltas) {
				arrival = arrival.Add(time.Duration(fb.RecvDeltas[delta].Delta) * time.Microsecond)
				delta++
			}
			if mine {
				p.arrival = arrival
			}
		}
		seq++
		count++
	}
	for _, chunk := range fb.PacketChunks {
		switch c := chunk.(type) {
		case *rtcp.RunLengthChunk:
			for range c.RunLength {
				status(c.PacketStatusSymbol)
			}
		case *rtcp.StatusVectorChunk:
			for _, symbol := range c.SymbolList {
				status(symbol)
			}
		}
	}
}

// window is the rate the packets sent between from and to went out at, and the rate they arrived at (kb/s). done:
// the feedback of nearly all of them came (a window of too few packets is done, at 0 kb/s).
func (a *ackTracker) window(from, to time.Time) (send, recv uint64, done bool) {
	a.mu.Lock()
	var sent []sentPacket
	for _, p := range a.packets {
		if p.used && !p.at.Before(from) && !p.at.After(to) {
			sent = append(sent, p)
		}
	}
	a.mu.Unlock()
	if len(sent) < minProbePackets {
		return 0, 0, true
	}
	reported := 0
	var arrived []sentPacket
	for _, p := range sent {
		if p.reported {
			reported++
		}
		if !p.arrival.IsZero() {
			arrived = append(arrived, p)
		}
	}
	if reported*10 < len(sent)*9 {
		return 0, 0, false
	}
	// What went out between the first and the last send (the last one's bytes go after it), and what came in
	// between the first and the last arrival (the first one's bytes came before it).
	slices.SortFunc(sent, func(x, y sentPacket) int { return x.at.Compare(y.at) })
	send = rate(sent, sent[0].at, sent[len(sent)-1].at, len(sent)-1)
	if len(arrived) < 2 {
		return send, 0, true
	}
	slices.SortFunc(arrived, func(x, y sentPacket) int { return x.arrival.Compare(y.arrival) })
	recv = rate(arrived[1:], arrived[0].arrival, arrived[len(arrived)-1].arrival, len(arrived)-1)
	if recv == 0 {
		recv = send
	}
	return send, recv, true
}

// rate is the kb/s of the first n packets over from–to (0 for no time).
func rate(packets []sentPacket, from, to time.Time, n int) uint64 {
	ms := to.Sub(from).Milliseconds()
	if ms <= 0 {
		return 0
	}
	bytes := 0
	for _, p := range packets[:n] {
		bytes += p.size
	}
	return uint64(bytes) * 8 / uint64(ms)
}
