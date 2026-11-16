//! One device's connection to the SFU: the tracks it sends, the tracks of the others it receives, its layer wishes
//! and its bandwidth estimate.

use std::collections::HashMap;
use std::time::{Duration, Instant};

use orbit_platform::Id;
use str0m::bwe::Bitrate;
use str0m::change::{SdpAnswer, SdpOffer, SdpPendingOffer};
use str0m::media::{KeyframeRequestKind, MediaData, MediaKind, MediaTime, Mid, Rid};
use str0m::{Event, IceConnectionState, Output, Rtc};

use super::layers::{self, Layer};

/// A device's tracks are at most this many (microphone, camera, screen video and audio, with room to spare).
const MAX_TRACKS_IN: usize = 8;
/// A connection that never connects, or stays disconnected this long, closes.
const DEAD_AFTER: Duration = Duration::from_secs(30);
/// At most one keyframe request a second for each layer of a track.
const KEYFRAME_EVERY: Duration = Duration::from_secs(1);

/// A track a device sends.
#[derive(Clone, Debug)]
pub(super) struct TrackIn {
    pub mid: Mid,
    pub kind: MediaKind,
    pub screen: bool,
    pub simulcast: bool,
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
    /// The layer forwarded now, and the one wanted next (switched on its next keyframe; `None` is off).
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

/// What a peer asks the room to do.
pub(super) enum Propagate {
    TrackOpen(TrackIn),
    /// The device stopped sending this track.
    TrackClose(Mid),
    Media(MediaData),
    /// Ask the sender `origin` for a keyframe of its track `mid`, layer `rid`.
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
    pub tracks_in: Vec<TrackIn>,
    pub tracks_out: Vec<TrackOut>,
    /// The layer it wants of each other device's camera; Low until it says.
    wants: HashMap<Id, Layer>,
    estimate_kbps: u64,
    cap_kbps: u64,
    /// Keyframe requests to this device, per track and layer.
    keyframes_asked: HashMap<(Mid, Option<Rid>), Instant>,
    created: Instant,
    connected: bool,
    /// Since when ICE is disconnected.
    lost_since: Option<Instant>,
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

/// The stream a receiver sees another device's track in: the device's id, with `.screen` for its screen share. (A
/// `:` would not survive: SDP stream ids are tokens.)
#[must_use]
pub fn stream_id(origin: Id, screen: bool) -> String {
    if screen {
        format!("{origin}.screen")
    } else {
        origin.to_string()
    }
}

impl Peer {
    pub fn new(id: Id, rtc: Rtc, cap_kbps: u64) -> Self {
        Self {
            id,
            rtc,
            pending: None,
            screen_stream: None,
            tracks_in: Vec::new(),
            tracks_out: Vec::new(),
            wants: HashMap::new(),
            estimate_kbps: 300,
            cap_kbps,
            keyframes_asked: HashMap::new(),
            created: Instant::now(),
            connected: false,
            lost_since: None,
        }
    }

    /// A connection that never connected, or lost ICE, for 30 seconds.
    pub fn dead(&self, now: Instant) -> bool {
        !self.rtc.is_alive()
            || (!self.connected && now.duration_since(self.created) > DEAD_AFTER)
            || self
                .lost_since
                .is_some_and(|since| now.duration_since(since) > DEAD_AFTER)
    }

    /// A description from the device. Returns the answer to send back, if it was an offer it takes.
    pub fn describe(&mut self, payload: &str) -> Option<String> {
        let description: Description = serde_json::from_str(payload).ok()?;
        match description.kind.as_str() {
            "offer" => {
                // Glare: the SFU is the impolite side and keeps its own offer; the device rolls back, answers it,
                // and offers again.
                if self.pending.is_some() {
                    return None;
                }
                self.screen_stream = description.screen;
                let offer = SdpOffer::from_sdp_string(&description.sdp).ok()?;
                let answer = self.rtc.sdp_api().accept_offer(offer).ok()?;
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
                    let stream = stream_id(track.origin, track.screen);
                    let mid = change.add_media(
                        track.kind,
                        str0m::media::Direction::SendOnly,
                        Some(stream),
                        None,
                        None,
                    );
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

    /// The next output of the connection: a packet to send or a time to wake. Events become `propagate` items.
    pub fn poll(&mut self, propagate: &mut Vec<Propagate>) -> Result<Output, str0m::RtcError> {
        loop {
            let output = self.rtc.poll_output()?;
            let Output::Event(event) = output else {
                return Ok(output);
            };
            match event {
                Event::Connected => self.connected = true,
                Event::IceConnectionStateChange(state) => {
                    self.lost_since =
                        (state == IceConnectionState::Disconnected).then(Instant::now);
                }
                Event::MediaAdded(added) if added.direction.is_receiving() => {
                    if self.tracks_in.len() >= MAX_TRACKS_IN {
                        continue;
                    }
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
                    };
                    self.tracks_in.push(track.clone());
                    propagate.push(Propagate::TrackOpen(track));
                }
                Event::MediaChanged(changed) if !changed.direction.is_receiving() => {
                    // The device stopped sending this track (camera off, share ended): the others stop it too.
                    let before = self.tracks_in.len();
                    self.tracks_in.retain(|track| track.mid != changed.mid);
                    if self.tracks_in.len() != before {
                        propagate.push(Propagate::TrackClose(changed.mid));
                    }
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
                            rid: track.target.or(track.current),
                            kind: request.kind,
                        });
                    }
                }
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

    /// Asks this device for a keyframe of its track `mid` (layer `rid`), at most once a second for each layer.
    pub fn request_keyframe(&mut self, mid: Mid, rid: Option<Rid>, kind: KeyframeRequestKind) {
        if !self.tracks_in.iter().any(|track| track.mid == mid) {
            return;
        }
        let now = Instant::now();
        if self
            .keyframes_asked
            .get(&(mid, rid))
            .is_some_and(|at| now.duration_since(*at) < KEYFRAME_EVERY)
        {
            return;
        }
        if let Some(mut writer) = self.rtc.writer(mid)
            && writer.request_keyframe(rid, kind).is_ok()
        {
            self.keyframes_asked.insert((mid, rid), now);
        }
    }

    /// Another device's track becomes one this device receives; a video asks its sender for a keyframe.
    pub fn open_track(&mut self, origin: Id, track: &TrackIn, propagate: &mut Vec<Propagate>) {
        let first = track.simulcast.then(|| Rid::from("l"));
        self.tracks_out.push(TrackOut {
            origin,
            origin_mid: track.mid,
            kind: track.kind,
            screen: track.screen,
            simulcast: track.simulcast,
            state: OutState::ToOpen,
            current: None,
            target: first,
            offset: 0,
            last_time: None,
        });
        if track.kind == MediaKind::Video {
            propagate.push(Propagate::Keyframe {
                origin,
                mid: track.mid,
                rid: first,
                kind: KeyframeRequestKind::Pli,
            });
        }
        self.choose_layers(propagate);
    }

    /// `origin` stopped sending its track `mid` (or left, when `mid` is none): those tracks stop here.
    pub fn close_tracks_of(&mut self, origin: Id, mid: Option<Mid>) {
        if mid.is_none() {
            self.wants.remove(&origin);
        }
        self.tracks_out.retain_mut(|track| {
            if track.origin != origin || mid.is_some_and(|mid| mid != track.origin_mid) {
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

    /// The layers of each camera from the wishes and the estimate. A new target asks its sender for a keyframe; the
    /// estimator is told what to look for (the layers wished), so it probes up to them.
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
        let fixed = audio * 40 + screens * 1500;
        let budget = (self.estimate_kbps * 9 / 10).saturating_sub(fixed);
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
        let wanted: u64 = wants.iter().map(|layer| layer.kbps(self.cap_kbps)).sum();
        let sent: u64 = picked.iter().map(|layer| layer.kbps(self.cap_kbps)).sum();
        self.rtc.bwe().set_bitrate(
            Bitrate::kbps((sent + fixed).max(100)),
            Bitrate::kbps((wanted + fixed).max(300)),
        );
        for (index, layer) in cameras.into_iter().zip(picked) {
            let target = layer.rid().map(Rid::from);
            let track = &mut self.tracks_out[index];
            if track.target == target {
                continue;
            }
            track.target = target;
            if target.is_none() {
                // Off: nothing more is forwarded.
                track.current = None;
            } else {
                propagate.push(Propagate::Keyframe {
                    origin: track.origin,
                    mid: track.origin_mid,
                    rid: target,
                    kind: KeyframeRequestKind::Pli,
                });
            }
        }
    }

    /// Sends `origin`'s media to this device, if it receives that track (and, for a camera, that layer). Returns a
    /// keyframe to ask the sender for, while a wanted layer waits for one.
    pub fn forward(&mut self, origin: Id, data: &MediaData) -> Option<(Mid, Option<Rid>)> {
        let track = self
            .tracks_out
            .iter_mut()
            .find(|track| track.origin == origin && track.origin_mid == data.mid)?;
        let mid = track.mid()?;
        if !matches!(track.state, OutState::Open(_) | OutState::Negotiating(_)) {
            return None;
        }
        let mut time = data.time;
        if track.simulcast {
            track.target?;
            // A layer switch waits for a keyframe of the new layer; until then the old one goes on.
            if data.rid == track.target && track.current != track.target {
                if !data.is_keyframe() {
                    return track
                        .current
                        .is_none()
                        .then_some((track.origin_mid, track.target));
                }
                if let Some(last) = track.last_time {
                    let next = last.numer() as i64 + 3000;
                    track.offset = next - data.time.numer() as i64;
                }
                track.current = track.target;
            }
            if track.current.is_none() || data.rid != track.current {
                return None;
            }
            time = MediaTime::new(
                (data.time.numer() as i64 + track.offset).max(0) as u64,
                data.time.frequency(),
            );
            track.last_time = Some(time);
        }
        let writer = self.rtc.writer(mid)?;
        let pt = writer.match_params(data.params)?;
        let mut writer = writer;
        // Phones turn their cameras with this header; speaking rings read the audio level.
        if let Some(orientation) = data.ext_vals.video_orientation {
            writer = writer.video_orientation(orientation);
        }
        if let Some(level) = data.ext_vals.audio_level {
            writer = writer.audio_level(level, data.ext_vals.voice_activity.unwrap_or(false));
        }
        let _ = writer.write(pt, data.network_time, time, data.data.clone());
        None
    }
}
