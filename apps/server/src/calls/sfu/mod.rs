//! Orbit's SFU (selective forwarding unit): every device of a call sends its media here once, and the SFU forwards
//! it to the others, picking for each receiver the camera layer its connection carries. Relay mode sends every call
//! here; in P2P mode a call moves here when it grows past the peer-to-peer limit.
//!
//! One task owns one UDP socket and every connection (`str0m`, ICE-lite, pure-RustCrypto DTLS). The HTTP routes talk
//! to it through [`Sfu`]; what it has to say to a device ([`SfuOut`]) goes out like a call signal from `sfu`.

pub mod layers;
mod peer;

pub use self::peer::{layer_goal, screen_need, stream_id};

/// The longest signal between a device and the SFU: the SFU's offers grow with the people in the call.
pub const MAX_SFU_SIGNAL_BYTES: usize = 524_288;

use std::collections::{HashMap, HashSet};
use std::net::SocketAddr;
use std::panic::{AssertUnwindSafe, catch_unwind};

use futures_util::FutureExt;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, Instant};

use orbit_platform::{Database, Id};
use str0m::bwe::Bitrate;
use str0m::net::{Protocol, Receive};
use str0m::{Candidate, Input, Output, Rtc};
use tokio::net::UdpSocket;
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;

use self::peer::{Peer, Propagate};

/// A message from the SFU to one device of a call.
#[derive(Clone, Debug)]
pub struct SfuOut {
    pub call: Id,
    pub participant: Id,
    /// `description` (an answer or an offer).
    pub kind: &'static str,
    pub payload: String,
}

enum Command {
    Signal {
        call: Id,
        participant: Id,
        kind: String,
        payload: String,
    },
    Leave {
        call: Id,
        participant: Id,
    },
    End {
        call: Id,
    },
    /// The open devices of every call this SFU carries: anything else closes.
    Keep(HashMap<Id, HashSet<Id>>),
    /// The connections of each call (for tests and Admin).
    Count(tokio::sync::oneshot::Sender<HashMap<Id, usize>>),
}

/// The SFU of this server, while it runs.
pub struct Sfu {
    commands: mpsc::UnboundedSender<Command>,
    /// The address devices reach it at.
    pub address: SocketAddr,
}

/// Where the running SFU of a database is kept, for the routes.
#[derive(Default)]
struct Slot(Mutex<Option<Arc<Sfu>>>);

impl Sfu {
    /// The SFU this server runs, if any.
    #[must_use]
    pub fn of(database: &Database) -> Option<Arc<Sfu>> {
        database
            .extension(Slot::default)
            .0
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .clone()
    }

    /// Makes `sfu` the one of `database` (or none).
    pub fn install(database: &Database, sfu: Option<Arc<Sfu>>) {
        *database
            .extension(Slot::default)
            .0
            .lock()
            .unwrap_or_else(PoisonError::into_inner) = sfu;
    }

    /// Binds `public` when this host has that address, else `bind` (behind NAT or in Docker), and runs until `token`
    /// is cancelled. Bound to one address, replies leave from the address devices sent to, also on a host with more
    /// than one. `cap_kbps` is the camera limit the clients' top layer uses. Messages for devices arrive on the
    /// returned receiver.
    pub async fn start(
        bind: SocketAddr,
        public: SocketAddr,
        cap_kbps: u64,
        token: CancellationToken,
    ) -> std::io::Result<(Arc<Sfu>, mpsc::UnboundedReceiver<SfuOut>)> {
        let socket = match UdpSocket::bind(public).await {
            Ok(socket) => socket,
            Err(error) if error.kind() == std::io::ErrorKind::AddrNotAvailable => {
                UdpSocket::bind(bind).await?
            }
            Err(error) => return Err(error),
        };
        let certificate = orbit_rtc_crypto::certificate()
            .map_err(|error| std::io::Error::other(format!("SFU certificate: {error}")))?;
        let (commands, receiver) = mpsc::unbounded_channel();
        let (outbox, out) = mpsc::unbounded_channel();
        let engine = Engine {
            socket,
            public,
            cap_kbps,
            certificate,
            rooms: HashMap::new(),
            outbox,
        };
        tokio::spawn(engine.run(receiver, token));
        Ok((
            Arc::new(Sfu {
                commands,
                address: public,
            }),
            out,
        ))
    }

    /// A signal from a device of `call` (its first offer opens its connection).
    pub fn signal(&self, call: Id, participant: Id, kind: &str, payload: String) {
        let _ = self.commands.send(Command::Signal {
            call,
            participant,
            kind: kind.to_owned(),
            payload,
        });
    }

    /// The device left the call: its connection closes and its tracks stop for the others.
    pub fn leave(&self, call: Id, participant: Id) {
        let _ = self.commands.send(Command::Leave { call, participant });
    }

    /// The call ended.
    pub fn end(&self, call: Id) {
        let _ = self.commands.send(Command::End { call });
    }

    /// The open devices of every call this SFU should carry; it closes the rest.
    pub fn keep(&self, open: HashMap<Id, HashSet<Id>>) {
        let _ = self.commands.send(Command::Keep(open));
    }

    /// How many connections each call has now.
    pub async fn count(&self) -> HashMap<Id, usize> {
        let (sender, receiver) = tokio::sync::oneshot::channel();
        let _ = self.commands.send(Command::Count(sender));
        receiver.await.unwrap_or_default()
    }
}

struct Engine {
    socket: UdpSocket,
    public: SocketAddr,
    cap_kbps: u64,
    certificate: orbit_rtc_crypto::DtlsCert,
    rooms: HashMap<Id, Vec<Peer>>,
    outbox: mpsc::UnboundedSender<SfuOut>,
}

/// The longest the loop sleeps without a packet or a command.
const IDLE: Duration = Duration::from_millis(100);
/// Packets read at once before the connections run.
const BATCH: usize = 64;

impl Engine {
    /// Runs until `token` is cancelled or the `Sfu` is dropped. A panic in a step drops every connection (their
    /// state may be broken) and the loop goes on: the devices see their link fail and connect again.
    async fn run(
        mut self,
        mut commands: mpsc::UnboundedReceiver<Command>,
        token: CancellationToken,
    ) {
        let mut buf = vec![0u8; 2000];
        let mut wake = Instant::now() + IDLE;
        loop {
            let step = AssertUnwindSafe(self.step(&mut commands, &token, &mut buf, wake));
            match step.catch_unwind().await {
                Ok(Some(next)) => wake = next,
                Ok(None) => return,
                Err(_) => {
                    tracing::error!("the call SFU failed; its calls connect again");
                    self.rooms.clear();
                    wake = Instant::now() + IDLE;
                }
            }
        }
    }

    /// Waits for a command, packets or the timer, and runs the connections they touch. Returns when to wake next;
    /// `None` stops the SFU.
    async fn step(
        &mut self,
        commands: &mut mpsc::UnboundedReceiver<Command>,
        token: &CancellationToken,
        buf: &mut [u8],
        wake: Instant,
    ) -> Option<Instant> {
        let sleep = tokio::time::sleep_until(wake.into());
        let mut touched: HashSet<Id> = HashSet::new();
        let mut all = false;
        tokio::select! {
            () = token.cancelled() => return None,
            command = commands.recv() => match command {
                Some(command) => {
                    if let Some(call) = self.command(command) {
                        touched.insert(call);
                    } else {
                        all = true;
                    }
                }
                None => return None,
            },
            received = self.socket.recv_from(buf) => {
                if let Ok((size, source)) = received {
                    touched.extend(self.receive(source, &buf[..size]));
                    // More packets that wait: read them before the connections run.
                    for _ in 0..BATCH {
                        match self.socket.try_recv_from(buf) {
                            Ok((size, source)) => touched.extend(self.receive(source, &buf[..size])),
                            Err(_) => break,
                        }
                    }
                }
            }
            () = sleep => all = true,
        }
        let now = Instant::now();
        if all || now >= wake {
            return Some(self.pump(None, now));
        }
        let mut next = wake;
        for call in touched {
            next = next.min(self.pump(Some(call), now));
        }
        Some(next)
    }

    /// Runs a command; returns the call it touched (`None`: look at every call).
    fn command(&mut self, command: Command) -> Option<Id> {
        match command {
            Command::Signal {
                call,
                participant,
                kind,
                payload,
            } => {
                if kind != "description" {
                    // ICE-lite: the SFU learns a device's address from its checks; its candidates are not needed.
                    return Some(call);
                }
                let room = self.rooms.entry(call).or_default();
                // The device made a new connection (its network changed, its page slept): the old one is gone, even if
                // nothing said so yet.
                let connection = peer::offered_connection(&payload);
                if room
                    .iter()
                    .any(|peer| peer.id == participant && peer.replaced_by(connection.as_deref()))
                {
                    leave(room, participant);
                }
                if !room.iter().any(|peer| peer.id == participant) {
                    let public = self.public;
                    let cap = self.cap_kbps;
                    let certificate = &self.certificate;
                    let Ok(Some(mut peer)) = catch_unwind(AssertUnwindSafe(|| {
                        new_peer(participant, public, certificate, cap, connection.clone())
                    })) else {
                        return Some(call);
                    };
                    let mut asks = Vec::new();
                    for other in room.iter() {
                        for track in &other.tracks_in {
                            let _ = catch_unwind(AssertUnwindSafe(|| {
                                peer.open_track(other.id, track, &mut asks)
                            }));
                        }
                    }
                    room.push(peer);
                    apply(room, participant, asks);
                }
                let peer = room
                    .iter_mut()
                    .find(|peer| peer.id == participant)
                    .expect("added above");
                let answer =
                    catch_unwind(AssertUnwindSafe(|| peer.describe(&payload))).unwrap_or(None);
                if let Some(answer) = answer {
                    self.send(call, participant, answer);
                }
                Some(call)
            }
            Command::Leave { call, participant } => {
                if let Some(room) = self.rooms.get_mut(&call) {
                    leave(room, participant);
                }
                Some(call)
            }
            Command::End { call } => {
                if let Some(room) = self.rooms.remove(&call) {
                    for mut peer in room {
                        peer.rtc.disconnect();
                    }
                }
                Some(call)
            }
            Command::Keep(open) => {
                self.rooms.retain(|call, room| {
                    let Some(devices) = open.get(call) else {
                        for peer in room.iter_mut() {
                            peer.rtc.disconnect();
                        }
                        return false;
                    };
                    let gone: Vec<Id> = room
                        .iter()
                        .map(|peer| peer.id)
                        .filter(|id| !devices.contains(id))
                        .collect();
                    for participant in gone {
                        leave(room, participant);
                    }
                    true
                });
                None
            }
            Command::Count(reply) => {
                let _ = reply.send(
                    self.rooms
                        .iter()
                        .map(|(call, room)| (*call, room.len()))
                        .collect(),
                );
                Some(Id::new_v7())
            }
        }
    }

    /// A packet for one connection; returns its call.
    fn receive(&mut self, source: SocketAddr, packet: &[u8]) -> Option<Id> {
        let Ok(receive) = Receive::new(Protocol::Udp, source, self.public, packet) else {
            return None;
        };
        let input = Input::Receive(Instant::now(), receive);
        for (call, room) in &mut self.rooms {
            if let Some(peer) = room.iter_mut().find(|peer| peer.rtc.accepts(&input)) {
                let failed =
                    catch_unwind(AssertUnwindSafe(|| peer.rtc.handle_input(input).is_err()))
                        .unwrap_or(true);
                if failed {
                    peer.rtc.disconnect();
                }
                return Some(*call);
            }
        }
        None
    }

    /// Drives the connections of one call (or of every call) until each waits: sends their packets, forwards their
    /// media, and offers the tracks to add. Returns when to wake next.
    fn pump(&mut self, only: Option<Id>, now: Instant) -> Instant {
        let mut wake = now + IDLE;
        let mut offers = Vec::new();
        let socket = &self.socket;
        for (call, room) in &mut self.rooms {
            if only.is_some_and(|only| only != *call) {
                continue;
            }
            for peer in room.iter_mut() {
                let alive = catch_unwind(AssertUnwindSafe(|| {
                    peer.rtc.handle_input(Input::Timeout(now)).is_ok()
                }))
                .unwrap_or(false);
                if !alive || peer.dead(now) {
                    peer.rtc.disconnect();
                }
            }
            for _round in 0..16 {
                let mut moved = false;
                for index in 0..room.len() {
                    let mut propagate = Vec::new();
                    let peer = &mut room[index];
                    let result = catch_unwind(AssertUnwindSafe(|| {
                        loop {
                            if !peer.rtc.is_alive() {
                                return None;
                            }
                            match peer.poll(&mut propagate) {
                                Ok(Output::Transmit(packet)) => {
                                    let _ =
                                        socket.try_send_to(&packet.contents, packet.destination);
                                }
                                Ok(Output::Timeout(at)) => return Some(at),
                                Ok(Output::Event(_)) => {}
                                Err(_) => return None,
                            }
                        }
                    }));
                    match result {
                        Ok(Some(at)) => wake = wake.min(at),
                        _ => room[index].rtc.disconnect(),
                    }
                    if !propagate.is_empty() {
                        moved = true;
                        let origin = room[index].id;
                        let _ = catch_unwind(AssertUnwindSafe(|| apply(room, origin, propagate)));
                    }
                }
                if !moved {
                    break;
                }
            }
            for peer in room.iter_mut() {
                if let Some(offer) =
                    catch_unwind(AssertUnwindSafe(|| peer.negotiate())).unwrap_or(None)
                {
                    offers.push((*call, peer.id, offer));
                }
            }
            let gone: Vec<Id> = room
                .iter()
                .filter(|peer| !peer.rtc.is_alive())
                .map(|peer| peer.id)
                .collect();
            for participant in gone {
                leave(room, participant);
            }
        }
        self.rooms.retain(|_, room| !room.is_empty());
        for (call, participant, offer) in offers {
            self.send(call, participant, offer);
        }
        wake.max(now + Duration::from_millis(1))
    }

    fn send(&self, call: Id, participant: Id, payload: String) {
        let _ = self.outbox.send(SfuOut {
            call,
            participant,
            kind: "description",
            payload,
        });
    }
}

/// A device leaves its call's room: its connection closes and its tracks stop for the others.
fn leave(room: &mut Vec<Peer>, participant: Id) {
    room.retain_mut(|peer| {
        if peer.id == participant {
            peer.rtc.disconnect();
            false
        } else {
            peer.close_tracks_of(participant, None);
            true
        }
    });
}

/// What one device's output does to the others of its call.
fn apply(room: &mut [Peer], origin: Id, propagate: Vec<Propagate>) {
    let mut asks = Vec::new();
    for item in propagate {
        match item {
            Propagate::TrackOpen(track) => {
                for peer in room.iter_mut().filter(|peer| peer.id != origin) {
                    peer.open_track(origin, &track, &mut asks);
                }
            }
            Propagate::TrackClose(mid) => {
                for peer in room.iter_mut().filter(|peer| peer.id != origin) {
                    peer.close_tracks_of(origin, Some(mid));
                }
            }
            Propagate::Media(data) => {
                for peer in room.iter_mut().filter(|peer| peer.id != origin) {
                    if let Some((mid, rid)) = peer.forward(origin, &data) {
                        asks.push(Propagate::Keyframe {
                            origin,
                            mid,
                            rid,
                            kind: str0m::media::KeyframeRequestKind::Pli,
                        });
                    }
                }
            }
            keyframe @ Propagate::Keyframe { .. } => asks.push(keyframe),
        }
    }
    for ask in asks {
        if let Propagate::Keyframe {
            origin: sender,
            mid,
            rid,
            kind,
        } = ask
            && let Some(peer) = room.iter_mut().find(|peer| peer.id == sender)
        {
            peer.request_keyframe(mid, rid, kind);
        }
    }
}

fn new_peer(
    id: Id,
    public: SocketAddr,
    certificate: &orbit_rtc_crypto::DtlsCert,
    cap_kbps: u64,
    connection: Option<String>,
) -> Option<Peer> {
    // Opus, VP8 and H264 only: every browser and phone has them, and short offers stay short with many people.
    let mut rtc = Rtc::builder()
        .set_crypto_provider(orbit_rtc_crypto::provider())
        .set_dtls_cert(certificate.clone())
        .set_ice_lite(true)
        .clear_codecs()
        .enable_opus(true, true)
        .enable_vp8(true)
        .enable_h264(true)
        .enable_bwe(Some(Bitrate::kbps(300)))
        .build(Instant::now());
    rtc.add_local_candidate(Candidate::host(public, "udp").ok()?)?;
    Some(Peer::new(id, rtc, cap_kbps, connection))
}
