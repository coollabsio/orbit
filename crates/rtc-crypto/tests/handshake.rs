//! A browser-like str0m client and an ICE-lite str0m server, both on this crate's crypto, connect in memory and
//! carry an Opus frame: DTLS, SRTP and STUN integrity all work without aws-lc or OpenSSL.

use std::net::SocketAddr;
use std::time::{Duration, Instant};

use str0m::change::SdpOffer;
use str0m::format::Codec;
use str0m::media::{Direction, Frequency, MediaKind, MediaTime};
use str0m::net::{Protocol, Receive};
use str0m::{Candidate, Event, Input, Output, Rtc};

fn rtc(lite: bool, now: Instant) -> Rtc {
    Rtc::builder()
        .set_crypto_provider(orbit_rtc_crypto::provider())
        .set_dtls_cert(orbit_rtc_crypto::certificate().unwrap())
        .set_ice_lite(lite)
        .build(now)
}

/// Runs `rtc` until it waits; delivers its packets to `other` and returns its events.
fn drive(rtc: &mut Rtc, other: &mut Rtc, now: Instant, events: &mut Vec<Event>) -> Instant {
    loop {
        match rtc.poll_output().unwrap() {
            Output::Timeout(at) => return at,
            Output::Transmit(packet) => {
                let receive = Receive::new(
                    Protocol::Udp,
                    packet.source,
                    packet.destination,
                    &packet.contents,
                )
                .unwrap();
                other.handle_input(Input::Receive(now, receive)).unwrap();
            }
            Output::Event(event) => events.push(event),
        }
    }
}

#[test]
fn client_and_ice_lite_server_connect_and_carry_audio() {
    let start = Instant::now();
    let client_addr: SocketAddr = "192.0.2.10:5000".parse().unwrap();
    let server_addr: SocketAddr = "198.51.100.20:3479".parse().unwrap();
    let mut client = rtc(false, start);
    let mut server = rtc(true, start);
    client
        .add_local_candidate(Candidate::host(client_addr, "udp").unwrap())
        .unwrap();
    server
        .add_local_candidate(Candidate::host(server_addr, "udp").unwrap())
        .unwrap();

    let mut change = client.sdp_api();
    let mid = change.add_media(MediaKind::Audio, Direction::SendRecv, None, None, None);
    let (offer, pending) = change.apply().unwrap();
    let offer = SdpOffer::from_sdp_string(&offer.to_sdp_string()).unwrap();
    let answer = server.sdp_api().accept_offer(offer).unwrap();
    client.sdp_api().accept_answer(pending, answer).unwrap();

    let mut now = start;
    let mut client_events = Vec::new();
    let mut server_events = Vec::new();
    let mut sent = false;
    for _ in 0..2000 {
        let a = drive(&mut client, &mut server, now, &mut client_events);
        let b = drive(&mut server, &mut client, now, &mut server_events);
        let connected = client_events
            .iter()
            .any(|event| matches!(event, Event::Connected));
        if connected && !sent {
            let writer = client.writer(mid).unwrap();
            let pt = writer
                .payload_params()
                .find(|params| params.spec().codec == Codec::Opus)
                .unwrap()
                .pt();
            writer
                .write(
                    pt,
                    now,
                    MediaTime::new(960, Frequency::FORTY_EIGHT_KHZ),
                    vec![1u8; 40],
                )
                .unwrap();
            sent = true;
        }
        if server_events
            .iter()
            .any(|event| matches!(event, Event::MediaData(data) if data.data.len() == 40))
        {
            assert!(
                server_events
                    .iter()
                    .any(|event| matches!(event, Event::Connected))
            );
            return;
        }
        now = a
            .min(b)
            .max(now + Duration::from_millis(1))
            .min(now + Duration::from_millis(50));
        client.handle_input(Input::Timeout(now)).unwrap();
        server.handle_input(Input::Timeout(now)).unwrap();
    }
    panic!("no audio frame reached the server: client {client_events:?}");
}
