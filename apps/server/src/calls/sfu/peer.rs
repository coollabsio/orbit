//! One device's connection to the SFU: the tracks it sends, the tracks of the others it receives, its layer wishes
//! and its bandwidth estimate.

use std::collections::HashMap;
use std::time::Instant;

use orbit_platform::Id;
use str0m::change::{SdpAnswer, SdpOffer, SdpPendingOffer};
use str0m::channel::ChannelId;
use str0m::media::{Direction, KeyframeRequestKind, MediaData, MediaKind, MediaTime, Mid, Rid};
use str0m::{Event, Output, Rtc};

use super::layers::{self, Layer};

/// A track a device sends.
#[derive(Clone, Debug)]
pub(super) struct TrackIn {
    pub mid: Mid,
    pub kind: MediaKind,
    pub screen: bool,
    pub simulcast: bool,
    last_keyframe_request: Option<Instant>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum OutState {
    ToOpen,
    Negotiating(Mid),
    Open(Mid),
    ToStop(Mid),
    NegotiatingStop(Mid),
}

/// Another device's track, sent to this device.
#[derive(Clone, Debug)]
pub(super) struct TrackOut {
    pub origin: Id,
    pub origin_mid: Mid,
    pub kind: MediaKind,
    pub screen: bool,
    pub simulcast: bool,
    state: OutState,
    /// The layer forwarded now, and the one wanted next (switched on its next keyframe).
    current: Option<Rid>,
    target: Option<Rid>,
    /// Added to the RTP time after a layer switch, so the receiver sees one timeline.
    offset: i64,
    last_time: Option<MediaTime>,
}

impl TrackOut {
    fn mid(&self) -> Option<Mid> {
        match self.state {
            OutState::ToOpen => None,
            OutState::Negotiating(mid)
            | OutState::Open(mid)
            | OutState::ToStop(mid)
            | OutState::NegotiatingStop(mid) => Some(mid),
        }
    }
}

/// What a peer's output asks the room to do.
pub(super) enum Propagate {
    TrackOpen(TrackIn),
    Media(MediaData),
    /// A receiver asks the sender of `origin`'s track `mid` (layer `rid`) for a keyframe.
    Keyframe {
        origin: Id,
        mid: Mid,
        rid: Option<Rid>,
        kind: KeyframeRequestKind,
    },
}

pub(super) struct Peer {
    pub id: Id,
    pub rtc: Rtc,
    pending: Option<SdpPendingOffer>,
    /// The stream id of the device's screen share (its descriptions say which).
    screen_stream: Option<String>,
    channel: Option<ChannelId>,
    pub tracks_in: Vec<TrackIn>,
    pub tracks_out: Vec<TrackOut>,
    /// The layer it wants of each other device's camera; Low until it says.
    wants: HashMap<Id, Layer>,
    estimate_kbps: u64,
    cap_kbps: u64,
}

/// A description as the clients send it: an offer or an answer, and the stream id of the screen share.
#[derive(serde::Deserialize)]
struct Description {
    #[serde(rename = "type")]
    kind: String,
    sdp: String,
    #[serde(default)]
    screen: Option<String>,
}

#[derive(serde::Deserialize)]
struct Wishes {
    want: HashMap<Id, Layer>,
}

impl Peer {
    pub fn new(id: Id, rtc: Rtc, cap_kbps: u64) -> Self {
        Self {
            id,
            rtc,
            pending: None,
            screen_stream: None,
            channel: None,
            tracks_in: Vec::new(),
            tracks_out: Vec::new(),
            wants: HashMap::new(),
            estimate_kbps: 300,
            cap_kbps,
        }
    }

    /// A description from the device. Returns the answer to send back, if it was an offer.
    pub fn describe(&mut self, payload: &str) -> Option<String> {
        let description: Description = serde_json::from_str(payload).ok()?;
        if description.screen.is_some() || description.kind == "offer" {
            self.screen_stream = description.screen;
        }
        match description.kind.as_str() {
            "offer" => {
                let offer = SdpOffer::from_sdp_string(&description.sdp).ok()?;
                let answer = self.rtc.sdp_api().accept_offer(offer).ok()?;
                // The device's offer cancels ours: what was being added or stopped is done again.
                self.pending = None;
                for track in &mut self.tracks_out {
                    track.state = match track.state {
                        OutState::Negotiating(_) => OutState::ToOpen,
                        OutState::NegotiatingStop(mid) => OutState::ToStop(mid),
                        state => state,
                    };
                }
                Some(
                    serde_json::json!({ "type": "answer", "sdp": answer.to_sdp_string() })
                        .to_string(),
                )
            }
            "answer" => {
                let pending = self.pending.take()?;
                let answer = SdpAnswer::from_sdp_string(&description.sdp).ok()?;
                self.rtc.sdp_api().accept_answer(pending, answer).ok()?;
                for track in &mut self.tracks_out {
                    if let OutState::Negotiating(mid) = track.state {
                        track.state = OutState::Open(mid);
                    }
                }
                self.tracks_out
                    .retain(|track| !matches!(track.state, OutState::NegotiatingStop(_)));
                None
            }
            _ => None,
        }
    }

    /// Offers the tracks to add or stop, when nothing is being negotiated. Returns the offer to send.
    pub fn negotiate(&mut self) -> Option<String> {
        if self.pending.is_some() {
            return None;
        }
        let mut change = self.rtc.sdp_api();
        for track in &mut self.tracks_out {
            match track.state {
                OutState::ToOpen => {
                    let stream = if track.screen {
                        format!("{}:screen", track.origin)
                    } else {
                        track.origin.to_string()
                    };
                    let mid =
                        change.add_media(track.kind, Direction::SendOnly, Some(stream), None, None);
                    track.state = OutState::Negotiating(mid);
                }
                OutState::ToStop(mid) => {
                    change.stop_media(mid);
                    track.state = OutState::NegotiatingStop(mid);
                }
                _ => {}
            }
        }
        if !change.has_changes() {
            return None;
        }
        let (offer, pending) = change.apply()?;
        self.pending = Some(pending);
        Some(serde_json::json!({ "type": "offer", "sdp": offer.to_sdp_string() }).to_string())
    }

    /// The next output of the connection: a packet to send, a time to wake, or what the room must do.
    pub fn poll(
        &mut self,
        propagate: &mut Vec<Propagate>,
    ) -> Result<Option<Output>, str0m::RtcError> {
        loop {
            let output = self.rtc.poll_output()?;
            let Output::Event(event) = output else {
                return Ok(Some(output));
            };
            match event {
                Event::MediaAdded(added) if added.direction.is_receiving() => {
                    let screen = self.screen_stream.as_deref().is_some_and(|screen| {
                        self.rtc
                            .media(added.mid)
                            .is_some_and(|media| media.stream_id() == screen)
                    });
                    let track = TrackIn {
                        mid: added.mid,
                        kind: added.kind,
                        screen,
                        simulcast: added.simulcast.is_some(),
                        last_keyframe_request: None,
                    };
                    self.tracks_in.push(track.clone());
                    propagate.push(Propagate::TrackOpen(track));
                }
                Event::MediaData(data) => {
                    if !data.contiguous {
                        self.request_keyframe(data.mid, data.rid, KeyframeRequestKind::Fir);
                    }
                    propagate.push(Propagate::Media(data));
                }
                Event::KeyframeRequest(request) => {
                    if let Some(track) = self
                        .tracks_out
                        .iter()
                        .find(|track| track.mid() == Some(request.mid))
                    {
                        propagate.push(Propagate::Keyframe {
                            origin: track.origin,
                            mid: track.origin_mid,
                            rid: track.current,
                            kind: request.kind,
                        });
                    }
                }
                Event::ChannelOpen(id, _) => self.channel = Some(id),
                Event::ChannelData(data) => {
                    if let Ok(wishes) = serde_json::from_slice::<Wishes>(&data.data) {
                        self.wants.extend(wishes.want);
                        self.choose_layers(propagate);
                    }
                }
                Event::EgressBitrateEstimate(estimate) => {
                    let estimate = match estimate {
                        str0m::bwe::BweKind::Twcc { estimate, .. }
                        | str0m::bwe::BweKind::Remb { estimate, .. } => Some(estimate),
                        _ => None,
                    };
                    if let Some(estimate) = estimate {
                        self.estimate_kbps = estimate.as_u64() / 1000;
                        self.choose_layers(propagate);
                    }
                }
                _ => {}
            }
        }
    }

    /// Asks this device for a keyframe of its track `mid` (layer `rid`), at most once a second for each track.
    pub fn request_keyframe(&mut self, mid: Mid, rid: Option<Rid>, kind: KeyframeRequestKind) {
        let Some(track) = self.tracks_in.iter_mut().find(|track| track.mid == mid) else {
            return;
        };
        if track
            .last_keyframe_request
            .is_some_and(|at| at.elapsed().as_millis() < 1000)
        {
            return;
        }
        track.last_keyframe_request = Some(Instant::now());
        if let Some(mut writer) = self.rtc.writer(mid) {
            let _ = writer.request_keyframe(rid, kind);
        }
    }

    /// Another device's track becomes one this device receives.
    pub fn open_track(&mut self, origin: Id, track: &TrackIn) {
        self.tracks_out.push(TrackOut {
            origin,
            origin_mid: track.mid,
            kind: track.kind,
            screen: track.screen,
            simulcast: track.simulcast,
            state: OutState::ToOpen,
            current: None,
            target: track.simulcast.then(|| Rid::from("l")),
            offset: 0,
            last_time: None,
        });
    }

    /// A device left: its tracks stop here.
    pub fn close_tracks_of(&mut self, origin: Id) {
        self.wants.remove(&origin);
        self.tracks_out.retain_mut(|track| {
            if track.origin != origin {
                return true;
            }
            match track.state {
                OutState::ToOpen => false,
                OutState::Open(mid) | OutState::Negotiating(mid) => {
                    track.state = OutState::ToStop(mid);
                    true
                }
                _ => true,
            }
        });
    }

    /// The layers of each camera from the wishes and the estimate. A new target asks its sender for a keyframe.
    fn choose_layers(&mut self, propagate: &mut Vec<Propagate>) {
        let audio = self
            .tracks_out
            .iter()
            .filter(|track| track.kind == MediaKind::Audio)
            .count() as u64;
        let screens = self
            .tracks_out
            .iter()
            .filter(|track| track.screen && track.kind == MediaKind::Video)
            .count() as u64;
        let budget = (self.estimate_kbps * 9 / 10).saturating_sub(audio * 40 + screens * 1500);
        let cameras: Vec<usize> = self
            .tracks_out
            .iter()
            .enumerate()
            .filter(|(_, track)| track.simulcast)
            .map(|(index, _)| index)
            .collect();
        let wants: Vec<Layer> = cameras
            .iter()
            .map(|index| {
                *self
                    .wants
                    .get(&self.tracks_out[*index].origin)
                    .unwrap_or(&Layer::Low)
            })
            .collect();
        let picked = layers::pick(&wants, budget, self.cap_kbps);
        for (index, layer) in cameras.into_iter().zip(picked) {
            let target = layer.rid().map(Rid::from);
            let track = &mut self.tracks_out[index];
            if track.target != target {
                track.target = target;
                if target.is_some() {
                    propagate.push(Propagate::Keyframe {
                        origin: track.origin,
                        mid: track.origin_mid,
                        rid: target,
                        kind: KeyframeRequestKind::Pli,
                    });
                }
            }
        }
    }

    /// Sends `origin`'s media to this device, if it receives that track (and, for a camera, that layer).
    pub fn forward(&mut self, origin: Id, data: &MediaData) {
        let Some(track) = self
            .tracks_out
            .iter_mut()
            .find(|track| track.origin == origin && track.origin_mid == data.mid)
        else {
            return;
        };
        let Some(mid) = track.mid() else { return };
        if !matches!(track.state, OutState::Open(_) | OutState::Negotiating(_)) {
            return;
        }
        let mut time = data.time;
        if track.simulcast {
            // A layer switch waits for a keyframe of the new layer; until then the old one goes on.
            if data.rid.is_some()
                && data.rid == track.target
                && track.current != track.target
                && data.is_keyframe()
            {
                if let Some(last) = track.last_time {
                    let next = last.numer() as i64 + 3000;
                    track.offset = next - data.time.numer() as i64;
                }
                track.current = track.target;
            }
            if track.current.is_none() || data.rid != track.current {
                return;
            }
            time = MediaTime::new(
                (data.time.numer() as i64 + track.offset).max(0) as u64,
                data.time.frequency(),
            );
            track.last_time = Some(time);
        }
        let Some(writer) = self.rtc.writer(mid) else {
            return;
        };
        let Some(pt) = writer.match_params(data.params) else {
            return;
        };
        let _ = writer.write(pt, data.network_time, time, data.data.clone());
    }
}
