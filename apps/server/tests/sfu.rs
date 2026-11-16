//! Orbit's SFU with real connections: two str0m clients (the RustCrypto stack, like the server) connect over
//! localhost UDP, and the audio of one reaches the other. Also the layer choice.

use std::collections::HashMap;
use std::net::{SocketAddr, UdpSocket};
use std::time::{Duration, Instant};

use orbit_platform::Id;
use orbit_server::calls::sfu::layers::{Layer, pick};
use orbit_server::calls::sfu::{Sfu, SfuOut};
use str0m::change::{SdpAnswer, SdpOffer, SdpPendingOffer};
use str0m::format::Codec;
use str0m::media::{Direction, Frequency, MediaKind, MediaTime, Mid};
use str0m::net::{Protocol, Receive};
use str0m::{Candidate, Event, Input, Output, Rtc};
use tokio_util::sync::CancellationToken;

struct Client {
    id: Id,
    rtc: Rtc,
    socket: UdpSocket,
    pending: Option<SdpPendingOffer>,
    audio: Mid,
    connected: bool,
    heard: usize,
}

impl Client {
    /// A client and its first offer.
    fn new() -> (Self, String) {
        let socket = UdpSocket::bind("127.0.0.1:0").unwrap();
        socket.set_nonblocking(true).unwrap();
        let mut rtc = Rtc::builder()
            .set_crypto_provider(orbit_rtc_crypto::provider())
            .set_dtls_cert(orbit_rtc_crypto::certificate().unwrap())
            .build(Instant::now());
        rtc.add_local_candidate(Candidate::host(socket.local_addr().unwrap(), "udp").unwrap())
            .unwrap();
        let mut change = rtc.sdp_api();
        let audio = change.add_media(MediaKind::Audio, Direction::SendRecv, None, None, None);
        change.add_channel("orbit".to_owned());
        let (offer, pending) = change.apply().unwrap();
        let first =
            serde_json::json!({ "type": "offer", "sdp": offer.to_sdp_string() }).to_string();
        let client = Self {
            id: Id::new_v7(),
            rtc,
            socket,
            pending: Some(pending),
            audio,
            connected: false,
            heard: 0,
        };
        (client, first)
    }

    /// An SFU message: an answer to our offer, or an offer of the SFU (we answer it).
    fn handle(&mut self, payload: &str) -> Option<String> {
        let description: serde_json::Value = serde_json::from_str(payload).unwrap();
        let sdp = description["sdp"].as_str().unwrap();
        if description["type"] == "answer" {
            let pending = self.pending.take().expect("an answer to a pending offer");
            self.rtc
                .sdp_api()
                .accept_answer(pending, SdpAnswer::from_sdp_string(sdp).unwrap())
                .unwrap();
            None
        } else {
            let answer = self
                .rtc
                .sdp_api()
                .accept_offer(SdpOffer::from_sdp_string(sdp).unwrap())
                .unwrap();
            Some(serde_json::json!({ "type": "answer", "sdp": answer.to_sdp_string() }).to_string())
        }
    }

    /// Sends and reads what is due; returns when to wake.
    fn drive(&mut self) -> Instant {
        let mut buf = [0u8; 2000];
        while let Ok((size, source)) = self.socket.recv_from(&mut buf) {
            let destination = self.socket.local_addr().unwrap();
            if let Ok(receive) = Receive::new(Protocol::Udp, source, destination, &buf[..size]) {
                let _ = self
                    .rtc
                    .handle_input(Input::Receive(Instant::now(), receive));
            }
        }
        let _ = self.rtc.handle_input(Input::Timeout(Instant::now()));
        loop {
            match self.rtc.poll_output().unwrap() {
                Output::Timeout(at) => return at,
                Output::Transmit(packet) => {
                    let _ = self.socket.send_to(&packet.contents, packet.destination);
                }
                Output::Event(Event::Connected) => self.connected = true,
                Output::Event(Event::MediaData(data)) if data.data.len() == 40 => self.heard += 1,
                Output::Event(_) => {}
            }
        }
    }

    fn speak(&mut self) {
        let Some(writer) = self.rtc.writer(self.audio) else {
            return;
        };
        let Some(pt) = writer
            .payload_params()
            .find(|params| params.spec().codec == Codec::Opus)
            .map(|params| params.pt())
        else {
            return;
        };
        let _ = writer.write(
            pt,
            Instant::now(),
            MediaTime::new(960, Frequency::FORTY_EIGHT_KHZ),
            vec![7u8; 40],
        );
    }
}

fn free_port() -> u16 {
    UdpSocket::bind("127.0.0.1:0")
        .unwrap()
        .local_addr()
        .unwrap()
        .port()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn audio_of_one_device_reaches_the_other_through_the_sfu() {
    let port = free_port();
    let address: SocketAddr = format!("127.0.0.1:{port}").parse().unwrap();
    let token = CancellationToken::new();
    let (sfu, mut out) = Sfu::start(address, address, 2500, token.clone())
        .await
        .unwrap();
    let call = Id::new_v7();
    let mut clients: HashMap<Id, Client> = HashMap::new();
    for _ in 0..2 {
        let (client, offer) = Client::new();
        sfu.signal(call, client.id, "description", offer);
        clients.insert(client.id, client);
    }
    let ids: Vec<Id> = clients.keys().copied().collect();
    let deadline = Instant::now() + Duration::from_secs(15);
    while Instant::now() < deadline {
        while let Ok(SfuOut {
            participant,
            payload,
            ..
        }) = out.try_recv()
        {
            let client = clients.get_mut(&participant).unwrap();
            if let Some(answer) = client.handle(&payload) {
                sfu.signal(call, participant, "description", answer);
            }
        }
        for client in clients.values_mut() {
            client.drive();
            if client.connected && client.id == ids[0] {
                client.speak();
            }
        }
        if clients[&ids[1]].heard > 0 {
            token.cancel();
            return;
        }
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    token.cancel();
    panic!(
        "no audio forwarded: connected {:?}",
        clients
            .values()
            .map(|client| client.connected)
            .collect::<Vec<_>>()
    );
}

#[test]
fn layers_drop_the_most_expensive_first_and_low_layers_last() {
    use Layer::{High, Low, Medium, Off};
    // Plenty of room: what each receiver wants.
    assert_eq!(
        pick(&[High, Medium, Low], 10_000, 2500),
        [High, Medium, Low]
    );
    // 2500 + 833 + 150 = 3483 > 2000: the High one steps down first.
    assert_eq!(
        pick(&[High, Medium, Low], 2000, 2500),
        [Medium, Medium, Low]
    );
    // Very little: everything ends at Low before any camera turns off.
    assert_eq!(pick(&[High, High, High], 450, 2500), [Low, Low, Low]);
    // Less than three Low layers: the last ones turn off.
    assert_eq!(pick(&[High, High, High], 300, 2500), [Low, Low, Off]);
    assert_eq!(pick(&[Off, Medium], 10_000, 2500), [Off, Medium]);
}
