//! Orbit's SFU (selective forwarding unit): every device of a call sends its media here once, and the SFU forwards
//! it to the others, picking for each receiver the camera layer its connection carries. Relay mode sends every call
//! here; in P2P mode a call moves here when it grows past the peer-to-peer limit.
//!
//! One task owns one UDP socket and every connection (`str0m`, ICE-lite, pure-RustCrypto DTLS). The HTTP routes talk
//! to it through [`Sfu`]; what it has to say to a device ([`SfuOut`]) goes out like a call signal from `sfu`.

pub mod layers;
mod peer;

use std::collections::HashMap;
use std::net::SocketAddr;
use std::panic::{AssertUnwindSafe, catch_unwind};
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

    /// Binds `bind` and runs until `token` is cancelled. Devices reach it at `public`; `cap_kbps` is the camera
    /// limit the clients' top layer uses. Messages for devices arrive on the returned receiver.
    pub async fn start(
        bind: SocketAddr,
        public: SocketAddr,
        cap_kbps: u64,
        token: CancellationToken,
    ) -> std::io::Result<(Arc<Sfu>, mpsc::UnboundedReceiver<SfuOut>)> {
        let socket = UdpSocket::bind(bind).await?;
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

impl Engine {
    async fn run(
        mut self,
        mut commands: mpsc::UnboundedReceiver<Command>,
        token: CancellationToken,
    ) {
        let mut buf = vec![0u8; 2000];
        let mut wake = Instant::now() + IDLE;
        loop {
            let sleep = tokio::time::sleep_until(wake.into());
            tokio::select! {
                () = token.cancelled() => return,
                command = commands.recv() => match command {
                    Some(command) => self.command(command),
                    None => return,
                },
                received = self.socket.recv_from(&mut buf) => {
                    if let Ok((size, source)) = received {
                        self.receive(source, &buf[..size]);
                    }
                }
                () = sleep => {}
            }
            wake = self.pump();
        }
    }

    fn command(&mut self, command: Command) {
        match command {
            Command::Signal {
                call,
                participant,
                kind,
                payload,
            } => {
                if kind != "description" {
                    // ICE-lite: the SFU learns a device's address from its checks; its candidates are not needed.
                    return;
                }
                let room = self.rooms.entry(call).or_default();
                if !room.iter().any(|peer| peer.id == participant) {
                    let Some(mut peer) =
                        new_peer(participant, self.public, &self.certificate, self.cap_kbps)
                    else {
                        return;
                    };
                    for other in room.iter() {
                        for track in &other.tracks_in {
                            peer.open_track(other.id, track);
                        }
                    }
                    room.push(peer);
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
            }
            Command::Leave { call, participant } => {
                if let Some(room) = self.rooms.get_mut(&call) {
                    room.retain_mut(|peer| {
                        if peer.id == participant {
                            peer.rtc.disconnect();
                            false
                        } else {
                            peer.close_tracks_of(participant);
                            true
                        }
                    });
                }
            }
            Command::End { call } => {
                if let Some(room) = self.rooms.remove(&call) {
                    for mut peer in room {
                        peer.rtc.disconnect();
                    }
                }
            }
        }
    }

    fn receive(&mut self, source: SocketAddr, packet: &[u8]) {
        let destination = self.public;
        let Ok(receive) = Receive::new(Protocol::Udp, source, destination, packet) else {
            return;
        };
        let input = Input::Receive(Instant::now(), receive);
        for room in self.rooms.values_mut() {
            if let Some(peer) = room.iter_mut().find(|peer| peer.rtc.accepts(&input)) {
                let failed =
                    catch_unwind(AssertUnwindSafe(|| peer.rtc.handle_input(input).is_err()))
                        .unwrap_or(true);
                if failed {
                    peer.rtc.disconnect();
                }
                return;
            }
        }
    }

    /// Drives every connection until each waits: sends its packets, forwards its media within its call, and offers
    /// the tracks to add. Returns when to wake next.
    fn pump(&mut self) -> Instant {
        let now = Instant::now();
        let mut wake = now + IDLE;
        let mut offers = Vec::new();
        for (call, room) in &mut self.rooms {
            for peer in room.iter_mut() {
                let alive = catch_unwind(AssertUnwindSafe(|| {
                    peer.rtc.handle_input(Input::Timeout(now)).is_ok()
                }))
                .unwrap_or(false);
                if !alive {
                    peer.rtc.disconnect();
                }
            }
            for _round in 0..16 {
                let mut moved = false;
                for index in 0..room.len() {
                    let mut propagate = Vec::new();
                    let socket = &self.socket;
                    let peer = &mut room[index];
                    let result = catch_unwind(AssertUnwindSafe(|| {
                        loop {
                            if !peer.rtc.is_alive() {
                                return None;
                            }
                            match peer.poll(&mut propagate) {
                                Ok(Some(Output::Transmit(packet))) => {
                                    let _ =
                                        socket.try_send_to(&packet.contents, packet.destination);
                                }
                                Ok(Some(Output::Timeout(at))) => return Some(at),
                                Ok(_) => {}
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
                        apply(room, origin, propagate);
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
            room.retain(|peer| peer.rtc.is_alive());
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

/// What one device's output does to the others of its call.
fn apply(room: &mut [Peer], origin: Id, propagate: Vec<Propagate>) {
    for item in propagate {
        match item {
            Propagate::TrackOpen(track) => {
                for peer in room.iter_mut().filter(|peer| peer.id != origin) {
                    peer.open_track(origin, &track);
                }
            }
            Propagate::Media(data) => {
                for peer in room.iter_mut().filter(|peer| peer.id != origin) {
                    let _ = catch_unwind(AssertUnwindSafe(|| peer.forward(origin, &data)));
                }
            }
            Propagate::Keyframe {
                origin: sender,
                mid,
                rid,
                kind,
            } => {
                if let Some(peer) = room.iter_mut().find(|peer| peer.id == sender) {
                    peer.request_keyframe(mid, rid, kind);
                }
            }
        }
    }
}

fn new_peer(
    id: Id,
    public: SocketAddr,
    certificate: &orbit_rtc_crypto::DtlsCert,
    cap_kbps: u64,
) -> Option<Peer> {
    let mut rtc = Rtc::builder()
        .set_crypto_provider(orbit_rtc_crypto::provider())
        .set_dtls_cert(certificate.clone())
        .set_ice_lite(true)
        .enable_bwe(Some(Bitrate::kbps(300)))
        .build(Instant::now());
    rtc.add_local_candidate(Candidate::host(public, "udp").ok()?)?;
    Some(Peer::new(id, rtc, cap_kbps))
}
