package sfu

import (
	"testing"
	"time"

	"github.com/pion/rtcp"
)

func TestTheAckTrackerMeasuresWhatWasSentAndWhatArrived(t *testing.T) {
	a := newAckTracker()
	start := time.Now()
	// 20 packets of 1000 bytes, one every 10 ms (800 kb/s); the link delivers one every 20 ms (400 kb/s), and
	// packet 25 is lost.
	for i := range 20 {
		a.sent(uint16(10+i), start.Add(time.Duration(i)*10*time.Millisecond), 1000)
	}
	before := start.Add(-time.Millisecond)
	end := start.Add(200 * time.Millisecond)
	if _, _, done := a.window(before, end); done {
		t.Fatal("measured before any feedback")
	}
	deltas := []*rtcp.RecvDelta{}
	symbols := []uint16{}
	for i := range 20 {
		if i == 15 {
			symbols = append(symbols, rtcp.TypeTCCPacketNotReceived)
			continue
		}
		symbols = append(symbols, rtcp.TypeTCCPacketReceivedSmallDelta)
		// A packet the link dropped took no time of it.
		delta := int64(20_000)
		if i == 0 {
			delta = 0
		}
		deltas = append(deltas, &rtcp.RecvDelta{Type: rtcp.TypeTCCPacketReceivedSmallDelta, Delta: delta})
	}
	feedback := &rtcp.TransportLayerCC{BaseSequenceNumber: 10, PacketStatusCount: 20, ReferenceTime: 7,
		PacketChunks: []rtcp.PacketStatusChunk{
			&rtcp.StatusVectorChunk{SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit, SymbolList: symbols[:7]},
			&rtcp.StatusVectorChunk{SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit, SymbolList: symbols[7:14]},
			&rtcp.StatusVectorChunk{SymbolSize: rtcp.TypeTCCSymbolSizeTwoBit, SymbolList: symbols[14:]},
		},
		RecvDeltas: deltas,
	}
	a.feedback(feedback)
	send, recv, done := a.window(before, end)
	// 19 intervals of 10 ms carry 19 packets; 18 intervals of 20 ms the 18 after the first arrival. Each is 1000
	// bytes and 38 more on the link (IP, UDP and the SRTP tag): a link's limit counts them, and a small padding
	// packet has a lot of them.
	if !done || send != 830 || recv != 415 {
		t.Fatalf("send %d kb/s, received %d kb/s, done %v", send, recv, done)
	}
	// Packets outside the window do not count.
	if send, _, _ := a.window(end, end.Add(time.Second)); send != 0 {
		t.Fatalf("an empty window sent %d kb/s", send)
	}
}
