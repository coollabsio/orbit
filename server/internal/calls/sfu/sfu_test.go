package sfu

// The SFU with real connections: Pion clients in this process connect over loopback UDP, like the Rust tests' str0m
// clients did.

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// start runs an SFU on a free loopback port until the test ends.
func start(t *testing.T, now func() time.Time) (*SFU, <-chan Out) {
	t.Helper()
	address := netip.MustParseAddrPort("127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	s, out, err := Start(ctx, Options{Bind: address, Public: address, CapKbps: 2500, Now: now})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(cancel)
	return s, out
}

var (
	clientAPIOnce sync.Once
	clientAPI     *webrtc.API
)

// api is what the test clients connect with: Pion's default codecs, loopback only.
func api(t *testing.T) *webrtc.API {
	t.Helper()
	clientAPIOnce.Do(func() {
		media := &webrtc.MediaEngine{}
		must(media.RegisterDefaultCodecs())
		must(webrtc.ConfigureSimulcastExtensionHeaders(media))
		must(media.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: sdp.AudioLevelURI},
			webrtc.RTPCodecTypeAudio))
		registry := &interceptor.Registry{}
		must(webrtc.RegisterDefaultInterceptors(media, registry))
		settings := webrtc.SettingEngine{}
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		settings.SetICEMulticastDNSMode(0x01) // disabled
		settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
		clientAPI = webrtc.NewAPI(webrtc.WithMediaEngine(media), webrtc.WithInterceptorRegistry(registry),
			webrtc.WithSettingEngine(settings))
	})
	return clientAPI
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

// client is a device of a call: a microphone (sendrecv, as the apps send theirs) and the data channel "orbit".
type client struct {
	t          *testing.T
	id         id.ID
	pc         *webrtc.PeerConnection
	mic        *webrtc.TrackLocalStaticRTP
	channel    *webrtc.DataChannel
	connection string

	mu        sync.Mutex
	connected bool
	pending   bool
	heard     int
	video     []rtp.Packet
	open      bool
	speaking  atomic.Bool
	stop      chan struct{}
	micSeq    uint16
	micTime   uint32
	sentFirst bool
}

func newClient(t *testing.T) *client {
	t.Helper()
	pc, err := api(t).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, id: id.New(), pc: pc, stop: make(chan struct{})}
	t.Cleanup(func() { close(c.stop); _ = pc.Close() })
	c.mic, err = webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000,
		Channels: 2}, "mic", c.id.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc.AddTransceiverFromTrack(c.mic, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendrecv,
	}); err != nil {
		t.Fatal(err)
	}
	c.channel, err = pc.CreateDataChannel("orbit", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.channel.OnOpen(func() { c.mu.Lock(); c.open = true; c.mu.Unlock() })
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			c.mu.Lock()
			c.connected = true
			c.mu.Unlock()
		}
	})
	pc.OnTrack(func(track *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				return
			}
			c.mu.Lock()
			if track.Kind() == webrtc.RTPCodecTypeAudio && len(packet.Payload) == 40 {
				c.heard++
			} else if track.Kind() == webrtc.RTPCodecTypeVideo {
				c.video = append(c.video, *packet.Clone())
			}
			c.mu.Unlock()
		}
	})
	go c.speak()
	return c
}

// speak sends 40 bytes of "Opus" every 20 ms while speaking is on.
func (c *client) speak() {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-ticker.C:
		}
		if !c.speaking.Load() {
			continue
		}
		c.micSeq++
		c.micTime += 960
		_ = c.mic.WriteRTP(&rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 111, SequenceNumber: c.micSeq,
			Timestamp: c.micTime, SSRC: 1}, Payload: make([]byte, 40)})
	}
}

func (c *client) is(check func(c *client) bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return check(c)
}

func (c *client) isConnected() bool { return c.is(func(c *client) bool { return c.connected }) }

func (c *client) heardCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.heard
}

// gathered is the local description once its candidates are in.
func gathered(t *testing.T, pc *webrtc.PeerConnection) string {
	t.Helper()
	select {
	case <-webrtc.GatheringCompletePromise(pc):
	case <-time.After(5 * time.Second):
		t.Fatal("ICE gathering did not complete")
	}
	return pc.LocalDescription().SDP
}

func (c *client) payload(kind, sdpText string, extra map[string]any) string {
	message := map[string]any{"type": kind, "sdp": sdpText}
	if c.connection != "" {
		message["connection"] = c.connection
	}
	for key, value := range extra {
		message[key] = value
	}
	text, err := json.Marshal(message)
	if err != nil {
		c.t.Fatal(err)
	}
	return string(text)
}

// offer makes an offer (with these extra fields) and leaves it pending.
func (c *client) offer(extra map[string]any) string {
	c.t.Helper()
	offer, err := c.pc.CreateOffer(nil)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.pc.SetLocalDescription(offer); err != nil {
		c.t.Fatal(err)
	}
	c.mu.Lock()
	c.pending = true
	c.mu.Unlock()
	return c.payload("offer", gathered(c.t, c.pc), extra)
}

// handle takes a message of the SFU: an answer to our offer, or an offer (we give way and answer it). Returns the
// answer to send.
func (c *client) handle(payload string) string {
	var description struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	}
	if err := json.Unmarshal([]byte(payload), &description); err != nil {
		c.t.Errorf("SFU message %q: %v", payload, err)
		return ""
	}
	if description.Type == "answer" {
		if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer,
			SDP: description.SDP}); err != nil {
			c.t.Errorf("answer: %v", err)
		}
		c.mu.Lock()
		c.pending = false
		c.mu.Unlock()
		return ""
	}
	if c.is(func(c *client) bool { return c.pending }) {
		if err := c.pc.SetLocalDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeRollback}); err != nil {
			c.t.Errorf("rollback: %v", err)
		}
		c.mu.Lock()
		c.pending = false
		c.mu.Unlock()
	}
	if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer,
		SDP: description.SDP}); err != nil {
		c.t.Errorf("offer: %v", err)
		return ""
	}
	answer, err := c.pc.CreateAnswer(nil)
	if err != nil {
		c.t.Errorf("create answer: %v", err)
		return ""
	}
	if err := c.pc.SetLocalDescription(answer); err != nil {
		c.t.Errorf("set answer: %v", err)
		return ""
	}
	return c.payload("answer", gathered(c.t, c.pc), nil)
}

// call is a call on the SFU and its clients; run delivers the SFU's messages.
type call struct {
	t       *testing.T
	s       *SFU
	out     <-chan Out
	id      id.ID
	clients map[id.ID]*client
	seen    []Out
	// hold, when it says so, keeps a message from its client.
	hold func(Out) bool
}

func newCall(t *testing.T, s *SFU, out <-chan Out) *call {
	return &call{t: t, s: s, out: out, id: id.New(), clients: map[id.ID]*client{}}
}

// join adds c and sends its first offer.
func (k *call) join(c *client, extra map[string]any) {
	k.clients[c.id] = c
	k.s.Signal(k.id, c.id, "description", c.offer(extra))
}

// run delivers messages until done (true) or 15 s (false).
func (k *call) run(done func() bool) bool {
	k.t.Helper()
	deadline := time.After(15 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case message, ok := <-k.out:
			if !ok {
				return false
			}
			k.seen = append(k.seen, message)
			if k.hold != nil && k.hold(message) {
				continue
			}
			if c := k.clients[message.Participant]; c != nil {
				if answer := c.handle(message.Payload); answer != "" {
					k.s.Signal(k.id, c.id, "description", answer)
				}
			}
		case <-tick.C:
			if done() {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// offersTo are the SFU's offers to participant.
func (k *call) offersTo(participant id.ID) []string {
	var offers []string
	for _, message := range k.seen {
		if message.Participant == participant && strings.Contains(message.Payload, `"type":"offer"`) {
			offers = append(offers, message.Payload)
		}
	}
	return offers
}

func TestAudioOfOneDeviceReachesTheOtherThroughTheSfu(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	speaker, listener := newClient(t), newClient(t)
	k.join(speaker, nil)
	k.join(listener, nil)
	speaker.speaking.Store(true)
	if !k.run(func() bool { return listener.heardCount() > 0 }) {
		t.Fatalf("no audio forwarded: connected %v %v", speaker.isConnected(), listener.isConnected())
	}
}

func TestAScreenShareReachesTheOthersAsItsOwnStream(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	sharer := newClient(t)
	screen, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8,
		ClockRate: 90000}, "screen", "scr")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharer.pc.AddTransceiverFromTrack(screen, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	}); err != nil {
		t.Fatal(err)
	}
	k.join(sharer, map[string]any{"screen": "scr"})
	viewer := newClient(t)
	k.join(viewer, nil)
	stream := StreamID(sharer.id, true)
	if !k.run(func() bool {
		for _, offer := range k.offersTo(viewer.id) {
			if strings.Contains(offer, "a=msid:"+stream+" ") {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("the viewer gets an offer with the stream %s: %v", stream, k.offersTo(viewer.id))
	}
}

func TestWhenBothOfferAtOnceTheSfuKeepsItsOfferAndTheDeviceGivesWay(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	first := newClient(t)
	k.join(first, nil)
	if !k.run(first.isConnected) {
		t.Fatal("the first device connects")
	}
	// A second device joins and speaks: the SFU offers its audio to the first. That offer is held back, and the
	// first offers too, so both offers cross.
	var held string
	k.hold = func(message Out) bool {
		if held == "" && message.Participant == first.id && strings.Contains(message.Payload, `"type":"offer"`) {
			held = message.Payload
			return true
		}
		return false
	}
	second := newClient(t)
	second.speaking.Store(true)
	k.join(second, nil)
	if !k.run(func() bool { return held != "" }) {
		t.Fatal("the SFU offers the second's audio to the first")
	}
	k.hold = nil
	before := len(k.seen)
	// Pion cannot roll back a local offer: the crossing offer is made but never applied, as if rolled back. (It adds
	// no track: Pion would give the new transceiver a mid, which a rollback takes back.)
	glare, err := first.pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Signal(k.id, first.id, "description", first.payload("offer", glare.SDP, nil))
	// The first device is polite: it drops its offer and answers the SFU's.
	s.Signal(k.id, first.id, "description", first.handle(held))
	heard := k.run(func() bool { return first.heardCount() > 0 })
	for _, message := range k.seen[before:] {
		if message.Participant == first.id && strings.Contains(message.Payload, `"type":"answer"`) {
			t.Fatal("the SFU answered an offer that crossed its own")
		}
	}
	if !heard {
		t.Fatal("after the glare the first device hears the second")
	}
}

func TestTheSfuBindsItsPublicAddressWhenTheHostHasIt(t *testing.T) {
	port := func() uint16 {
		conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		return uint16(conn.LocalAddr().(*net.UDPAddr).Port)
	}
	free := port()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	any4 := netip.AddrPortFrom(netip.IPv4Unspecified(), free)
	if _, _, err := Start(ctx, Options{Bind: any4, Public: netip.MustParseAddrPort(fmt.Sprintf("127.0.0.1:%d", free)),
		CapKbps: 2500}); err != nil {
		t.Fatal(err)
	}
	// Bound to 127.0.0.1 alone, another loopback address keeps the port free.
	other, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.2:%d", free))
	if err != nil {
		t.Fatalf("the SFU bound more than its public address: %v", err)
	}
	other.Close()
	// An address this host does not have (behind NAT): it binds every address instead.
	free = port()
	any4 = netip.AddrPortFrom(netip.IPv4Unspecified(), free)
	s, _, err := Start(ctx, Options{Bind: any4, Public: netip.MustParseAddrPort(fmt.Sprintf("192.0.2.1:%d", free)),
		CapKbps: 2500})
	if err != nil {
		t.Fatal(err)
	}
	if other, err := net.ListenPacket("udp4", fmt.Sprintf("127.0.0.2:%d", free)); err == nil {
		other.Close()
		t.Fatal("behind NAT the SFU binds every address")
	}
	if s.Addr().Addr() != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("devices reach it at %v", s.Addr())
	}
}

func TestADeviceSendsAtMostTwoTracksOfAKind(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	// The sender's offer has its microphone and four more audio tracks.
	sender := newClient(t)
	for i := range 4 {
		track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus,
			ClockRate: 48000, Channels: 2}, fmt.Sprint("extra", i), fmt.Sprint("extra", i))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sender.pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{
			Direction: webrtc.RTPTransceiverDirectionSendonly,
		}); err != nil {
			t.Fatal(err)
		}
	}
	k.join(sender, nil)
	viewer := newClient(t)
	k.join(viewer, nil)
	stream := "a=msid:" + sender.id.String() + " "
	offered := func() int {
		most := 0
		for _, offer := range k.offersTo(viewer.id) {
			most = max(most, strings.Count(offer, stream))
		}
		return most
	}
	k.run(func() bool { return offered() >= 2 })
	// Time for any more track to be offered.
	deadline := time.Now().Add(2 * time.Second)
	k.run(func() bool { return time.Now().After(deadline) })
	if got := offered(); got != 2 {
		t.Fatalf("offered %d tracks of the sender: %v", got, k.offersTo(viewer.id))
	}
}

// named is an offer of a fresh connection as a client names it.
func named(t *testing.T, connection string) (*webrtc.PeerConnection, string) {
	t.Helper()
	pc, err := api(t).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	if _, err := pc.CreateDataChannel("orbit", nil); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	text, _ := json.Marshal(map[string]any{"type": "offer", "sdp": gathered(t, pc), "connection": connection,
		"screens": []string{}})
	return pc, string(text)
}

func next(t *testing.T, out <-chan Out) map[string]any {
	t.Helper()
	select {
	case message := <-out:
		var payload map[string]any
		if err := json.Unmarshal([]byte(message.Payload), &payload); err != nil {
			t.Fatal(err)
		}
		return payload
	case <-time.After(5 * time.Second):
		t.Fatal("the SFU answers")
		return nil
	}
}

func TestANewConnectionOfADeviceReplacesItsOldOne(t *testing.T) {
	s, out := start(t, nil)
	callID, device := id.New(), id.New()
	_, first := named(t, "a")
	s.Signal(callID, device, "description", first)
	if answer := next(t, out); answer["type"] != "answer" || answer["connection"] != "a" {
		t.Fatalf("first answer %v", answer)
	}
	// The old one is still there (nothing said that it died): the new one is answered all the same.
	pc, second := named(t, "b")
	s.Signal(callID, device, "description", second)
	answer := next(t, out)
	if answer["type"] != "answer" || answer["connection"] != "b" {
		t.Fatalf("second answer %v", answer)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer,
		SDP: answer["sdp"].(string)}); err != nil {
		t.Fatal(err)
	}
	if got := s.Count()[callID]; got != 1 {
		t.Fatalf("%d connections", got)
	}
	// What the old one still had on its way changes nothing.
	s.Signal(callID, device, "description", `{"type":"answer","sdp":"v=0","connection":"a"}`)
	if got := s.Count()[callID]; got != 1 {
		t.Fatalf("%d connections after a late answer of the old one", got)
	}
}

// sections is the number of media sections of an SFU message.
func sections(payload string) int { return strings.Count(payload, "m=") }

// sectionOf is the media section of mid in an SFU message.
func sectionOf(t *testing.T, payload, mid string) string {
	t.Helper()
	var description struct {
		SDP string `json:"sdp"`
	}
	if err := json.Unmarshal([]byte(payload), &description); err != nil {
		t.Fatal(err)
	}
	for _, section := range strings.Split(description.SDP, "m=")[1:] {
		if strings.Contains(section, "a=mid:"+mid+"\r\n") {
			return section
		}
	}
	return ""
}

func TestAScreenShareIsKnownByItsMidAndKeepsItsPlaceWhenItStopsAndStarts(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	sharer, viewer := newClient(t), newClient(t)
	k.join(sharer, nil)
	k.join(viewer, nil)
	settled := func() bool {
		return sharer.isConnected() && viewer.isConnected() && !sharer.is(func(c *client) bool { return c.pending }) &&
			!viewer.is(func(c *client) bool { return c.pending }) && len(k.offersTo(sharer.id)) > 0 &&
			len(k.offersTo(viewer.id)) > 0
	}
	if !k.run(settled) {
		t.Fatal("both connect and get each other's audio")
	}
	track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8,
		ClockRate: 90000}, "screen", "screen-stream")
	if err != nil {
		t.Fatal(err)
	}
	transceiver, err := sharer.pc.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	if err != nil {
		t.Fatal(err)
	}
	offer := sharer.offer(nil)
	mid := transceiver.Mid()
	screens := map[string]any{"screens": []string{mid}}
	// The offer names the share's mid.
	offer = sharer.payload("offer", sharer.pc.LocalDescription().SDP, screens)
	s.Signal(k.id, sharer.id, "description", offer)
	stream := "a=msid:" + StreamID(sharer.id, true) + " "
	shares := func() []string {
		var found []string
		for _, offer := range k.offersTo(viewer.id) {
			if strings.Contains(offer, stream) {
				found = append(found, offer)
			}
		}
		return found
	}
	if !k.run(func() bool { return len(shares()) > 0 && !sharer.is(func(c *client) bool { return c.pending }) }) {
		t.Fatal("the viewer gets the share")
	}
	before := sections(shares()[0])
	sender := transceiver.Sender()
	// Off and on again, twice, with the next offer right behind each answer.
	for round, on := range []bool{false, true, false, true} {
		if on {
			if err := transceiver.SetSender(sender, track); err != nil {
				t.Fatal(err)
			}
		} else if err := transceiver.SetSender(sender, nil); err != nil {
			t.Fatal(err)
		}
		known := len(k.seen)
		sharer.offer(nil)
		s.Signal(k.id, sharer.id, "description", sharer.payload("offer", sharer.pc.LocalDescription().SDP, screens))
		if !k.run(func() bool {
			if sharer.is(func(c *client) bool { return c.pending }) {
				return false
			}
			for _, message := range k.seen[known:] {
				if message.Participant == viewer.id && strings.Contains(message.Payload, `"type":"offer"`) {
					return true
				}
			}
			return false
		}) {
			t.Fatalf("round %d: the viewer hears of the share turned on=%v", round, on)
		}
	}
	offers := k.offersTo(viewer.id)
	if got := sections(offers[len(offers)-1]); got != before {
		t.Fatalf("no new section for each time: %d sections, %d before", got, before)
	}
}

func TestPausedTrackIsOfferedInactiveAndResumesOnSameMid(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	speaker, listener := newClient(t), newClient(t)
	speaker.speaking.Store(true)
	k.join(speaker, nil)
	k.join(listener, nil)
	if !k.run(func() bool { return listener.heardCount() > 0 }) {
		t.Fatal("the listener hears the speaker")
	}
	// The SFU's section of the speaker's microphone, in its offer to the listener.
	stream := "a=msid:" + speaker.id.String() + " "
	var mid string
	for _, offer := range k.offersTo(listener.id) {
		var description struct {
			SDP string `json:"sdp"`
		}
		_ = json.Unmarshal([]byte(offer), &description)
		for _, section := range strings.Split(description.SDP, "m=")[1:] {
			if strings.Contains(section, stream) {
				for _, line := range strings.Split(section, "\r\n") {
					if value, ok := strings.CutPrefix(line, "a=mid:"); ok {
						mid = value
					}
				}
			}
		}
	}
	if mid == "" {
		t.Fatal("no section of the speaker")
	}
	before := sections(k.offersTo(listener.id)[len(k.offersTo(listener.id))-1])
	mic := speaker.pc.GetTransceivers()[0]
	sender := mic.Sender()
	turn := func(on bool) string {
		t.Helper()
		var err error
		if on {
			err = mic.SetSender(sender, speaker.mic)
		} else {
			err = mic.SetSender(sender, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		known := len(k.seen)
		s.Signal(k.id, speaker.id, "description", speaker.offer(nil))
		var section string
		if !k.run(func() bool {
			for _, message := range k.seen[known:] {
				if message.Participant == listener.id && strings.Contains(message.Payload, `"type":"offer"`) {
					section = sectionOf(t, message.Payload, mid)
					return !speaker.is(func(c *client) bool { return c.pending })
				}
			}
			return false
		}) {
			t.Fatalf("the listener hears of the microphone turned on=%v", on)
		}
		return section
	}
	if section := turn(false); !strings.Contains(section, "a=inactive") {
		t.Fatalf("paused: section %q", section)
	}
	heard := listener.heardCount()
	section := turn(true)
	if !strings.Contains(section, "a=sendonly") || !strings.Contains(section, stream) {
		t.Fatalf("resumed: section %q", section)
	}
	if !k.run(func() bool { return listener.heardCount() > heard+5 }) {
		t.Fatal("the listener hears the speaker again")
	}
	if got := sections(k.offersTo(listener.id)[len(k.offersTo(listener.id))-1]); got != before {
		t.Fatalf("%d sections after the resume, %d before", got, before)
	}
}

func TestNewConnectionReplacesPeer(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	speaker, listener := newClient(t), newClient(t)
	speaker.connection = "one"
	speaker.speaking.Store(true)
	k.join(speaker, nil)
	k.join(listener, nil)
	if !k.run(func() bool { return listener.heardCount() > 0 }) {
		t.Fatal("the listener hears the speaker")
	}
	// The speaker's page reloads: a new connection of the same device, which nothing closed first.
	again := newClient(t)
	again.id = speaker.id
	again.connection = "two"
	again.speaking.Store(true)
	speaker.speaking.Store(false)
	heard := listener.heardCount()
	k.join(again, nil)
	if !k.run(func() bool { return listener.heardCount() > heard+5 && again.isConnected() }) {
		t.Fatal("the listener hears the new connection")
	}
	if got := s.Count()[k.id]; got != 2 {
		t.Fatalf("%d connections", got)
	}
}

// clock is a time that a test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestUnansweredOfferClosesAfter30s(t *testing.T) {
	fake := &clock{now: time.Now()}
	s, out := start(t, fake.Now)
	k := newCall(t, s, out)
	first := newClient(t)
	k.join(first, nil)
	if !k.run(first.isConnected) {
		t.Fatal("the first device connects")
	}
	// The SFU's next offer to the first device is lost.
	lost := false
	k.hold = func(message Out) bool {
		if message.Participant == first.id && strings.Contains(message.Payload, `"type":"offer"`) {
			lost = true
			return true
		}
		return false
	}
	second := newClient(t)
	k.join(second, nil)
	if !k.run(func() bool { return lost && second.isConnected() }) {
		t.Fatal("the SFU offers the second device's audio to the first")
	}
	fake.add(29 * time.Second)
	s.tickNow()
	if got := s.Count()[k.id]; got != 2 {
		t.Fatalf("%d connections before 30 s", got)
	}
	fake.add(2 * time.Second)
	s.tickNow()
	if got := s.Count()[k.id]; got != 1 {
		t.Fatalf("%d connections after 30 s with no answer", got)
	}
}

// camera adds a simulcast camera (l, m, h) to c; send writes one packet of a layer with the rid header.
type camera struct {
	tracks      [3]*webrtc.TrackLocalStaticRTP
	transceiver *webrtc.RTPTransceiver
	mid, rid    uint8
	// bare: the packets go without the mid and rid extensions, as a browser sends once the other side knows its
	// streams.
	bare atomic.Bool
	seq  [3]uint16
	time [3]uint32
}

func addCamera(t *testing.T, c *client) *camera {
	t.Helper()
	cam := &camera{seq: [3]uint16{100, 20000, 40000}, time: [3]uint32{1000, 2_000_000, 9_000_000}}
	for i, rid := range rids {
		track, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8,
			ClockRate: 90000}, "camera", c.id.String(), webrtc.WithRTPStreamID(rid))
		if err != nil {
			t.Fatal(err)
		}
		cam.tracks[i] = track
	}
	var err error
	cam.transceiver, err = c.pc.AddTransceiverFromTrack(cam.tracks[0], webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, track := range cam.tracks[1:] {
		if err := cam.transceiver.Sender().AddEncoding(track); err != nil {
			t.Fatal(err)
		}
	}
	return cam
}

// send writes the next packet of layer (0 low, 1 medium, 2 high): a VP8 keyframe or not, its last byte the layer.
func (cam *camera) send(layer int, keyframe bool) {
	if cam.mid == 0 {
		for _, extension := range cam.transceiver.Sender().GetParameters().HeaderExtensions {
			switch extension.URI {
			case sdp.SDESMidURI:
				cam.mid = uint8(extension.ID)
			case sdp.SDESRTPStreamIDURI:
				cam.rid = uint8(extension.ID)
			}
		}
	}
	cam.seq[layer]++
	cam.time[layer] += 3000
	// Each packet is a whole frame: it ends it.
	header := rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: cam.seq[layer], Timestamp: cam.time[layer],
		SSRC: uint32(layer + 1), Marker: true}
	if cam.mid != 0 && !cam.bare.Load() {
		_ = header.SetExtension(cam.mid, []byte(cam.transceiver.Mid()))
	}
	if cam.rid != 0 && !cam.bare.Load() {
		_ = header.SetExtension(cam.rid, []byte(rids[layer]))
	}
	// VP8 descriptor: start of partition 0; then the payload header (P = 0 on a keyframe).
	payload := []byte{0x10, 0x11, 0, 0, byte(layer)}
	if keyframe {
		payload = []byte{0x10, 0x10, 0, 0, 0x9d, 0x01, 0x2a, 0, 0, 0, 0, byte(layer)}
	}
	_ = cam.tracks[layer].WriteRTP(&rtp.Packet{Header: header, Payload: payload})
}

// wish says over the data channel which layer c wants of origin's camera.
func (c *client) wish(t *testing.T, origin id.ID, layer string) {
	t.Helper()
	if err := c.channel.SendText(fmt.Sprintf(`{"want":{%q:%q}}`, origin.String(), layer)); err != nil {
		t.Fatal(err)
	}
}

func (c *client) videoPackets() []rtp.Packet {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]rtp.Packet{}, c.video...)
}

func layersOf(packets []rtp.Packet) map[byte]int {
	count := map[byte]int{}
	for _, packet := range packets {
		if len(packet.Payload) > 0 {
			count[packet.Payload[len(packet.Payload)-1]]++
		}
	}
	return count
}

// simulcastCall is a sender with a simulcast camera and a viewer, both connected, with the camera's packets going
// out every 20 ms (low: all keyframes; medium: none; high: keyframes once highKeys is set).
func simulcastCall(t *testing.T) (*SFU, *call, *client, *client, *atomic.Bool) {
	t.Helper()
	return simulcastCallAt(t, nil)
}

// simulcastCallAt is simulcastCall on the SFU clock now (nil: the real one).
func simulcastCallAt(t *testing.T, now func() time.Time) (*SFU, *call, *client, *client, *atomic.Bool) {
	t.Helper()
	s, out := start(t, now)
	s.fixedEstimates.Store(true)
	k := newCall(t, s, out)
	sender := newClient(t)
	cam := addCamera(t, sender)
	k.join(sender, nil)
	viewer := newClient(t)
	k.join(viewer, nil)
	highKeys := &atomic.Bool{}
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-sender.stop:
				return
			case <-ticker.C:
			}
			if !sender.isConnected() {
				continue
			}
			cam.send(0, true)
			cam.send(1, false)
			cam.send(2, highKeys.Load())
		}
	}()
	if !k.run(func() bool {
		return layersOf(viewer.videoPackets())[0] >= 10 && viewer.is(func(c *client) bool { return c.open })
	}) {
		t.Fatalf("the viewer gets the low layer: %v", layersOf(viewer.videoPackets()))
	}
	return s, k, sender, viewer, highKeys
}

func TestLayerSwitchWaitsForKeyframeAndKeepsSeqAndTime(t *testing.T) {
	s, k, sender, viewer, highKeys := simulcastCall(t)
	viewer.wish(t, sender.id, "h")
	s.setEstimate(k.id, viewer.id, 10_000)
	// No keyframe of the high layer yet: the low one goes on.
	lowBefore := layersOf(viewer.videoPackets())[0]
	deadline := time.Now().Add(500 * time.Millisecond)
	k.run(func() bool { return time.Now().After(deadline) })
	if got := layersOf(viewer.videoPackets()); got[0] < lowBefore+10 || got[2] > 0 {
		t.Fatalf("before a keyframe of the high layer: %v", got)
	}
	highKeys.Store(true)
	if !k.run(func() bool { return layersOf(viewer.videoPackets())[2] >= 10 }) {
		t.Fatalf("the viewer gets the high layer: %v", layersOf(viewer.videoPackets()))
	}
	// One sequence with no gap or reset, and one timeline (3000 a frame, also at the switch).
	packets := viewer.videoPackets()
	var last *rtp.Packet
	switched := false
	for i := range packets {
		packet := &packets[i]
		if last != nil && int16(packet.SequenceNumber-last.SequenceNumber) <= 0 {
			continue // a retransmission
		}
		if last != nil {
			if packet.SequenceNumber != last.SequenceNumber+1 {
				t.Fatalf("sequence %d after %d", packet.SequenceNumber, last.SequenceNumber)
			}
			if packet.Timestamp-last.Timestamp != 3000 {
				t.Fatalf("time step %d at sequence %d", packet.Timestamp-last.Timestamp, packet.SequenceNumber)
			}
			if packet.Payload[len(packet.Payload)-1] != last.Payload[len(last.Payload)-1] {
				switched = true
			}
		}
		last = packet
	}
	if !switched {
		t.Fatal("no layer switch seen")
	}
}

func TestEstimateDropsLayers(t *testing.T) {
	s, k, sender, viewer, _ := simulcastCall(t)
	viewer.wish(t, sender.id, "h")
	s.setEstimate(k.id, viewer.id, 10_000)
	target := func() Layer { return s.targetOf(k.id, viewer.id, sender.id) }
	if !k.run(func() bool { return target() == High }) {
		t.Fatalf("with room the viewer gets what it wishes: %v", target())
	}
	// The estimator finds less room: 250 kb/s (225 to use, 40 of it for the sender's microphone) leaves the low layer
	// alone.
	s.setEstimate(k.id, viewer.id, 250)
	if !k.run(func() bool { return target() == Low }) {
		t.Fatalf("with little room: %v", target())
	}
}

// As str0m (the Rust SFU) did: a device's tracks reach the others only once its connection is up, so the others
// are never offered the tracks of a device that does not connect.
func TestTracksOfADeviceReachTheOthersOnlyOnceItConnects(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	listener, late := newClient(t), newClient(t)
	k.join(listener, nil)
	if !k.run(listener.isConnected) {
		t.Fatal("the listener does not connect")
	}
	var held []Out
	k.hold = func(message Out) bool {
		if message.Participant == late.id {
			held = append(held, message)
			return true
		}
		return false
	}
	before := len(k.offersTo(listener.id))
	k.join(late, nil)
	until := time.Now().Add(1500 * time.Millisecond)
	k.run(func() bool { return time.Now().After(until) })
	if got := len(k.offersTo(listener.id)) - before; got != 0 || len(held) == 0 {
		t.Fatalf("%d offers to the listener before the late device connected (%d held)", got, len(held))
	}
	k.hold = nil
	for _, message := range held {
		if answer := late.handle(message.Payload); answer != "" {
			s.Signal(k.id, late.id, "description", answer)
		}
	}
	if !k.run(func() bool { return late.isConnected() && len(k.offersTo(listener.id)) > before }) {
		t.Fatalf("no offer to the listener after the late device connected: connected %v", late.isConnected())
	}
}

// chromeExtensions are Chrome's header extension ids, which str0m (the Rust SFU) used too.
var chromeExtensions = map[string]int{
	sdp.AudioLevelURI:            1,
	absSendTimeURI:               2,
	sdp.TransportCCURI:           3,
	sdp.SDESMidURI:               4,
	sdp.SDESRTPStreamIDURI:       10,
	sdp.SDESRepairRTPStreamIDURI: 11,
	videoOrientationURI:          13,
}

// As Chrome numbers them: a browser refuses its own next offer when a BUNDLE group gives an id two meanings
// ("codec collision for header extension"), so the SFU's sections must use the browser's ids.
func TestTheSfuOffersVideoWithTheBrowsersHeaderExtensionIDs(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	listener := newClient(t)
	var offer struct {
		Type string `json:"type"`
		SDP  string `json:"sdp"`
	}
	must(json.Unmarshal([]byte(listener.offer(nil)), &offer))
	// The listener is a browser that offered audio only, with Chrome's ids.
	var lines []string
	for _, line := range strings.Split(offer.SDP, "\r\n") {
		if strings.HasPrefix(line, "a=extmap:") {
			continue
		}
		lines = append(lines, line)
		if line == "m=audio 9 UDP/TLS/RTP/SAVPF 111" || strings.HasPrefix(line, "m=audio ") {
			for _, uri := range []string{sdp.AudioLevelURI, absSendTimeURI, sdp.TransportCCURI, sdp.SDESMidURI} {
				lines = append(lines, "a=extmap:"+strconv.Itoa(chromeExtensions[uri])+" "+uri)
			}
		}
	}
	chrome, _ := json.Marshal(map[string]string{"type": "offer", "sdp": strings.Join(lines, "\r\n")})
	s.Signal(k.id, listener.id, "description", string(chrome))
	sender := newClient(t)
	addCamera(t, sender)
	k.join(sender, nil)
	if !k.run(func() bool { return len(k.offersTo(listener.id)) > 0 }) {
		t.Fatal("the SFU does not offer the listener the camera")
	}
	var sfuOffer struct {
		SDP string `json:"sdp"`
	}
	must(json.Unmarshal([]byte(k.offersTo(listener.id)[0]), &sfuOffer))
	uris := map[int]string{}
	for _, line := range strings.Split(sfuOffer.SDP, "\r\n") {
		rest, ok := strings.CutPrefix(line, "a=extmap:")
		if !ok {
			continue
		}
		idText, uri, _ := strings.Cut(rest, " ")
		idText, _, _ = strings.Cut(idText, "/")
		extensionID, _ := strconv.Atoi(idText)
		if other, seen := uris[extensionID]; seen && other != uri {
			t.Errorf("id %d is %s and %s", extensionID, other, uri)
		}
		uris[extensionID] = uri
		if want, known := chromeExtensions[uri]; known && want != extensionID {
			t.Errorf("%s has id %d, the browser's is %d", uri, extensionID, want)
		}
		for known, want := range chromeExtensions {
			if want == extensionID && known != uri {
				t.Errorf("id %d is %s, the browser's is %s", extensionID, uri, known)
			}
		}
	}
	if t.Failed() {
		t.Log(sfuOffer.SDP)
	}
}

func TestATrackTurnedOffAndOnWhileTheOthersNegotiateReachesThemAgain(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	speaker, listener := newClient(t), newClient(t)
	speaker.speaking.Store(true)
	k.join(speaker, nil)
	k.join(listener, nil)
	if !k.run(func() bool { return listener.heardCount() > 0 }) {
		t.Fatal("the listener hears the speaker")
	}
	// The listener's answers wait: the SFU's pause offer is still out while the speaker turns its microphone off
	// and on twice.
	var held []Out
	k.hold = func(message Out) bool {
		if message.Participant == listener.id {
			held = append(held, message)
			return true
		}
		return false
	}
	mic := speaker.pc.GetTransceivers()[0]
	sender := mic.Sender()
	for _, on := range []bool{false, true, false, true} {
		var err error
		if on {
			err = mic.SetSender(sender, speaker.mic)
		} else {
			err = mic.SetSender(sender, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		s.Signal(k.id, speaker.id, "description", speaker.offer(nil))
		if !k.run(func() bool { return !speaker.is(func(c *client) bool { return c.pending }) }) {
			t.Fatalf("the SFU answers the speaker (on=%v)", on)
		}
	}
	k.hold = nil
	for _, message := range held {
		if answer := listener.handle(message.Payload); answer != "" {
			s.Signal(k.id, listener.id, "description", answer)
		}
	}
	heard := listener.heardCount()
	if !k.run(func() bool { return listener.heardCount() > heard+5 }) {
		t.Fatal("the listener hears the speaker again")
	}
}

func TestACameraTurnedOffAndOnAgainReachesTheOthersOnItsOldStreams(t *testing.T) {
	s, out := start(t, nil)
	s.fixedEstimates.Store(true)
	k := newCall(t, s, out)
	sender := newClient(t)
	cam := addCamera(t, sender)
	k.join(sender, nil)
	viewer := newClient(t)
	k.join(viewer, nil)
	off := &atomic.Bool{}
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-sender.stop:
				return
			case <-ticker.C:
			}
			if sender.isConnected() && !off.Load() {
				cam.send(0, true)
			}
		}
	}()
	low := func() int { return layersOf(viewer.videoPackets())[0] }
	if !k.run(func() bool { return low() >= 10 && viewer.is(func(c *client) bool { return c.open }) }) {
		t.Fatalf("the viewer gets the low layer: %d packets", low())
	}
	// Off as the web app turns it off: no track on the sender, and its section inactive.
	off.Store(true)
	offer := sender.offer(nil)
	var description map[string]any
	_ = json.Unmarshal([]byte(offer), &description)
	camMid := cam.transceiver.Mid()
	sdpText := description["sdp"].(string)
	section := sectionOf(t, offer, camMid)
	if !strings.Contains(section, "a=sendonly") {
		t.Fatalf("camera section %q", section)
	}
	description["sdp"] = strings.Replace(sdpText, section, strings.Replace(section, "a=sendonly", "a=inactive", 1), 1)
	paused, _ := json.Marshal(description)
	known := len(k.seen)
	s.Signal(k.id, sender.id, "description", string(paused))
	if !k.run(func() bool {
		for _, message := range k.seen[known:] {
			if message.Participant == viewer.id && strings.Contains(message.Payload, `"type":"offer"`) &&
				strings.Contains(message.Payload, "a=inactive") {
				return !sender.is(func(c *client) bool { return c.pending })
			}
		}
		return false
	}) {
		t.Fatal("the viewer hears of the camera turned off")
	}
	for _, message := range k.seen[known:] {
		if message.Participant == sender.id && strings.Contains(message.Payload, `"type":"answer"`) {
			if section := sectionOf(t, message.Payload, camMid); !strings.Contains(section, "a=inactive") {
				t.Fatalf("the answer to the paused camera: %q", section)
			}
		}
	}
	// On again: the same streams, without the mid and rid extensions.
	cam.bare.Store(true)
	s.Signal(k.id, sender.id, "description", sender.offer(nil))
	before := low()
	off.Store(false)
	if !k.run(func() bool { return low() >= before+10 }) {
		t.Fatalf("the viewer gets the camera again: %d packets, %d before", low(), before)
	}
}

func TestAViewerBelowTheLayersItWantsGetsPaddingThatProbesTheLink(t *testing.T) {
	s, k, sender, viewer, _ := simulcastCall(t)
	viewer.wish(t, sender.id, "h")
	s.setEstimate(k.id, viewer.id, 300)
	padding := func() int {
		n := 0
		for _, packet := range viewer.videoPackets() {
			if packet.Padding && len(packet.Payload) == 0 {
				n++
			}
		}
		return n
	}
	if !k.run(func() bool { return padding() >= 20 }) {
		t.Fatalf("padding packets: %d", padding())
	}
	// Padding and media share the camera's numbers, with no gap and none twice.
	seen := map[uint16]bool{}
	low, high := uint16(65535), uint16(0)
	for _, packet := range viewer.videoPackets() {
		if seen[packet.SequenceNumber] {
			t.Fatalf("sequence number %d twice", packet.SequenceNumber)
		}
		seen[packet.SequenceNumber] = true
		low, high = min(low, packet.SequenceNumber), max(high, packet.SequenceNumber)
	}
	if int(high-low)+1 != len(seen) {
		t.Fatalf("%d packets from %d to %d", len(seen), low, high)
	}
	// Room for all it wants: the padding stops.
	s.setEstimate(k.id, viewer.id, 10_000)
	wait := func(d time.Duration) {
		until := time.Now().Add(d)
		k.run(func() bool { return time.Now().After(until) })
	}
	wait(300 * time.Millisecond)
	before := padding()
	wait(time.Second)
	if after := padding(); after != before {
		t.Fatalf("padding went on: %d packets, %d before", after, before)
	}
}

// trackWriter is a TrackLocalWriter that writes into an interceptor writer.
type trackWriter struct{ w interceptor.RTPWriter }

func (t trackWriter) WriteRTP(header *rtp.Header, payload []byte) (int, error) {
	return t.w.Write(header, payload, nil)
}
func (t trackWriter) Write([]byte) (int, error) { return 0, nil }

func TestPaddingCountsItsBytesForTheEstimatorAndGoesOutAsPadding(t *testing.T) {
	// The wire: what the SRTP session marshals.
	var wire []byte
	base := interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, _ interceptor.Attributes) (int, error) {
		wire = make([]byte, rtp.PacketMarshalSize(header, payload)) //nolint:staticcheck // what Pion's SRTP calls
		return rtp.MarshalPacketTo(wire, header, payload)           //nolint:staticcheck
	})
	inner, err := (wireFactory{}).NewInterceptor("")
	if err != nil {
		t.Fatal(err)
	}
	// The estimator's interceptor sits outside: it counts len(payload).
	counted := 0
	writer := inner.BindLocalStream(&interceptor.StreamInfo{}, base)
	outer := interceptor.RTPWriterFunc(func(header *rtp.Header, payload []byte, a interceptor.Attributes) (int, error) {
		counted = len(payload)
		return writer.Write(header, payload, a)
	})
	l := &localTrack{bound: &binding{ssrc: 7, writer: trackWriter{outer},
		codecs: []webrtc.RTPCodecParameters{{PayloadType: 96}}, types: map[uint8]uint8{}}}
	l.pad(5, 1000)
	if counted != paddingBytes {
		t.Fatalf("the estimator counts %d bytes of padding", counted)
	}
	packet := &rtp.Packet{}
	if err := packet.Unmarshal(wire); err != nil {
		t.Fatal(err)
	}
	if !packet.Padding || len(packet.Payload) != 0 || packet.PaddingSize != paddingBytes || packet.SequenceNumber != 5 ||
		packet.SSRC != 7 || len(wire) != packet.Header.MarshalSize()+paddingBytes {
		t.Fatalf("on the wire: %+v, %d bytes", packet, len(wire))
	}
}

func TestPaddingStopsOnceTheCamerasHaveTheLayersTheyWantEvenWithAQuietScreenShare(t *testing.T) {
	s := &SFU{}
	p := &peer{estimateKbps: 10_000, gccKbps: 10_000, capKbps: 2500}
	// A screen share that sends 100 kb/s of the 1500 it may need, and a camera at the layer it wants.
	s.planPadding(p, []*trackOut{{}}, []Layer{High}, []Layer{High}, 40+100)
	if plan := p.padding.Load(); plan != nil {
		t.Fatalf("padding at %d kb/s", plan.kbps)
	}
}

func TestPaddingProbesFarEnoughForTheLayerItWantsToFitWithRoomToSpare(t *testing.T) {
	s := &SFU{}
	for _, c := range []struct{ estimate, total uint64 }{
		// Below what a step up needs: up to the estimate, so that it climbs (Pion's goes to 1.5 × what it gets).
		{3700, 3700},
		// Above (in the hold after a step down): up to where the high layer fits in 65 % of the estimate.
		{5000, (2500+40)*100/65 + 1},
	} {
		p := &peer{estimateKbps: c.estimate, gccKbps: c.estimate, capKbps: 2500}
		s.planPadding(p, []*trackOut{{}}, []Layer{High}, []Layer{Medium}, 40)
		plan := p.padding.Load()
		if plan == nil || Medium.Kbps(2500)+40+plan.kbps != c.total {
			t.Fatalf("estimate %d: padding %+v, want a total of %d kb/s", c.estimate, plan, c.total)
		}
	}
}

// seqWriter is a TrackLocalWriter that keeps the sequence numbers written.
type seqWriter struct{ seqs *[]uint16 }

func (w seqWriter) WriteRTP(header *rtp.Header, _ []byte) (int, error) {
	*w.seqs = append(*w.seqs, header.SequenceNumber)
	return 0, nil
}
func (w seqWriter) Write([]byte) (int, error) { return 0, nil }

func TestALatePacketFromBeforePaddingKeepsItsNumber(t *testing.T) {
	var seqs []uint16
	vp8 := webrtc.RTPCodecParameters{PayloadType: 96, RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}}
	o := &trackOut{kind: webrtc.RTPCodecTypeVideo, sending: true, local: &localTrack{bound: &binding{ssrc: 7,
		writer: seqWriter{&seqs}, codecs: []webrtc.RTPCodecParameters{vp8}, types: map[uint8]uint8{96: 96}}}}
	media := func(seq uint16) {
		o.forward(&rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: uint32(seq) * 3000, Marker: true,
			PayloadType: 96}, Payload: []byte{1}}, Off, vp8, &inputInfo{}, time.Now())
	}
	media(100)
	media(102) // 101 was lost on the sender's link
	o.pad(3)
	media(103)
	o.pad(2)
	media(104)
	media(101) // its retransmission
	media(90)  // from before anything was sent
	if want := []uint16{100, 102, 103, 104, 105, 106, 107, 108, 109, 101}; !slices.Equal(seqs, want) {
		t.Fatalf("sent %v, want %v", seqs, want)
	}
}

func TestAPanicInAConnectionsLoopClosesThatConnectionOnly(t *testing.T) {
	s, k, sender, viewer, _ := simulcastCall(t)
	in := func(participant id.ID) bool {
		found := false
		s.wait(job{run: func() { found = s.find(k.id, participant) != nil }})
		return found
	}
	// A padding plan on a track with no local track: the viewer's pacer panics.
	s.wait(job{run: func() {
		s.find(k.id, viewer.id).padding.Store(&padPlan{out: &trackOut{sending: true}, kbps: 1000})
	}})
	if !k.run(func() bool { return !in(viewer.id) }) {
		t.Fatal("the viewer's connection stayed")
	}
	if !in(sender.id) {
		t.Fatal("the sender's connection closed too")
	}
}

func TestAPausedSectionInADescriptionWithBareLineFeedsStillReceives(t *testing.T) {
	paused := "v=0\nm=video 9 UDP/TLS/RTP/SAVPF 96\na=mid:1\na=inactive\n"
	previous := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:1\r\na=sendonly\r\na=ssrc:5 cname:x\r\n"
	text, changed := redirect(paused, map[string]bool{"1": true}, map[string]string{"inactive": "sendonly"})
	text = keepStreams(text, previous, changed)
	want := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=mid:1\r\na=sendonly\r\na=ssrc:5 cname:x\r\n"
	if !changed["1"] || text != want {
		t.Fatalf("changed %v, description %q", changed, text)
	}
}

func TestPaddingWhileTheTrackIsUnboundLeavesNoGap(t *testing.T) {
	var seqs []uint16
	vp8 := webrtc.RTPCodecParameters{PayloadType: 96, RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}}
	bound := &binding{ssrc: 7, writer: seqWriter{&seqs}, codecs: []webrtc.RTPCodecParameters{vp8},
		types: map[uint8]uint8{96: 96}}
	o := &trackOut{kind: webrtc.RTPCodecTypeVideo, sending: true, local: &localTrack{bound: bound}}
	media := func(seq uint16) {
		o.forward(&rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: uint32(seq) * 3000, Marker: true,
			PayloadType: 96}, Payload: []byte{1}}, Off, vp8, &inputInfo{}, time.Now())
	}
	media(100)
	o.local.bound = nil // renegotiating: nothing goes out
	o.pad(3)
	o.local.bound = bound
	media(101)
	if want := []uint16{100, 101}; !slices.Equal(seqs, want) {
		t.Fatalf("sent %v, want %v", seqs, want)
	}
}

func TestAViewerOnALinkThatCarriesMoreProbesUpToTheLayerItWants(t *testing.T) {
	s, k, sender, viewer, _ := simulcastCall(t)
	viewer.wish(t, sender.id, "h")
	s.setEstimate(k.id, viewer.id, 500)
	// Pion's estimate stays at 500 kb/s (it climbs 8 % a second); the link (loopback) shows no delay nor loss, and
	// the viewer's feedback says what arrived.
	calm := func() (string, float64) { return "normal", 0 }
	s.wait(job{run: func() { s.find(k.id, viewer.id).stats.Store(&calm) }})
	target := func() Layer { return s.targetOf(k.id, viewer.id, sender.id) }
	if !k.run(func() bool { return target() == High }) {
		t.Fatalf("the camera stays at %v", target())
	}
}

func TestAMicrophoneSendingAgainBeforeItsOfferArrivesReachesTheOthers(t *testing.T) {
	s, out := start(t, nil)
	k := newCall(t, s, out)
	speaker, listener := newClient(t), newClient(t)
	speaker.speaking.Store(true)
	k.join(speaker, nil)
	k.join(listener, nil)
	if !k.run(func() bool { return listener.heardCount() > 0 }) {
		t.Fatal("the listener hears the speaker")
	}
	mic := speaker.pc.GetTransceivers()[0]
	sender := mic.Sender()
	// Off as removeTrack turns it off: the section receives only.
	if err := mic.SetSender(sender, nil); err != nil {
		t.Fatal(err)
	}
	s.Signal(k.id, speaker.id, "description", speaker.offer(nil))
	if !k.run(func() bool { return !speaker.is(func(c *client) bool { return c.pending }) }) {
		t.Fatal("the SFU answers the microphone turned off")
	}
	// On: its packets reach the SFU before its offer does.
	if err := mic.SetSender(sender, speaker.mic); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(300 * time.Millisecond)
	k.run(func() bool { return time.Now().After(until) })
	heard := listener.heardCount()
	s.Signal(k.id, speaker.id, "description", speaker.offer(nil))
	if !k.run(func() bool { return listener.heardCount() > heard+5 }) {
		t.Fatal("the listener hears the speaker again")
	}
}

func TestACameraStepsUpOnlyAWhileAfterItSteppedDown(t *testing.T) {
	clk := &clock{now: time.Now()}
	s, k, sender, viewer, _ := simulcastCallAt(t, clk.Now)
	viewer.wish(t, sender.id, "h")
	target := func() Layer { return s.targetOf(k.id, viewer.id, sender.id) }
	if !k.run(func() bool { s.setEstimate(k.id, viewer.id, 10_000); return target() == High }) {
		t.Fatalf("the viewer gets the high layer: %v", target())
	}
	s.setEstimate(k.id, viewer.id, 300)
	if got := target(); got != Low {
		t.Fatalf("a slow link: %v", got)
	}
	// The link looks fast again at once (an estimate goes up and down around a layer's rate): no step up yet.
	s.setEstimate(k.id, viewer.id, 10_000)
	if got := target(); got != Low {
		t.Fatalf("stepped up again at once: %v", got)
	}
	clk.add(layerUpHold)
	s.setEstimate(k.id, viewer.id, 10_000)
	if got := target(); got != High {
		t.Fatalf("after %v: %v", layerUpHold, got)
	}
}

func TestACameraStepsUpOnlyWithRoomToSpare(t *testing.T) {
	clk := &clock{now: time.Now()}
	s, k, sender, viewer, _ := simulcastCallAt(t, clk.Now)
	viewer.wish(t, sender.id, "h")
	target := func() Layer { return s.targetOf(k.id, viewer.id, sender.id) }
	// The high layer (2500 kb/s, and the sender's audio) fits in 90 % of 3000 kb/s, not in 65 %.
	if !k.run(func() bool { s.setEstimate(k.id, viewer.id, 3000); return target() == Medium }) {
		t.Fatalf("up to the medium layer: %v", target())
	}
	s.setEstimate(k.id, viewer.id, 4000)
	if got := target(); got != High {
		t.Fatalf("room for the high layer: %v", got)
	}
	// Kept while it fits in 90 %.
	s.setEstimate(k.id, viewer.id, 3000)
	if got := target(); got != High {
		t.Fatalf("the high layer kept: %v", got)
	}
}
