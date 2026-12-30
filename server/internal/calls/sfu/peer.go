package sfu

// peer.go: one device's connection to the SFU: the tracks it sends, the tracks of the others it receives, its layer
// wishes and its bandwidth estimate. Everything here runs in the engine, but for the fields under a mutex.

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

const (
	// A device sends at most this many tracks of each kind: microphone and screen audio, camera and screen video.
	maxTracksPerKind = 2
	// A connection that never connects, or stays disconnected this long, closes.
	deadAfter = 30 * time.Second
	// An offer of the SFU with no answer for this long: the device lost it for good, and the connection closes so that
	// the device makes a new one.
	answerWithin = 30 * time.Second
	// How often the bitrate of the screen shares a device receives is measured.
	measureEvery = time.Second
	// At most one keyframe request a second for each layer of a track.
	keyframeEvery = time.Second
	// The longest the SFU waits for its candidates before it sends a description.
	gatherWithin = 2 * time.Second
	// A camera that stepped down steps up again after layerUpHold at the earliest: an estimate swings around a layer's
	// rate, and each switch costs a keyframe and a jump in the picture.
	layerUpHold = 5 * time.Second
	// A camera steps up when the layer fits in stepUpPercent of the estimate, and stays while it fits in 90 %.
	stepUpPercent = 65
	// Padding (probing) goes out every padEvery, in packets of paddingBytes, at most maxPadPackets at a time.
	padEvery      = 20 * time.Millisecond
	paddingBytes  = 255
	maxPadPackets = 80
	// The prober looks at the link every probeLookTicks padding ticks (100 ms).
	probeLookTicks = 5
)

// trackIn is a track a device sends.
type trackIn struct {
	mid       string
	kind      webrtc.RTPCodecType
	screen    bool
	simulcast bool
}

type outState uint8

const (
	toOpen outState = iota
	negotiating
	open
	// The sender paused it (camera off, share ended): the section stays, so turning it on again adds nothing to the
	// offers.
	toPause
	negotiatingPause
	paused
	toResume
	toStop
	negotiatingStop
)

// trackOut is another device's track, sent to this device.
type trackOut struct {
	origin    *peer
	originMid string
	kind      webrtc.RTPCodecType
	screen    bool
	simulcast bool
	local     *localTrack

	// The engine's.
	state       outState
	transceiver *webrtc.RTPTransceiver // nil until it is offered
	sender      *webrtc.RTPSender
	// detached: the pause took the track off its transceiver; only a resume puts it back.
	detached bool
	kbps     uint64

	// The forwarding state, shared with the sender's read loop.
	mu      sync.Mutex
	sending bool
	// The layer forwarded now, and the one wanted next (switched on its next keyframe; Off is off).
	current, target Layer
	// When a packet of each layer (low, medium, high) last came.
	seen [3]time.Time
	// Sequence numbers and RTP times go on from the last packet sent, also across a layer switch.
	started, rebase bool
	// ended: the last packet sent ended its frame (padding may follow).
	ended             bool
	seqOffset, seq    uint16
	timeOffset, rtpTs uint32
	// The offsets of the sender's numbers (padding moves them on) and its last number sent.
	steps  []seqStep
	lastIn uint16
	// Forwarded since the last measurement.
	bytes int
}

// sends is whether it is not paused or stopped, nor on its way there.
func (o *trackOut) sends() bool {
	return o.state == toOpen || o.state == negotiating || o.state == open || o.state == toResume
}

// input is what a sender's read loop of one of its sections needs: the receivers, the codecs and header ids of the
// section, and the sender's stream of each layer (for keyframe requests).
type input struct {
	active atomic.Bool
	outs   atomic.Pointer[[]*trackOut]
	info   atomic.Pointer[inputInfo]
	ssrcs  sync.Map // rid -> uint32
}

type inputInfo struct {
	codecs                  map[uint8]webrtc.RTPCodecParameters
	audioLevel, orientation uint8
}

type peer struct {
	id   id.ID
	call id.ID
	pc   *webrtc.PeerConnection
	// The client's name of this connection: a new one replaces it, and what belongs to another one is ignored.
	connection *string
	// The SFU's offer waits for its answer, since pendingSince.
	pending      bool
	pendingSince time.Time
	// The stream id and the mids of the device's screen share (its descriptions say which).
	screenStream *string
	screenMids   []string
	tracksIn     []trackIn
	// The device's last description, as it sent it: Pion gets its paused sections as sending (see keepReceiving).
	remote string
	// Tracks the device stopped sending; one may send again on the same transceiver.
	paused []trackIn
	// Sections the device sends more of a kind than it may.
	refused   map[string]bool
	tracksOut []*trackOut
	// The layer it wants of each other device's camera; Low until it says.
	wants        map[id.ID]Layer
	estimateKbps uint64
	// Pion's estimate; the probes that go past it; what the wanted layers need while a camera is below them.
	gccKbps  uint64
	probe    prober
	goalKbps uint64
	capKbps  uint64
	// No camera steps up before upAfter (one stepped down for the link).
	upAfter   time.Time
	measured  time.Time
	created   time.Time
	connected bool
	// Since when ICE is disconnected (zero: it is not).
	lostSince time.Time
	// dead: it closes at the next settle; gone: it left its room.
	dead, gone bool

	inputs sync.Map // mid -> *input

	// The padding its pacer sends (nil: none), and the end of the pacer.
	padding atomic.Pointer[padPlan]
	done    chan struct{}
	// Pion's delay signal and loss for this connection, and what went out and arrived (either nil: no probing).
	stats atomic.Pointer[func() (usage string, loss float64)]
	acks  *ackTracker

	keyframesMu    sync.Mutex
	keyframesAsked map[string]time.Time
}

func (p *peer) input(mid string) *input {
	if in, ok := p.inputs.Load(mid); ok {
		return in.(*input)
	}
	in, _ := p.inputs.LoadOrStore(mid, &input{})
	return in.(*input)
}

// replacedBy is whether an offer with this connection name is for another connection than this one.
func (p *peer) replacedBy(connection *string) bool {
	return connection != nil && (p.connection == nil || *connection != *p.connection)
}

// isDead: a connection that failed, never connected, lost ICE, or did not answer an offer, for 30 seconds.
func (p *peer) isDead(now time.Time) bool {
	return p.dead ||
		(!p.connected && now.Sub(p.created) > deadAfter) ||
		(!p.lostSince.IsZero() && now.Sub(p.lostSince) > deadAfter) ||
		(p.pending && now.Sub(p.pendingSince) > answerWithin)
}

// description is a description as the clients send it: an offer or an answer, and the screen share's stream id or
// mids.
type description struct {
	Type       string   `json:"type"`
	SDP        string   `json:"sdp"`
	Screen     *string  `json:"screen"`
	Screens    []string `json:"screens"`
	Connection *string  `json:"connection"`
}

// offeredConnection is the connection an offer opens, when the client names it.
func offeredConnection(payload string) *string {
	var d description
	if json.Unmarshal([]byte(payload), &d) != nil || d.Type != "offer" {
		return nil
	}
	return d.Connection
}

// newPeer opens the SFU's side of a device's connection.
func (s *SFU) newPeer(call, participant id.ID, connection *string) (*peer, error) {
	pc, err := s.api.NewPeerConnection(webrtc.Configuration{Certificates: []webrtc.Certificate{s.cert}})
	if err != nil {
		return nil, err
	}
	now := s.now()
	p := &peer{
		id: participant, call: call, pc: pc, connection: connection, refused: map[string]bool{},
		wants: map[id.ID]Layer{}, estimateKbps: 300, gccKbps: 300, capKbps: s.capKbps, measured: now, created: now,
		keyframesAsked: map[string]time.Time{}, done: make(chan struct{}),
	}
	if acks, ok := s.trackers.LoadAndDelete(pc.ID()); ok {
		p.acks = acks.(*ackTracker)
	}
	if estimator, ok := s.estimators.LoadAndDelete(pc.ID()); ok {
		if stats, ok := estimator.(interface{ GetStats() map[string]any }); ok && !s.fixedEstimates.Load() {
			read := func() (string, float64) {
				values := stats.GetStats()
				usage, _ := values["usage"].(string)
				loss, _ := values["averageLoss"].(float64)
				return usage, loss
			}
			p.stats.Store(&read)
		}
		estimator.(interface{ OnTargetBitrateChange(func(int)) }).OnTargetBitrateChange(func(bps int) {
			if s.fixedEstimates.Load() {
				return
			}
			s.post(call, func() {
				if !p.gone {
					s.estimated(p, uint64(max(bps, 0))/1000)
				}
			})
		})
	}
	// Pion calls these from its own goroutines, some while it holds its locks: they only queue work for the engine.
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		s.post(call, func() {
			switch {
			case p.gone:
			case state == webrtc.PeerConnectionStateConnected:
				// Its tracks reach the others from now on (see followDirections).
				p.connected = true
				s.followDirections(p)
			case state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed:
				p.dead = true
			}
		})
	})
	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		s.post(call, func() {
			if p.gone {
				return
			}
			if state == webrtc.ICEConnectionStateDisconnected {
				p.lostSince = s.now()
			} else {
				p.lostSince = time.Time{}
			}
		})
	})
	pc.OnDataChannel(func(channel *webrtc.DataChannel) {
		channel.OnMessage(func(message webrtc.DataChannelMessage) {
			data := message.Data
			s.post(call, func() {
				if !p.gone {
					s.wished(p, data)
				}
			})
		})
	})
	pc.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) { s.receive(p, track, receiver) })
	go s.pace(p)
	return p, nil
}

// close closes the connection, away from the engine (Pion's Close waits for its goroutines).
func (p *peer) close() {
	if !p.gone {
		close(p.done)
	}
	p.gone = true
	p.inputs.Range(func(_, value any) bool {
		value.(*input).outs.Store(nil)
		return true
	})
	senders := make([]*webrtc.RTPSender, 0, len(p.tracksOut))
	for _, o := range p.tracksOut {
		if o.sender != nil {
			senders = append(senders, o.sender)
		}
	}
	go func() {
		// A paused track's sender is not on its transceiver: Close would not stop it.
		for _, sender := range senders {
			_ = sender.Stop()
		}
		_ = p.pc.Close()
	}()
}

func (p *peer) payload(kind, sdpText string) string {
	text, _ := json.Marshal(struct {
		Type       string  `json:"type"`
		SDP        string  `json:"sdp"`
		Connection *string `json:"connection"`
	}{kind, sdpText, p.connection})
	return string(text)
}

// local is the SFU's description once its candidates are in.
func local(pc *webrtc.PeerConnection) string {
	select {
	case <-webrtc.GatheringCompletePromise(pc):
	case <-time.After(gatherWithin):
	}
	return pc.LocalDescription().SDP
}

// describe takes a description from the device. Returns the answer to send back, if it was an offer it takes.
func (s *SFU) describe(p *peer, payload string) string {
	var d description
	if json.Unmarshal([]byte(payload), &d) != nil {
		return ""
	}
	// What the device's earlier connection still had on its way.
	if p.replacedBy(d.Connection) {
		return ""
	}
	answer, err := s.take(p, d)
	if err != nil {
		// The two sides no longer agree: the connection closes, and the device makes a new one.
		slog.Debug("SFU description not taken", "participant", p.id.String(), "kind", d.Type, "error", err.Error())
		p.dead = true
	}
	return answer
}

// take applies a description; returns the answer to send, if there is one.
func (s *SFU) take(p *peer, d description) (string, error) {
	switch d.Type {
	case "offer":
		// Glare: the SFU is the impolite side and keeps its own offer; the device rolls back, answers it, and offers
		// again.
		if p.pending {
			return "", nil
		}
		p.screenStream = d.Screen
		p.screenMids = d.Screens
		offer, kept := p.keepReceiving(d.SDP)
		if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
			return "", err
		}
		p.remote = d.SDP
		answer, err := p.pc.CreateAnswer(nil)
		if err != nil {
			return "", err
		}
		if err := p.pc.SetLocalDescription(answer); err != nil {
			return "", err
		}
		// The device paused these sections: the answer says so, whatever Pion was told.
		answerText, _ := redirect(local(p.pc), kept, map[string]string{"recvonly": "inactive"})
		text := p.payload("answer", answerText)
		s.followDirections(p)
		return text, nil
	case "answer":
		// An answer sent twice: the first one counted.
		if !p.pending {
			return "", nil
		}
		p.pending = false
		answer, _ := p.keepReceiving(d.SDP)
		if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
			return "", err
		}
		p.remote = d.SDP
		kept := p.tracksOut[:0]
		for _, o := range p.tracksOut {
			switch o.state {
			case negotiating:
				o.state = open
			case negotiatingPause:
				o.state = paused
			case negotiatingStop:
				continue
			}
			kept = append(kept, o)
		}
		clear(p.tracksOut[len(kept):])
		p.tracksOut = kept
		s.followDirections(p)
	}
	return "", nil
}

// negotiate offers the tracks to add, pause, resume or stop, when nothing is being negotiated.
func (s *SFU) negotiate(p *peer) error {
	if p.pending || p.dead {
		return nil
	}
	changed := false
	for _, o := range p.tracksOut {
		switch o.state {
		case toOpen:
			transceiver, err := p.pc.AddTransceiverFromTrack(o.local, webrtc.RTPTransceiverInit{
				Direction: webrtc.RTPTransceiverDirectionSendonly,
			})
			if err != nil {
				return err
			}
			o.transceiver, o.sender = transceiver, transceiver.Sender()
			go s.readRTCP(p, o, o.sender)
			o.state = negotiating
		case toPause:
			// Off its transceiver, the sender stays (with its stream), and the section goes inactive.
			if err := o.transceiver.SetSender(o.sender, nil); err != nil {
				return err
			}
			o.detached = true
			o.state = negotiatingPause
		case toResume:
			if err := o.transceiver.SetSender(o.sender, o.local); err != nil {
				return err
			}
			o.detached = false
			o.state = negotiating
		case toStop:
			_ = o.sender.Stop()
			if err := o.transceiver.Stop(); err != nil {
				return err
			}
			o.state = negotiatingStop
		default:
			continue
		}
		changed = true
	}
	if !changed {
		return nil
	}
	offer, err := p.pc.CreateOffer(nil)
	if err != nil {
		return err
	}
	if err := p.pc.SetLocalDescription(offer); err != nil {
		return err
	}
	p.pending = true
	p.pendingSince = s.now()
	s.send(p.call, p.id, p.payload("offer", local(p.pc)))
	return nil
}

// section is a media section of the device's description, as the SFU needs it.
type section struct {
	mid       string
	kind      webrtc.RTPCodecType
	sends     bool
	simulcast bool
	stream    string
}

// keepReceiving is the description Pion gets: the sections the device sent and now pauses (inactive, or recvonly as
// removeTrack leaves them) still send. Pion stops the receiver of a section that does not send, and a device that
// sends again goes on with the same streams: a browser without the mid and rid of a new stream (only in its first
// packets), so Pion would never find them again; a device whose packets come before its offer gets a new transceiver
// of Pion's, with no mid. str0m (the Rust SFU) keeps its receivers. Returns the mids it changed.
func (p *peer) keepReceiving(text string) (string, map[string]bool) {
	mids := map[string]bool{}
	for _, t := range p.tracksIn {
		mids[t.mid] = true
	}
	for _, t := range p.paused {
		mids[t.mid] = true
	}
	text, changed := redirect(text, mids, map[string]string{"inactive": "sendonly", "recvonly": "sendrecv"})
	if previous := p.pc.RemoteDescription(); previous != nil {
		text = keepStreams(text, previous.SDP, changed)
	}
	return text, changed
}

// keepStreams gives the sections of mids that name no stream (a device leaves them out of a section that does not
// send) the streams (a=ssrc, a=ssrc-group) of the same section in previous.
func keepStreams(text, previous string, mids map[string]bool) string {
	if len(mids) == 0 {
		return text
	}
	streams := map[string][]string{}
	for _, section := range splitSections(sdpLines(previous)) {
		for _, line := range section.lines {
			if strings.HasPrefix(line, "a=ssrc:") || strings.HasPrefix(line, "a=ssrc-group:") {
				streams[section.mid] = append(streams[section.mid], line)
			}
		}
	}
	var out []string
	for _, section := range splitSections(sdpLines(text)) {
		lines := section.lines
		named := slices.ContainsFunc(lines, func(line string) bool {
			return strings.HasPrefix(line, "a=ssrc:") || strings.HasPrefix(line, "a=rid:")
		})
		if mids[section.mid] && !named && len(streams[section.mid]) > 0 {
			// Before the empty line that ends the description, if it is the last section.
			end := len(lines)
			for end > 0 && lines[end-1] == "" {
				end--
			}
			lines = append(append(append([]string{}, lines[:end]...), streams[section.mid]...), lines[end:]...)
		}
		out = append(out, lines...)
	}
	return strings.Join(out, "\r\n")
}

// sdpLines are the lines of a description, ended by CRLF or (from some clients) a bare LF; they are joined with
// CRLF again.
func sdpLines(text string) []string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSuffix(line, "\r")
	}
	return lines
}

// sdpSection is a part of a description: the session part (mid "") or a media section.
type sdpSection struct {
	mid   string
	lines []string
}

func splitSections(lines []string) []sdpSection {
	sections := []sdpSection{{}}
	for _, line := range lines {
		if strings.HasPrefix(line, "m=") {
			sections = append(sections, sdpSection{})
		}
		last := &sections[len(sections)-1]
		last.lines = append(last.lines, line)
		if value, ok := strings.CutPrefix(line, "a=mid:"); ok && len(sections) > 1 {
			last.mid = value
		}
	}
	return sections
}

// redirect changes the directions of the (not rejected) sections of mids (from: to); returns the description and the
// mids it changed.
func redirect(text string, mids map[string]bool, directions map[string]string) (string, map[string]bool) {
	changed := map[string]bool{}
	if len(mids) == 0 {
		return text, changed
	}
	lines := sdpLines(text)
	start := -1
	flush := func(end int) {
		if start < 0 {
			return
		}
		section := lines[start:end]
		if fields := strings.Fields(section[0]); len(fields) < 2 || fields[1] == "0" {
			return
		}
		mid, direction := "", -1
		for i, line := range section {
			if value, ok := strings.CutPrefix(line, "a=mid:"); ok {
				mid = value
			}
			if _, ok := directions[strings.TrimPrefix(line, "a=")]; ok && strings.HasPrefix(line, "a=") {
				direction = i
			}
		}
		if direction >= 0 && mids[mid] {
			section[direction] = "a=" + directions[strings.TrimPrefix(section[direction], "a=")]
			changed[mid] = true
		}
	}
	for i, line := range lines {
		if strings.HasPrefix(line, "m=") {
			flush(i)
			start = i
		}
	}
	flush(len(lines))
	return strings.Join(lines, "\r\n"), changed
}

// remoteSections are the media sections of the device's last description, as it sent it.
func remoteSections(text string) []section {
	if text == "" {
		return nil
	}
	parsed := &sdp.SessionDescription{}
	if err := parsed.UnmarshalString(text); err != nil {
		return nil
	}
	var sections []section
	for _, media := range parsed.MediaDescriptions {
		kind := webrtc.NewRTPCodecType(media.MediaName.Media)
		mid, _ := media.Attribute("mid")
		if kind == 0 || mid == "" {
			continue
		}
		direction := "sendrecv"
		for _, d := range []string{"sendrecv", "sendonly", "recvonly", "inactive"} {
			if _, ok := media.Attribute(d); ok {
				direction = d
			}
		}
		_, simulcast := media.Attribute("simulcast")
		stream := ""
		if msid, ok := media.Attribute("msid"); ok {
			stream, _, _ = strings.Cut(msid, " ")
		}
		sections = append(sections, section{
			mid: mid, kind: kind, simulcast: simulcast, stream: stream,
			sends: media.MediaName.Port.Value != 0 && (direction == "sendrecv" || direction == "sendonly"),
		})
	}
	return sections
}

// followDirections follows the device's sections after a description: tracks it starts, pauses (camera off, share
// ended), or sends again on their transceivers. Not before the connection is up, as with str0m (the Rust SFU): the
// others are never offered the tracks of a device that does not connect.
func (s *SFU) followDirections(p *peer) {
	if !p.connected {
		return
	}
	sections := remoteSections(p.remote)
	sending := map[string]section{}
	for _, sec := range sections {
		if sec.sends {
			sending[sec.mid] = sec
		}
	}
	var still []trackIn
	for _, t := range p.tracksIn {
		if _, ok := sending[t.mid]; ok {
			still = append(still, t)
			continue
		}
		p.input(t.mid).active.Store(false)
		p.paused = append(p.paused, t)
		mid := t.mid
		for _, other := range s.rooms[p.call] {
			if other != p {
				s.closeTracksOf(other, p.id, &mid)
			}
		}
	}
	p.tracksIn = still
	var stillPaused []trackIn
	resumed := []section{}
	for _, t := range p.paused {
		if sec, ok := sending[t.mid]; ok {
			sec.simulcast = t.simulcast
			resumed = append(resumed, sec)
		} else {
			stillPaused = append(stillPaused, t)
		}
	}
	p.paused = stillPaused
	for _, sec := range resumed {
		s.trackIn(p, sec)
	}
	for _, sec := range sections {
		known := slices.ContainsFunc(p.tracksIn, func(t trackIn) bool { return t.mid == sec.mid }) ||
			slices.ContainsFunc(p.paused, func(t trackIn) bool { return t.mid == sec.mid })
		if sec.sends && !known && !p.refused[sec.mid] {
			s.trackIn(p, sec)
		}
	}
}

// trackIn is a track the device sends: the others get it, unless the device already sends as many of its kind.
func (s *SFU) trackIn(p *peer, sec section) {
	same := 0
	for _, t := range p.tracksIn {
		if t.kind == sec.kind {
			same++
		}
	}
	if same >= maxTracksPerKind {
		p.refused[sec.mid] = true
		return
	}
	t := trackIn{
		mid: sec.mid, kind: sec.kind, simulcast: sec.simulcast,
		screen: slices.Contains(p.screenMids, sec.mid) || (p.screenStream != nil && sec.stream == *p.screenStream),
	}
	p.tracksIn = append(p.tracksIn, t)
	p.input(t.mid).active.Store(true)
	for _, other := range s.rooms[p.call] {
		if other != p {
			s.openTrack(other, p, t)
		}
	}
}

// openTrack makes origin's track one that p receives; a video asks its sender for a keyframe.
func (s *SFU) openTrack(p, origin *peer, t trackIn) {
	first := Off
	if t.simulcast {
		first = Low
	}
	resumed := false
	for _, o := range p.tracksOut {
		if o.origin != origin || o.originMid != t.mid {
			continue
		}
		// The sender turned it on again: its section is still here.
		switch o.state {
		case toPause:
			// Not paused yet; unless it was paused before and never resumed (turned on and off while the device
			// negotiated): then the track is off its transceiver.
			if o.detached {
				o.state = toResume
			} else {
				o.state = open
			}
		case negotiatingPause, paused:
			o.state = toResume
		default:
			continue
		}
		o.mu.Lock()
		o.current, o.target, o.seen = Off, first, [3]time.Time{}
		o.mu.Unlock()
		resumed = true
		break
	}
	if !resumed {
		p.tracksOut = append(p.tracksOut, &trackOut{
			origin: origin, originMid: t.mid, kind: t.kind, screen: t.screen, simulcast: t.simulcast,
			local: &localTrack{id: id.New().String(), stream: StreamID(origin.id, t.screen), kind: t.kind},
			state: toOpen, target: first,
		})
	}
	if t.kind == webrtc.RTPCodecTypeVideo {
		s.requestKeyframe(origin, t.mid, first, s.now())
	}
	s.chooseLayers(p)
}

// closeTracksOf: origin stopped sending its track mid (it pauses here), or left (mid is nil: its tracks stop here).
func (s *SFU) closeTracksOf(p *peer, origin id.ID, mid *string) {
	if mid == nil {
		delete(p.wants, origin)
	}
	kept := p.tracksOut[:0]
	for _, o := range p.tracksOut {
		if o.origin.id != origin || (mid != nil && *mid != o.originMid) {
			kept = append(kept, o)
			continue
		}
		if o.transceiver == nil {
			// Never offered.
			continue
		}
		if mid == nil {
			if o.state != negotiatingStop {
				o.state = toStop
			}
		} else if o.state == open || o.state == negotiating || o.state == toResume {
			o.state = toPause
		}
		kept = append(kept, o)
	}
	clear(p.tracksOut[len(kept):])
	p.tracksOut = kept
}

// wished takes the layers a device wants ({"want":{"<device>":"h"}}).
func (s *SFU) wished(p *peer, data []byte) {
	var wishes struct {
		Want map[string]Layer `json:"want"`
	}
	if json.Unmarshal(data, &wishes) != nil {
		return
	}
	for key, layer := range wishes.Want {
		if origin, err := id.Parse(key); err == nil {
			p.wants[origin] = layer
		}
	}
	s.chooseLayers(p)
}

// estimated takes a new bandwidth estimate of the connection to the device.
func (s *SFU) estimated(p *peer, kbps uint64) {
	p.gccKbps = kbps
	p.estimateKbps = p.probe.estimate(kbps)
	s.chooseLayers(p)
}

// chooseLayers picks the layer of each camera from the wishes and the estimate. A new target asks its sender for a
// keyframe.
func (s *SFU) chooseLayers(p *peer) {
	var audio, screens uint64
	for _, o := range p.tracksOut {
		if !o.sends() {
			continue
		}
		if o.kind == webrtc.RTPCodecTypeAudio {
			audio++
		} else if o.screen {
			screens += o.kbps
		}
	}
	fixed := audio*40 + screens
	budget := uint64(0)
	if limit := p.estimateKbps * 9 / 10; limit > fixed {
		budget = limit - fixed
	}
	var cameras []*trackOut
	var wants []Layer
	for _, o := range p.tracksOut {
		if o.simulcast && o.sends() {
			cameras = append(cameras, o)
			want, ok := p.wants[o.origin.id]
			if !ok {
				want = Low
			}
			wants = append(wants, want)
		}
	}
	picked := Pick(wants, budget, p.capKbps)
	// A step up needs room to spare (stepUpPercent of the estimate); a layer stays while it fits in 90 %. An
	// estimate swings around what the link carries (down to 85 % of what it measured), and a layer right at its edge
	// would come and go: each switch costs a keyframe and a jump in the picture.
	spare := p.estimateKbps * stepUpPercent / 100
	roomy := Pick(wants, spare-min(fixed, spare), p.capKbps)
	now := s.now()
	for i, o := range cameras {
		o.mu.Lock()
		current := o.target
		o.mu.Unlock()
		switch {
		case picked[i] > current && now.Before(p.upAfter):
			picked[i] = current
		case picked[i] > current:
			picked[i] = max(current, min(picked[i], roomy[i]))
		case picked[i] < current && picked[i] < wants[i]:
			// Down for the link, not for a wish: no step up for a while.
			p.upAfter = now.Add(layerUpHold)
		}
	}
	s.planPadding(p, cameras, wants, picked, fixed)
	for i, o := range cameras {
		layer := picked[i]
		o.mu.Lock()
		if o.target == layer {
			o.mu.Unlock()
			continue
		}
		o.target = layer
		if layer == Off {
			// Off: nothing more is forwarded.
			o.current = Off
		}
		o.mu.Unlock()
		if layer != Off {
			s.requestKeyframe(o.origin, o.originMid, layer, now)
		}
	}
}

// padPlan is the padding a device's pacer sends: kbps on one of its cameras.
type padPlan struct {
	out  *trackOut
	kbps uint64
}

// planPadding sets the padding that probes a device's link while a camera is below the layer it wants (as str0m
// probed toward its desired rate). Pion's estimator does not probe, and it never goes above 1.5 × what it
// measures: a receiver whose cameras went down (a slow link) would never see them again. What is sent goes up to
// the estimate, at most to where the wanted layers fit in stepUpPercent of it. fixed is the audio and the shares
// sent.
func (s *SFU) planPadding(p *peer, cameras []*trackOut, wants, picked []Layer, fixed uint64) {
	var wanted, sent uint64
	below := false
	for i := range cameras {
		wanted += wants[i].Kbps(p.capKbps)
		sent += picked[i].Kbps(p.capKbps)
		below = below || picked[i] < wants[i]
	}
	goal := (wanted+fixed)*100/stepUpPercent + 1
	p.goalKbps = 0
	if below {
		p.goalKbps = goal
	}
	limit := min(goal, p.probe.ceiling(p.gccKbps))
	if !below || limit <= sent+fixed {
		p.padding.Store(nil)
		return
	}
	p.padding.Store(&padPlan{out: cameras[0], kbps: limit - sent - fixed})
}

// guard, deferred first in each goroutine of a connection, turns a panic into the end of that connection only: the
// engine closes it, and its device connects again.
func (s *SFU) guard(p *peer) {
	if r := recover(); r != nil {
		slog.Error("a call SFU connection failed; it connects again", "panic", fmt.Sprint(r))
		s.post(p.call, func() { p.dead = true })
	}
}

// pace sends a device's padding, every padEvery, until its connection closes.
func (s *SFU) pace(p *peer) {
	defer s.guard(p)
	ticker := time.NewTicker(padEvery)
	defer ticker.Stop()
	var credit float64
	for tick := 0; ; tick++ {
		select {
		case <-p.done:
			return
		case <-ticker.C:
		}
		if read := p.stats.Load(); read != nil && p.acks != nil && tick%probeLookTicks == 0 {
			usage, loss := (*read)()
			s.post(p.call, func() {
				if !p.gone {
					s.look(p, usage, loss)
				}
			})
		}
		plan := p.padding.Load()
		if plan == nil {
			credit = 0
			continue
		}
		credit += float64(plan.kbps) * 1000 / 8 * padEvery.Seconds()
		n := int(credit / paddingBytes)
		if n == 0 {
			continue
		}
		credit -= float64(n * paddingBytes)
		if n > maxPadPackets {
			n, credit = maxPadPackets, 0
		}
		plan.out.pad(n)
	}
}

// look gives the prober what Pion sees of the link now; a probe that starts or ends changes the padding, and one
// the link carried the estimate.
func (s *SFU) look(p *peer, usage string, loss float64) {
	estimate, ceiling := p.estimateKbps, p.probe.ceiling(p.gccKbps)
	p.probe.step(s.now(), p.gccKbps, p.goalKbps, usage, loss, p.acks.window)
	p.estimateKbps = p.probe.estimate(p.gccKbps)
	if p.estimateKbps != estimate || p.probe.ceiling(p.gccKbps) != ceiling {
		s.chooseLayers(p)
	}
}

// measure finds what the screen shares the device receives need: their bitrate of the last second, going down
// slowly. Cameras get the rest (a share that stands still needs little).
func (s *SFU) measure(p *peer, now time.Time) {
	elapsed := now.Sub(p.measured)
	if elapsed < measureEvery {
		return
	}
	p.measured = now
	screens := false
	for _, o := range p.tracksOut {
		o.mu.Lock()
		bytes := o.bytes
		o.bytes = 0
		o.mu.Unlock()
		o.kbps = ScreenNeed(o.kbps, uint64(bytes)*8/uint64(max(elapsed.Milliseconds(), 1)))
		screens = screens || o.screen
	}
	if screens {
		s.chooseLayers(p)
	}
}

// requestKeyframe asks the device for a keyframe of its track mid (layer), at most once a second for each layer.
// Safe from any goroutine.
func (s *SFU) requestKeyframe(p *peer, mid string, layer Layer, now time.Time) {
	in := p.input(mid)
	if !in.active.Load() {
		return
	}
	ssrc, ok := in.ssrcs.Load(layer.Rid())
	if !ok {
		return
	}
	key := mid + "/" + layer.Rid()
	p.keyframesMu.Lock()
	defer p.keyframesMu.Unlock()
	if at, ok := p.keyframesAsked[key]; ok && now.Sub(at) < keyframeEvery {
		return
	}
	if p.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc.(uint32)}}) == nil {
		p.keyframesAsked[key] = now
	}
}

// readRTCP reads what the device says of a track it receives: its keyframe requests go to the track's sender.
func (s *SFU) readRTCP(p *peer, o *trackOut, sender *webrtc.RTPSender) {
	defer s.guard(p)
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, packet := range packets {
			switch packet.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				layer := Off
				if o.simulcast {
					o.mu.Lock()
					layer = o.current
					if layer == Off {
						layer = o.target
					}
					o.mu.Unlock()
				}
				s.requestKeyframe(o.origin, o.originMid, layer, s.now())
			}
		}
	}
}
