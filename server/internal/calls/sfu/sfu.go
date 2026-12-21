// Package sfu is Orbit's SFU (selective forwarding unit): every device of a call sends its media here once, and
// the SFU forwards it to the others, picking for each receiver the camera layer its connection carries. Relay mode
// sends every call here; in P2P mode a call moves here when it grows past the peer-to-peer limit.
//
// All connections share one UDP socket (ICE-lite, Pion). One goroutine, the engine, owns the rooms and runs every
// signal, command and connection event in order; media goes from each sender's read loop straight to the receivers'
// tracks, without the engine. What the SFU has to say to a device ([Out]) goes out like a call signal from "sfu".
package sfu

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/interceptor/pkg/cc"
	"github.com/pion/interceptor/pkg/gcc"
	"github.com/pion/logging"
	"github.com/pion/sdp/v3"
	"github.com/pion/webrtc/v4"

	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// MaxSignalBytes is the longest signal between a device and the SFU: the SFU's offers grow with the people in the
// call.
const MaxSignalBytes = 524288

// videoOrientationURI is the header phones turn their cameras with.
const videoOrientationURI = "urn:3gpp:video-orientation"

// absSendTimeURI: browsers number it 2; the SFU never writes it.
const absSendTimeURI = "http://www.webrtc.org/experiments/rtp-hdrext/abs-send-time"

// Options configure the SFU.
type Options struct {
	// Bind is what the SFU binds when this host does not have the Public address (behind NAT, in Docker).
	Bind netip.AddrPort
	// Public is the address devices reach the SFU at; it binds it when the host has it.
	Public netip.AddrPort
	// CapKbps is the camera limit the clients' top layer uses.
	CapKbps uint64
	// Now is the clock (time.Now when nil).
	Now func() time.Time
}

// Out is a message from the SFU to one device of a call.
type Out struct {
	Call, Participant id.ID
	// Kind is "description" (an answer or an offer).
	Kind    string
	Payload string
}

// SFU is the SFU of this server, while it runs.
type SFU struct {
	addr    netip.AddrPort
	capKbps uint64
	now     func() time.Time
	api     *webrtc.API
	cert    webrtc.Certificate
	conn    net.PacketConn
	mux     ice.UDPMux

	// The bandwidth estimator of each new connection, by its Pion id, until the engine takes it.
	estimators sync.Map
	// The ackTracker of each new connection (by its id), until its peer takes it.
	trackers sync.Map
	// Tests set the estimates themselves.
	fixedEstimates atomic.Bool

	mu    sync.Mutex
	queue []job
	wake  chan struct{}

	// rooms are the connections of each call; only the engine reads or writes them.
	rooms map[id.ID][]*peer

	outMu   sync.Mutex
	outbox  []Out
	outWake chan struct{}
}

// job is work for the engine: about one call (settled after), every call (all), or none.
type job struct {
	call id.ID
	all  bool
	run  func()
}

// Start binds Public when this host has that address, else Bind, and runs until ctx ends. Bound to one address,
// replies leave from the address devices sent to, also on a host with more than one. Messages for devices arrive on
// the returned channel, which closes when the SFU stops.
func Start(ctx context.Context, o Options) (*SFU, <-chan Out, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	conn, err := listen(o.Bind, o.Public)
	if err != nil {
		return nil, nil, err
	}
	bound := conn.LocalAddr().(*net.UDPAddr).AddrPort()
	public := o.Public
	if public.Port() == 0 {
		public = netip.AddrPortFrom(public.Addr(), bound.Port())
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		conn.Close()
		return nil, nil, err
	}
	cert, err := webrtc.GenerateCertificate(key)
	if err != nil {
		conn.Close()
		return nil, nil, fmt.Errorf("SFU certificate: %w", err)
	}
	s := &SFU{
		addr: public, capKbps: o.CapKbps, now: o.Now, cert: *cert, conn: conn,
		wake: make(chan struct{}, 1), rooms: map[id.ID][]*peer{}, outWake: make(chan struct{}, 1),
	}
	logger := logging.NewDefaultLoggerFactory().NewLogger("sfu")
	s.mux = webrtc.NewICEUDPMux(logger, conn)
	if s.api, err = s.newAPI(bound, public); err != nil {
		s.mux.Close()
		conn.Close()
		return nil, nil, err
	}
	out := make(chan Out)
	go s.run(ctx)
	go s.deliver(ctx, out)
	return s, out, nil
}

// listen binds public, or bind when this host does not have public.
func listen(bind, public netip.AddrPort) (*net.UDPConn, error) {
	network := func(address netip.AddrPort) string {
		if address.Addr().Unmap().Is4() {
			return "udp4"
		}
		return "udp6"
	}
	conn, err := net.ListenUDP(network(public), net.UDPAddrFromAddrPort(public))
	if err == nil || !errors.Is(err, syscall.EADDRNOTAVAIL) {
		return conn, err
	}
	return net.ListenUDP(network(bind), net.UDPAddrFromAddrPort(bind))
}

// newAPI is how the SFU's connections are made: ICE-lite on the shared socket; Opus, VP8 and H264 only (every
// browser and phone has them, and offers stay short with many people); NACK, reports, transport-wide congestion
// control, and a bandwidth estimate (GCC) for each connection.
func (s *SFU) newAPI(bound, public netip.AddrPort) (*webrtc.API, error) {
	media := &webrtc.MediaEngine{}
	video := []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}}
	codecs := []struct {
		kind webrtc.RTPCodecType
		mime string
		rate uint32
		chs  uint16
		fmtp string
		pt   webrtc.PayloadType
	}{
		{webrtc.RTPCodecTypeAudio, webrtc.MimeTypeOpus, 48000, 2, "minptime=10;useinbandfec=1", 111},
		{webrtc.RTPCodecTypeVideo, webrtc.MimeTypeVP8, 90000, 0, "", 96},
		{webrtc.RTPCodecTypeVideo, webrtc.MimeTypeH264, 90000, 0,
			"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42001f", 102},
		{webrtc.RTPCodecTypeVideo, webrtc.MimeTypeH264, 90000, 0,
			"level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42001f", 104},
		{webrtc.RTPCodecTypeVideo, webrtc.MimeTypeH264, 90000, 0,
			"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", 106},
		{webrtc.RTPCodecTypeVideo, webrtc.MimeTypeH264, 90000, 0,
			"level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=42e01f", 108},
		{webrtc.RTPCodecTypeVideo, webrtc.MimeTypeH264, 90000, 0,
			"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f", 127},
		{webrtc.RTPCodecTypeVideo, webrtc.MimeTypeH264, 90000, 0,
			"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f", 112},
	}
	for _, c := range codecs {
		var feedback []webrtc.RTCPFeedback
		if c.kind == webrtc.RTPCodecTypeVideo {
			feedback = video
		}
		if err := media.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: c.mime, ClockRate: c.rate, Channels: c.chs,
				SDPFmtpLine: c.fmtp, RTCPFeedback: feedback},
			PayloadType: c.pt,
		}, c.kind); err != nil {
			return nil, err
		}
	}
	if err := registerHeaderExtensions(media); err != nil {
		return nil, err
	}

	registry := &interceptor.Registry{}
	// First, so next to the wire: the estimator (cc) counts the padding's bytes before it.
	registry.Add(wireFactory{trackers: &s.trackers})
	// Before the NACK responder, as cc asks.
	congestion, err := cc.NewInterceptor(func() (cc.BandwidthEstimator, error) {
		return gcc.NewSendSideBWE(gcc.SendSideBWEInitialBitrate(300_000), gcc.SendSideBWEPacer(gcc.NewNoOpPacer()))
	})
	if err != nil {
		return nil, err
	}
	congestion.OnNewPeerConnection(func(pc string, estimator cc.BandwidthEstimator) {
		s.estimators.Store(pc, estimator)
	})
	registry.Add(congestion)
	for _, configure := range []func(*webrtc.MediaEngine, *interceptor.Registry) error{
		webrtc.ConfigureNack, webrtc.ConfigureTWCCSender, webrtc.ConfigureTWCCHeaderExtensionSender,
	} {
		if err := configure(media, registry); err != nil {
			return nil, err
		}
	}
	if err := webrtc.ConfigureRTCPReports(registry); err != nil {
		return nil, err
	}

	settings := webrtc.SettingEngine{}
	settings.SetLite(true)
	settings.SetICEUDPMux(s.mux)
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	if public.Addr().Unmap().Is4() {
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	} else {
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP6})
	}
	if public.Addr().IsLoopback() {
		settings.SetIncludeLoopbackCandidate(true)
	}
	if bound.Addr() != public.Addr() {
		// Bound to every address (behind NAT): devices are told the public one.
		if err := settings.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{
			External: []string{public.Addr().Unmap().String()}, AsCandidateType: webrtc.ICECandidateTypeHost,
			Mode: webrtc.ICEAddressRewriteReplace,
		}); err != nil {
			return nil, err
		}
	}
	return webrtc.NewAPI(webrtc.WithMediaEngine(media), webrtc.WithInterceptorRegistry(registry),
		webrtc.WithSettingEngine(settings)), nil
}

// Addr is the address devices reach the SFU at.
func (s *SFU) Addr() netip.AddrPort { return s.addr }

// Signal is a signal from a device of call (its first offer opens its connection).
func (s *SFU) Signal(call, participant id.ID, kind, payload string) {
	s.post(call, func() { s.signal(call, participant, kind, payload) })
}

// Leave closes the connection of a device that left its call; its tracks stop for the others.
func (s *SFU) Leave(call, participant id.ID) {
	s.post(call, func() { s.leave(call, participant) })
}

// End closes every connection of a call that ended.
func (s *SFU) End(call id.ID) {
	s.post(call, func() { s.drop(call) })
}

// Keep is the open devices of every call the SFU should carry; it closes the rest.
func (s *SFU) Keep(open map[id.ID]map[id.ID]struct{}) {
	s.enqueue(job{all: true, run: func() {
		for call, room := range s.rooms {
			devices, ok := open[call]
			if !ok {
				s.drop(call)
				continue
			}
			for _, p := range room {
				if _, ok := devices[p.id]; !ok {
					s.leave(call, p.id)
				}
			}
		}
	}})
}

// Count is how many connections each call has now.
func (s *SFU) Count() map[id.ID]int {
	counts := map[id.ID]int{}
	s.wait(job{run: func() {
		for call, room := range s.rooms {
			counts[call] = len(room)
		}
	}})
	return counts
}

// post runs fn in the engine; the call is settled after it.
func (s *SFU) post(call id.ID, fn func()) { s.enqueue(job{call: call, run: fn}) }

func (s *SFU) enqueue(j job) {
	s.mu.Lock()
	s.queue = append(s.queue, j)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// wait runs j in the engine and returns when it ran (or after 5 s, if the engine stopped).
func (s *SFU) wait(j job) {
	done := make(chan struct{})
	run := j.run
	j.run = func() {
		defer close(done)
		run()
	}
	s.enqueue(j)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// run is the engine: it runs the jobs in order, and every second looks for dead connections and measures the screen
// shares.
func (s *SFU) run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			s.shutdown()
			return
		case <-s.wake:
		case <-ticker.C:
			s.enqueue(job{all: true, run: s.tick})
		}
		for {
			s.mu.Lock()
			jobs := s.queue
			s.queue = nil
			s.mu.Unlock()
			if len(jobs) == 0 {
				break
			}
			for _, j := range jobs {
				s.do(j)
			}
		}
	}
}

// do runs a job and settles what it touched. A panic drops the connections of the calls it touched (their state may
// be broken): their devices see the link fail and connect again.
func (s *SFU) do(j job) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("the call SFU failed; its calls connect again", "panic", fmt.Sprint(r))
			if j.all {
				for call := range s.rooms {
					s.drop(call)
				}
			} else if _, ok := s.rooms[j.call]; ok {
				s.drop(j.call)
			}
		}
	}()
	j.run()
	if j.all {
		for call := range s.rooms {
			s.settle(call)
		}
	} else if _, ok := s.rooms[j.call]; ok {
		s.settle(j.call)
	}
}

// tickNow runs the dead-connection checks and the measurements now (for tests).
func (s *SFU) tickNow() { s.wait(job{all: true, run: s.tick}) }

// tick marks the connections that are dead and measures the screen shares.
func (s *SFU) tick() {
	now := s.now()
	for _, room := range s.rooms {
		for _, p := range room {
			if p.isDead(now) {
				p.dead = true
				continue
			}
			s.measure(p, now)
		}
	}
}

func (s *SFU) shutdown() {
	for call := range s.rooms {
		s.drop(call)
	}
	s.mux.Close()
	s.conn.Close()
}

// send queues a description for a device.
func (s *SFU) send(call, participant id.ID, payload string) {
	s.outMu.Lock()
	s.outbox = append(s.outbox, Out{Call: call, Participant: participant, Kind: "description", Payload: payload})
	s.outMu.Unlock()
	select {
	case s.outWake <- struct{}{}:
	default:
	}
}

// deliver hands the queued messages out, in order, without ever holding up the engine.
func (s *SFU) deliver(ctx context.Context, out chan<- Out) {
	defer close(out)
	for {
		s.outMu.Lock()
		batch := s.outbox
		s.outbox = nil
		s.outMu.Unlock()
		for _, message := range batch {
			select {
			case out <- message:
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-s.outWake:
		case <-ctx.Done():
			return
		}
	}
}

// setEstimate sets the bandwidth estimate of a device's connection, as its estimator would (for tests).
func (s *SFU) setEstimate(call, participant id.ID, kbps uint64) {
	s.post(call, func() {
		if p := s.find(call, participant); p != nil {
			s.estimated(p, kbps)
		}
	})
}

// targetOf is the layer participant's connection wants of origin's camera now (for tests).
func (s *SFU) targetOf(call, participant, origin id.ID) Layer {
	target := Off
	s.wait(job{run: func() {
		p := s.find(call, participant)
		if p == nil {
			return
		}
		for _, o := range p.tracksOut {
			if o.origin.id == origin && o.simulcast {
				o.mu.Lock()
				target = o.target
				o.mu.Unlock()
			}
		}
	}})
	return target
}

func (s *SFU) find(call, participant id.ID) *peer {
	for _, p := range s.rooms[call] {
		if p.id == participant {
			return p
		}
	}
	return nil
}

// registerHeaderExtensions registers the RTP header extensions so that they get the ids browsers (and str0m, the
// Rust SFU) give them: 1 audio level, 2 abs-send-time, 3 transport-cc, 4 mid, 10 rid, 11 repaired rid, 13 video
// orientation. A device's ids win for what it negotiated; for the rest (the video sections the SFU offers a device
// that sent only audio so far) Pion takes the first free id in registration order. A browser refuses its own next
// offer when one id has two meanings in its BUNDLE group, so placeholders hold the ids between: registered for
// receiving only, they never appear in a section the SFU sends, and no device offers them.
func registerHeaderExtensions(media *webrtc.MediaEngine) error {
	audio := []webrtc.RTPCodecType{webrtc.RTPCodecTypeAudio}
	video := []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo}
	both := []webrtc.RTPCodecType{webrtc.RTPCodecTypeAudio, webrtc.RTPCodecTypeVideo}
	placeholder := func(id int) string { return "urn:orbit:sfu:unused-" + strconv.Itoa(id) }
	type extension struct {
		uri   string
		kinds []webrtc.RTPCodecType
	}
	order := []extension{
		{sdp.AudioLevelURI, audio}, {absSendTimeURI, both}, {sdp.TransportCCURI, both}, {sdp.SDESMidURI, both},
	}
	for id := 5; id <= 9; id++ {
		order = append(order, extension{placeholder(id), nil})
	}
	order = append(order, extension{sdp.SDESRTPStreamIDURI, video}, extension{sdp.SDESRepairRTPStreamIDURI, video},
		extension{placeholder(12), nil}, extension{videoOrientationURI, video})
	for _, e := range order {
		if e.kinds == nil {
			if err := media.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: e.uri},
				webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverDirectionRecvonly); err != nil {
				return err
			}
			continue
		}
		for _, kind := range e.kinds {
			if err := media.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: e.uri}, kind); err != nil {
				return err
			}
		}
	}
	return nil
}
