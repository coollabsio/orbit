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

/// Runs every client and delivers the SFU's messages until `done` or 15 s.
async fn run_until(
    sfu: &Sfu,
    out: &mut tokio::sync::mpsc::UnboundedReceiver<SfuOut>,
    call: Id,
    clients: &mut HashMap<Id, Client>,
    seen: &mut Vec<(Id, String)>,
    mut each: impl FnMut(&mut HashMap<Id, Client>),
    done: impl Fn(&HashMap<Id, Client>, &[(Id, String)]) -> bool,
) -> bool {
    let deadline = Instant::now() + Duration::from_secs(15);
    while Instant::now() < deadline {
        while let Ok(SfuOut {
            participant,
            payload,
            ..
        }) = out.try_recv()
        {
            seen.push((participant, payload.clone()));
            let client = clients.get_mut(&participant).unwrap();
            if let Some(answer) = client.handle(&payload) {
                sfu.signal(call, participant, "description", answer);
            }
        }
        for client in clients.values_mut() {
            client.drive();
        }
        each(clients);
        if done(clients, seen) {
            return true;
        }
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
    false
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_screen_share_reaches_the_others_as_its_own_stream() {
    let address: SocketAddr = format!("127.0.0.1:{}", free_port()).parse().unwrap();
    let token = CancellationToken::new();
    let (sfu, mut out) = Sfu::start(address, address, 2500, token.clone())
        .await
        .unwrap();
    let call = Id::new_v7();
    let mut clients = HashMap::new();
    // A shares a screen: a video track in the stream "scr", which its description names.
    let (mut sharer, _) = Client::new();
    let mut change = sharer.rtc.sdp_api();
    change.add_media(
        MediaKind::Video,
        Direction::SendOnly,
        Some("scr".to_owned()),
        None,
        None,
    );
    let (offer, pending) = change.apply().unwrap();
    let _ = sharer.pending.replace(pending);
    // The first offer of `new` was never sent: this one replaces it.
    let payload =
        serde_json::json!({ "type": "offer", "sdp": offer.to_sdp_string(), "screen": "scr" })
            .to_string();
    let sharer_id = sharer.id;
    sfu.signal(call, sharer_id, "description", payload);
    clients.insert(sharer_id, sharer);
    let (viewer, offer) = Client::new();
    let viewer_id = viewer.id;
    sfu.signal(call, viewer_id, "description", offer);
    clients.insert(viewer_id, viewer);
    let mut seen = Vec::new();
    let screen = orbit_server::calls::sfu::stream_id(sharer_id, true);
    let found = run_until(
        &sfu,
        &mut out,
        call,
        &mut clients,
        &mut seen,
        |_| {},
        |_, seen| {
            seen.iter().any(|(to, payload)| {
                *to == viewer_id && payload.contains(&format!("a=msid:{screen} "))
            })
        },
    )
    .await;
    token.cancel();
    assert!(
        found,
        "the viewer gets an offer with the stream {screen}: {seen:?}"
    );
    assert!(screen.ends_with(".screen"));
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn when_both_offer_at_once_the_sfu_keeps_its_offer_and_the_device_gives_way() {
    let address: SocketAddr = format!("127.0.0.1:{}", free_port()).parse().unwrap();
    let token = CancellationToken::new();
    let (sfu, mut out) = Sfu::start(address, address, 2500, token.clone())
        .await
        .unwrap();
    let call = Id::new_v7();
    let mut clients = HashMap::new();
    let (first, offer) = Client::new();
    let first_id = first.id;
    sfu.signal(call, first_id, "description", offer);
    clients.insert(first_id, first);
    let mut seen = Vec::new();
    assert!(
        run_until(
            &sfu,
            &mut out,
            call,
            &mut clients,
            &mut seen,
            |_| {},
            |clients, _| clients[&first_id].connected
        )
        .await
    );
    // A second device joins and speaks: the SFU offers its audio to the first. That offer is held back, and the
    // first offers too, so both offers cross.
    let (second, offer) = Client::new();
    let second_id = second.id;
    sfu.signal(call, second_id, "description", offer);
    clients.insert(second_id, second);
    let deadline = Instant::now() + Duration::from_secs(15);
    let held = loop {
        assert!(
            Instant::now() < deadline,
            "the SFU offers the second's audio to the first"
        );
        if let Ok(SfuOut {
            participant,
            payload,
            ..
        }) = out.try_recv()
        {
            if participant == first_id && payload.contains("\"type\":\"offer\"") {
                break payload;
            }
            if let Some(answer) = clients.get_mut(&participant).unwrap().handle(&payload) {
                sfu.signal(call, participant, "description", answer);
            }
        }
        for client in clients.values_mut() {
            client.drive();
        }
        if clients[&second_id].connected {
            clients.get_mut(&second_id).unwrap().speak();
        }
        tokio::time::sleep(Duration::from_millis(5)).await;
    };
    let first = clients.get_mut(&first_id).unwrap();
    let mut change = first.rtc.sdp_api();
    change.add_media(MediaKind::Audio, Direction::SendOnly, None, None, None);
    let (glare, _) = change.apply().unwrap();
    let before = seen.len();
    sfu.signal(
        call,
        first_id,
        "description",
        serde_json::json!({ "type": "offer", "sdp": glare.to_sdp_string() }).to_string(),
    );
    // The first device is polite: it drops its offer and answers the SFU's.
    let answer = clients.get_mut(&first_id).unwrap().handle(&held).unwrap();
    sfu.signal(call, first_id, "description", answer);
    let ok = run_until(
        &sfu,
        &mut out,
        call,
        &mut clients,
        &mut seen,
        |clients| {
            if clients[&second_id].connected {
                clients.get_mut(&second_id).unwrap().speak();
            }
        },
        |clients, _| clients[&first_id].heard > 0,
    )
    .await;
    token.cancel();
    let answered_glare = seen[before..]
        .iter()
        .any(|(to, payload)| *to == first_id && payload.contains("\"type\":\"answer\""));
    assert!(
        !answered_glare,
        "the SFU answered an offer that crossed its own"
    );
    assert!(ok, "after the glare the first device hears the second");
}

#[test]
fn a_receiver_gets_the_best_lower_layer_while_the_wanted_one_does_not_come() {
    use orbit_server::calls::sfu::layer_goal;
    use str0m::media::Rid;
    let now = Instant::now();
    let fresh = Some(now - Duration::from_millis(100));
    let stale = Some(now - Duration::from_secs(5));
    // High comes: high.
    assert_eq!(
        layer_goal(&[fresh, fresh, fresh], Rid::from("h"), now),
        Rid::from("h")
    );
    // The sender stopped high (short of bandwidth): medium.
    assert_eq!(
        layer_goal(&[fresh, fresh, stale], Rid::from("h"), now),
        Rid::from("m")
    );
    assert_eq!(
        layer_goal(&[fresh, None, None], Rid::from("h"), now),
        Rid::from("l")
    );
    // Never a higher layer than wished.
    assert_eq!(
        layer_goal(&[stale, fresh, fresh], Rid::from("l"), now),
        Rid::from("l")
    );
    // Nothing comes yet: wait for the wish.
    assert_eq!(
        layer_goal(&[None, None, None], Rid::from("m"), now),
        Rid::from("m")
    );
}

#[tokio::test]
async fn the_sfu_binds_its_public_address_when_the_host_has_it() {
    let port = free_port();
    let token = CancellationToken::new();
    let any: SocketAddr = format!("0.0.0.0:{port}").parse().unwrap();
    let public: SocketAddr = format!("127.0.0.1:{port}").parse().unwrap();
    let _sfu = Sfu::start(any, public, 2500, token.clone()).await.unwrap();
    // Bound to 127.0.0.1 alone, another loopback address keeps the port free.
    assert!(UdpSocket::bind(format!("127.0.0.2:{port}")).is_ok());
    token.cancel();
    // An address this host does not have (behind NAT): it binds every address instead.
    let port = free_port();
    let token = CancellationToken::new();
    let any: SocketAddr = format!("0.0.0.0:{port}").parse().unwrap();
    let outside: SocketAddr = format!("192.0.2.1:{port}").parse().unwrap();
    let _sfu = Sfu::start(any, outside, 2500, token.clone()).await.unwrap();
    assert!(UdpSocket::bind(format!("127.0.0.2:{port}")).is_err());
    token.cancel();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_device_sends_at_most_two_tracks_of_a_kind() {
    let address: SocketAddr = format!("127.0.0.1:{}", free_port()).parse().unwrap();
    let token = CancellationToken::new();
    let (sfu, mut out) = Sfu::start(address, address, 2500, token.clone())
        .await
        .unwrap();
    let call = Id::new_v7();
    let mut clients = HashMap::new();
    // The sender's offer has its microphone and three more audio tracks.
    let (mut sender, _) = Client::new();
    let mut change = sender.rtc.sdp_api();
    for _ in 0..4 {
        change.add_media(MediaKind::Audio, Direction::SendOnly, None, None, None);
    }
    let (offer, pending) = change.apply().unwrap();
    sender.pending = Some(pending);
    let sender_id = sender.id;
    sfu.signal(
        call,
        sender_id,
        "description",
        serde_json::json!({ "type": "offer", "sdp": offer.to_sdp_string() }).to_string(),
    );
    clients.insert(sender_id, sender);
    let (viewer, offer) = Client::new();
    let viewer_id = viewer.id;
    sfu.signal(call, viewer_id, "description", offer);
    clients.insert(viewer_id, viewer);
    let mut seen = Vec::new();
    let stream = format!("a=msid:{sender_id} ");
    let offered = |seen: &[(Id, String)]| {
        seen.iter()
            .filter(|(to, payload)| *to == viewer_id && payload.contains("\"type\":\"offer\""))
            .map(|(_, payload)| payload.matches(&stream).count())
            .max()
            .unwrap_or(0)
    };
    run_until(
        &sfu,
        &mut out,
        call,
        &mut clients,
        &mut seen,
        |_| {},
        |_, seen| offered(seen) >= 2,
    )
    .await;
    // Time for any more track to be offered.
    run_until(
        &sfu,
        &mut out,
        call,
        &mut clients,
        &mut seen,
        |_| {},
        |_, _| false,
    )
    .await;
    token.cancel();
    assert_eq!(offered(&seen), 2, "{seen:?}");
}

#[test]
fn a_still_screen_share_leaves_room_for_cameras() {
    use orbit_server::calls::sfu::screen_need;
    assert_eq!(screen_need(0, 80), 100);
    // More at once, less slowly, and never more than a share may need.
    assert_eq!(screen_need(100, 800), 1000);
    assert_eq!(screen_need(1000, 0), 500);
    assert_eq!(screen_need(0, 9000), 1500);
}

/// An offer of `rtc`, as a client names its connection.
fn named_offer(rtc: &mut Rtc, connection: &str, screens: &[String]) -> (String, SdpPendingOffer) {
    let mut change = rtc.sdp_api();
    change.add_channel("orbit".to_owned());
    let (offer, pending) = change.apply().unwrap();
    let payload = serde_json::json!({ "type": "offer", "sdp": offer.to_sdp_string(), "connection": connection, "screens": screens });
    (payload.to_string(), pending)
}

fn new_rtc() -> Rtc {
    Rtc::builder()
        .set_crypto_provider(orbit_rtc_crypto::provider())
        .set_dtls_cert(orbit_rtc_crypto::certificate().unwrap())
        .build(Instant::now())
}

async fn message(out: &mut tokio::sync::mpsc::UnboundedReceiver<SfuOut>) -> serde_json::Value {
    let message = tokio::time::timeout(Duration::from_secs(5), out.recv())
        .await
        .expect("the SFU answers")
        .unwrap();
    serde_json::from_str(&message.payload).unwrap()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_new_connection_of_a_device_replaces_its_old_one() {
    let address: SocketAddr = format!("127.0.0.1:{}", free_port()).parse().unwrap();
    let token = CancellationToken::new();
    let (sfu, mut out) = Sfu::start(address, address, 2500, token.clone())
        .await
        .unwrap();
    let (call, device) = (Id::new_v7(), Id::new_v7());
    let (first, _) = named_offer(&mut new_rtc(), "a", &[]);
    sfu.signal(call, device, "description", first);
    let answer = message(&mut out).await;
    assert_eq!(
        (&answer["type"], &answer["connection"]),
        (&"answer".into(), &"a".into())
    );
    // The old one is still there (nothing said that it died): the new one is answered all the same.
    let (second, pending) = {
        let mut rtc = new_rtc();
        let (offer, pending) = named_offer(&mut rtc, "b", &[]);
        (offer, (rtc, pending))
    };
    sfu.signal(call, device, "description", second);
    let answer = message(&mut out).await;
    assert_eq!(
        (&answer["type"], &answer["connection"]),
        (&"answer".into(), &"b".into())
    );
    let (mut rtc, pending) = pending;
    rtc.sdp_api()
        .accept_answer(
            pending,
            SdpAnswer::from_sdp_string(answer["sdp"].as_str().unwrap()).unwrap(),
        )
        .unwrap();
    assert_eq!(sfu.count().await.get(&call), Some(&1));
    // What the old one still had on its way changes nothing.
    sfu.signal(
        call,
        device,
        "description",
        serde_json::json!({ "type": "answer", "sdp": "v=0", "connection": "a" }).to_string(),
    );
    assert_eq!(sfu.count().await.get(&call), Some(&1));
    token.cancel();
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_screen_share_is_known_by_its_mid_and_keeps_its_place_when_it_stops_and_starts() {
    let address: SocketAddr = format!("127.0.0.1:{}", free_port()).parse().unwrap();
    let token = CancellationToken::new();
    let (sfu, mut out) = Sfu::start(address, address, 2500, token.clone())
        .await
        .unwrap();
    let call = Id::new_v7();
    let mut clients = HashMap::new();
    let mut seen = Vec::new();
    for _ in 0..2 {
        let (client, offer) = Client::new();
        sfu.signal(call, client.id, "description", offer);
        clients.insert(client.id, client);
    }
    let ids: Vec<Id> = clients.keys().copied().collect();
    let (sharer, viewer) = (ids[0], ids[1]);
    let ready = run_until(
        &sfu,
        &mut out,
        call,
        &mut clients,
        &mut seen,
        |_| {},
        |clients, seen| {
            clients
                .values()
                .all(|client| client.connected && client.pending.is_none())
                && seen
                    .iter()
                    .filter(|(_, payload)| payload.contains("\"offer\""))
                    .count()
                    == 2
        },
    )
    .await;
    assert!(ready, "both connect and get each other's audio");
    let screen = {
        let client = clients.get_mut(&sharer).unwrap();
        let mut change = client.rtc.sdp_api();
        let mid = change.add_media(MediaKind::Video, Direction::SendOnly, None, None, None);
        let (offer, pending) = change.apply().unwrap();
        client.pending = Some(pending);
        let payload = serde_json::json!({ "type": "offer", "sdp": offer.to_sdp_string(), "screens": [mid.to_string()] });
        sfu.signal(call, sharer, "description", payload.to_string());
        mid
    };
    let stream = format!(
        "a=msid:{} ",
        orbit_server::calls::sfu::stream_id(sharer, true)
    );
    let offers = |seen: &[(Id, String)]| {
        seen.iter()
            .filter(|(to, payload)| {
                *to == viewer && payload.contains("\"offer\"") && payload.contains(&stream)
            })
            .map(|(_, payload)| payload.clone())
            .collect::<Vec<_>>()
    };
    let shown = run_until(
        &sfu,
        &mut out,
        call,
        &mut clients,
        &mut seen,
        |_| {},
        |clients, seen| !offers(seen).is_empty() && clients[&sharer].pending.is_none(),
    )
    .await;
    assert!(shown, "the viewer gets the share");
    let sections = |payload: &str| payload.matches("m=").count();
    let before = sections(&offers(&seen)[0]);
    // Off and on again, twice, with the next offer right behind each answer.
    for direction in [
        Direction::Inactive,
        Direction::SendOnly,
        Direction::Inactive,
        Direction::SendOnly,
    ] {
        let known = seen.len();
        let client = clients.get_mut(&sharer).unwrap();
        let mut change = client.rtc.sdp_api();
        change.set_direction(screen, direction);
        let (offer, pending) = change.apply().unwrap();
        client.pending = Some(pending);
        let payload = serde_json::json!({ "type": "offer", "sdp": offer.to_sdp_string(), "screens": [screen.to_string()] });
        sfu.signal(call, sharer, "description", payload.to_string());
        let moved = run_until(
            &sfu,
            &mut out,
            call,
            &mut clients,
            &mut seen,
            |_| {},
            |clients, seen| {
                clients[&sharer].pending.is_none()
                    && seen[known..]
                        .iter()
                        .any(|(to, payload)| *to == viewer && payload.contains("\"offer\""))
            },
        )
        .await;
        assert!(moved, "the viewer hears of {direction:?}");
    }
    let last = seen
        .iter()
        .rev()
        .find(|(to, payload)| *to == viewer && payload.contains("\"offer\""))
        .unwrap();
    assert_eq!(sections(&last.1), before, "no new section for each time");
    token.cancel();
}
