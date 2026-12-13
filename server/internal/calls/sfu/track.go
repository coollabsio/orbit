package sfu

// track.go: media from a device to the others. Each section a device sends has a read loop (Pion's OnTrack
// goroutine) that writes every packet to the tracks of its receivers, rewritten for each receiver's connection.

import (
	"encoding/binary"
	"strings"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"
)

// receive reads one stream (one layer of a section) of a device and forwards it until the connection closes.
func (s *SFU) receive(p *peer, track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
	defer s.guard(p)
	mid := ""
	for _, transceiver := range p.pc.GetTransceivers() {
		if transceiver.Receiver() == receiver {
			mid = transceiver.Mid()
		}
	}
	in := p.input(mid)
	parameters := receiver.GetParameters()
	info := &inputInfo{codecs: map[uint8]webrtc.RTPCodecParameters{}}
	for _, codec := range parameters.Codecs {
		info.codecs[uint8(codec.PayloadType)] = codec
	}
	codec := track.Codec()
	info.codecs[uint8(codec.PayloadType)] = codec
	for _, extension := range parameters.HeaderExtensions {
		switch extension.URI {
		case sdp.AudioLevelURI:
			info.audioLevel = uint8(extension.ID)
		case videoOrientationURI:
			info.orientation = uint8(extension.ID)
		}
	}
	in.info.Store(info)
	rid := track.RID()
	in.ssrcs.Store(rid, uint32(track.SSRC()))
	layer := layerOfRid(rid)
	for {
		// Read even when nobody receives it: reading runs the interceptors (NACK, the device's congestion control).
		packet, _, err := track.ReadRTP()
		if err != nil {
			return
		}
		if mid != "" {
			s.forward(p, in, mid, layer, packet)
		}
	}
}

// forward sends a packet of origin's section mid (layer) to every device that receives it.
func (s *SFU) forward(origin *peer, in *input, mid string, layer Layer, packet *rtp.Packet) {
	outs := in.outs.Load()
	info := in.info.Load()
	if outs == nil || info == nil || len(packet.Payload) == 0 {
		return
	}
	codec := info.codecs[packet.PayloadType]
	now := s.now()
	for _, o := range *outs {
		if ask, goal := o.forward(packet, layer, codec, info, now); ask {
			s.requestKeyframe(origin, mid, goal, now)
		}
	}
}

// forward sends a packet to this receiver, if it receives that layer. Returns a layer to ask a keyframe of, while a
// wanted layer waits for one.
func (o *trackOut) forward(packet *rtp.Packet, layer Layer, codec webrtc.RTPCodecParameters, info *inputInfo,
	now time.Time,
) (bool, Layer) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.sending {
		return false, Off
	}
	if o.simulcast {
		if o.target == Off {
			return false, Off
		}
		if layer != Off {
			o.seen[layer-1] = now
		}
		goal := LayerGoal(o.seen, o.target, now)
		// A layer switch waits for a keyframe of the new layer; until then the old one goes on.
		if layer == goal && o.current != goal {
			if !keyframe(codec.MimeType, packet.Payload) {
				return true, goal
			}
			o.current = goal
			o.rebase = true
		}
		if o.current == Off || layer != o.current {
			return false, Off
		}
	}
	if o.screen {
		o.bytes += len(packet.Payload)
	}
	seq, ts, newest, ok := o.rewrite(packet)
	if !ok {
		return false, Off
	}
	o.local.write(packet, seq, ts, codec, info)
	if newest {
		o.ended = packet.Marker
	}
	return false, Off
}

// pad sends n padding packets on this stream, which the receiver's estimator counts (probing): between frames, with
// the numbers that come next, so the media after it goes on from them.
func (o *trackOut) pad(n int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.sending || (o.current != Off && !o.ended) || !o.local.isBound() {
		return
	}
	if !o.started {
		// Nothing sent yet: the first packet sent after the padding goes on from it.
		o.started, o.rebase = true, true
	}
	for range n {
		o.seq++
		o.seqOffset++
		o.local.pad(o.seq, o.rtpTs)
	}
	if o.rebase {
		// The next packet sets the numbers anew.
		return
	}
	// The sender's next packet and those after it go after the padding; a late one from before keeps its number.
	next := o.lastIn + 1
	if last := &o.steps[len(o.steps)-1]; last.from == next {
		last.offset = o.seqOffset
		return
	}
	o.steps = append(o.steps, seqStep{from: next, offset: o.seqOffset})
	if len(o.steps) > maxSeqSteps {
		o.steps = append(o.steps[:0], o.steps[1:]...)
	}
}

// rewrite is the sequence number and RTP time the receiver gets: after a layer switch they go on from the last
// packet (one frame, 3000, later), so the receiver sees one stream; after padding, from the padding. newest: no
// packet sent had a later number. Not ok: a packet from before the numbers it would go with (dropped).
func (o *trackOut) rewrite(packet *rtp.Packet) (seq uint16, ts uint32, newest, ok bool) {
	if !o.started {
		o.started, o.rebase = true, false
		o.seq, o.rtpTs = packet.SequenceNumber, packet.Timestamp
		o.steps = append(o.steps[:0], seqStep{from: packet.SequenceNumber})
		o.lastIn = packet.SequenceNumber
		return packet.SequenceNumber, packet.Timestamp, true, true
	}
	if o.rebase {
		o.rebase = false
		o.seqOffset = o.seq + 1 - packet.SequenceNumber
		o.timeOffset = o.rtpTs + 3000 - packet.Timestamp
		o.steps = append(o.steps[:0], seqStep{from: packet.SequenceNumber, offset: o.seqOffset})
		o.lastIn = packet.SequenceNumber - 1
	}
	offset, found := o.offsetOf(packet.SequenceNumber)
	if !found {
		return 0, 0, false, false
	}
	seq, ts = packet.SequenceNumber+offset, packet.Timestamp+o.timeOffset
	if int16(packet.SequenceNumber-o.lastIn) > 0 {
		o.lastIn = packet.SequenceNumber
	}
	newest = int16(seq-o.seq) > 0
	if newest {
		o.seq, o.rtpTs = seq, ts
	}
	return seq, ts, newest, true
}

// offsetOf is the offset of the sender's sequence number seq: that of the last step at or before it.
func (o *trackOut) offsetOf(seq uint16) (uint16, bool) {
	for i := len(o.steps) - 1; i >= 0; i-- {
		if int16(seq-o.steps[i].from) >= 0 {
			return o.steps[i].offset, true
		}
	}
	return 0, false
}

// seqStep: from the sender's sequence number from on, the receiver's are offset more (padding went in between).
type seqStep struct{ from, offset uint16 }

// maxSeqSteps is how many steps a stream keeps: about a second of padding bursts between frames, longer than a
// retransmission takes.
const maxSeqSteps = 64

// localTrack is a track the SFU sends one device: another device's track, written packet by packet.
type localTrack struct {
	id, stream string
	kind       webrtc.RTPCodecType

	mu    sync.Mutex
	bound *binding
}

// binding is where a localTrack writes: its stream on the receiver's connection, and what was negotiated there.
type binding struct {
	ssrc                    uint32
	writer                  webrtc.TrackLocalWriter
	codecs                  []webrtc.RTPCodecParameters
	audioLevel, orientation uint8
	// The receiver's payload type for each sender's (0 for none: such packets are dropped).
	types map[uint8]uint8
	// The payload type of the last packet written (padding goes with it). The trackOut's mutex guards it.
	lastType uint8
}

func (l *localTrack) ID() string                { return l.id }
func (l *localTrack) RID() string               { return "" }
func (l *localTrack) StreamID() string          { return l.stream }
func (l *localTrack) Kind() webrtc.RTPCodecType { return l.kind }

func (l *localTrack) Bind(ctx webrtc.TrackLocalContext) (webrtc.RTPCodecParameters, error) {
	codecs := ctx.CodecParameters()
	if len(codecs) == 0 {
		return webrtc.RTPCodecParameters{}, webrtc.ErrUnsupportedCodec
	}
	b := &binding{ssrc: uint32(ctx.SSRC()), writer: ctx.WriteStream(), codecs: codecs, types: map[uint8]uint8{}}
	for _, extension := range ctx.HeaderExtensions() {
		switch extension.URI {
		case sdp.AudioLevelURI:
			b.audioLevel = uint8(extension.ID)
		case videoOrientationURI:
			b.orientation = uint8(extension.ID)
		}
	}
	l.mu.Lock()
	l.bound = b
	l.mu.Unlock()
	return codecs[0], nil
}

// isBound is whether the track has a stream on the receiver's connection (not while it is renegotiated).
func (l *localTrack) isBound() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bound != nil
}

// pad sends a padding-only packet. The caller holds the trackOut's mutex.
func (l *localTrack) pad(seq uint16, ts uint32) {
	l.mu.Lock()
	b := l.bound
	l.mu.Unlock()
	if b == nil || len(b.codecs) == 0 {
		return
	}
	pt := b.lastType
	if pt == 0 {
		pt = uint8(b.codecs[0].PayloadType)
	}
	// The padding goes as the payload (its last byte its length), so the estimator counts it; paddingInterceptor
	// makes it padding again before the wire.
	payload := make([]byte, paddingBytes)
	payload[paddingBytes-1] = paddingBytes
	header := rtp.Header{Version: 2, Padding: true, PayloadType: pt, SequenceNumber: seq, Timestamp: ts, SSRC: b.ssrc}
	_, _ = b.writer.WriteRTP(&header, payload)
}

func (l *localTrack) Unbind(webrtc.TrackLocalContext) error {
	l.mu.Lock()
	l.bound = nil
	l.mu.Unlock()
	return nil
}

// write sends a packet with the receiver's stream, payload type and header ids. The caller holds the trackOut's
// mutex.
func (l *localTrack) write(packet *rtp.Packet, seq uint16, ts uint32, codec webrtc.RTPCodecParameters,
	info *inputInfo,
) {
	l.mu.Lock()
	b := l.bound
	l.mu.Unlock()
	if b == nil {
		return
	}
	pt := b.payloadType(packet.PayloadType, codec)
	if pt == 0 {
		return
	}
	b.lastType = pt
	header := rtp.Header{Version: 2, Marker: packet.Marker, PayloadType: pt, SequenceNumber: seq, Timestamp: ts,
		SSRC: b.ssrc, CSRC: packet.CSRC}
	// Phones turn their cameras with this header; speaking rings read the audio level.
	for _, ids := range [][2]uint8{{info.audioLevel, b.audioLevel}, {info.orientation, b.orientation}} {
		if ids[0] == 0 || ids[1] == 0 {
			continue
		}
		if value := packet.GetExtension(ids[0]); value != nil {
			_ = header.SetExtension(ids[1], value)
		}
	}
	_, _ = b.writer.WriteRTP(&header, packet.Payload)
}

// payloadType is the receiver's payload type for the sender's codec: the same codec, the same H264 profile and
// packetization when the receiver has it.
func (b *binding) payloadType(sender uint8, codec webrtc.RTPCodecParameters) uint8 {
	if pt, ok := b.types[sender]; ok {
		return pt
	}
	var pt uint8
	for _, c := range b.codecs {
		if !strings.EqualFold(c.MimeType, codec.MimeType) {
			continue
		}
		if pt == 0 {
			pt = uint8(c.PayloadType)
		}
		if sameFormat(c.SDPFmtpLine, codec.SDPFmtpLine) {
			pt = uint8(c.PayloadType)
			break
		}
	}
	b.types[sender] = pt
	return pt
}

// sameFormat is whether two fmtp lines have the same H264 profile and packetization mode.
func sameFormat(a, b string) bool {
	pa, pb := fmtp(a), fmtp(b)
	profile := func(p map[string]string) string {
		return strings.ToLower(p["profile-level-id"])[:min(4, len(p["profile-level-id"]))]
	}
	return pa["packetization-mode"] == pb["packetization-mode"] && profile(pa) == profile(pb)
}

func fmtp(line string) map[string]string {
	values := map[string]string{}
	for _, part := range strings.Split(line, ";") {
		key, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		values[strings.ToLower(key)] = value
	}
	return values
}

// keyframe is whether payload starts a keyframe: VP8 (the start of partition 0, P = 0) or H264 (an SPS or an IDR
// slice, alone, in a STAP-A, or at the start of an FU-A).
func keyframe(mime string, payload []byte) bool {
	switch {
	case strings.EqualFold(mime, webrtc.MimeTypeVP8):
		return vp8Keyframe(payload)
	case strings.EqualFold(mime, webrtc.MimeTypeH264):
		return h264Keyframe(payload)
	}
	return false
}

func vp8Keyframe(payload []byte) bool {
	if len(payload) < 1 {
		return false
	}
	first := payload[0]
	if first&0x10 == 0 || first&0x07 != 0 {
		// Not the start of partition 0.
		return false
	}
	at := 1
	if first&0x80 != 0 {
		if len(payload) < 2 {
			return false
		}
		extension := payload[1]
		at = 2
		if extension&0x80 != 0 { // picture id
			if len(payload) <= at {
				return false
			}
			if payload[at]&0x80 != 0 {
				at += 2
			} else {
				at++
			}
		}
		if extension&0x40 != 0 { // TL0PICIDX
			at++
		}
		if extension&0x30 != 0 { // TID / KEYIDX
			at++
		}
	}
	return len(payload) > at && payload[at]&0x01 == 0
}

func h264Keyframe(payload []byte) bool {
	if len(payload) < 1 {
		return false
	}
	isKey := func(nal byte) bool { return nal == 5 || nal == 7 }
	switch nal := payload[0] & 0x1f; nal {
	case 24: // STAP-A: (size, NAL) pairs
		for at := 1; at+2 < len(payload); {
			size := int(payload[at])<<8 | int(payload[at+1])
			if isKey(payload[at+2] & 0x1f) {
				return true
			}
			at += 2 + size
		}
		return false
	case 28: // FU-A: the start of a fragmented NAL
		return len(payload) > 1 && payload[1]&0x80 != 0 && isKey(payload[1]&0x1f)
	default:
		return isKey(nal)
	}
}

// wireFactory makes the interceptor next to the wire, for each connection: it turns a padding packet's payload
// (written so that the estimator counts its bytes) into the padding Pion's SRTP session writes, and it keeps what
// goes out and what the device's feedback says arrived (trackers, by connection id: the probes' measure).
type wireFactory struct{ trackers *sync.Map }

func (f wireFactory) NewInterceptor(connection string) (interceptor.Interceptor, error) {
	acks := newAckTracker()
	if f.trackers != nil {
		f.trackers.Store(connection, acks)
	}
	return &wireInterceptor{acks: acks}, nil
}

type wireInterceptor struct {
	interceptor.NoOp
	acks *ackTracker
}

// BindLocalStream: a padding packet whose padding is its payload (the forwarded media never has the padding bit) goes
// on with the padding in its header, as Pion's SRTP session writes it. Each packet's transport-wide number (set by
// the interceptors before this one), time and size go to the tracker.
func (w *wireInterceptor) BindLocalStream(
	info *interceptor.StreamInfo, writer interceptor.RTPWriter,
) interceptor.RTPWriter {
	var transport uint8
	for _, extension := range info.RTPHeaderExtensions {
		if extension.URI == sdp.TransportCCURI {
			transport = uint8(extension.ID)
		}
	}
	return interceptor.RTPWriterFunc(func(
		header *rtp.Header, payload []byte, attributes interceptor.Attributes,
	) (int, error) {
		if size := len(payload); header.Padding && header.PaddingSize == 0 && size > 0 && size <= 255 &&
			int(payload[size-1]) == size {
			padded := *header
			padded.PaddingSize = byte(size)
			header, payload = &padded, nil
		}
		if value := header.GetExtension(transport); transport != 0 && len(value) >= 2 {
			size := header.MarshalSize() + len(payload) + int(header.PaddingSize)
			w.acks.sent(binary.BigEndian.Uint16(value), time.Now(), size)
		}
		return writer.Write(header, payload, attributes)
	})
}

// BindRTCPReader gives the tracker the device's transport-wide feedback.
func (w *wireInterceptor) BindRTCPReader(reader interceptor.RTCPReader) interceptor.RTCPReader {
	return interceptor.RTCPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		n, attributes, err := reader.Read(b, a)
		if err != nil {
			return n, attributes, err
		}
		if attributes == nil {
			attributes = interceptor.Attributes{}
		}
		if packets, err := attributes.GetRTCPPackets(b[:n]); err == nil {
			for _, packet := range packets {
				if feedback, ok := packet.(*rtcp.TransportLayerCC); ok {
					w.acks.feedback(feedback)
				}
			}
		}
		return n, attributes, nil
	})
}
