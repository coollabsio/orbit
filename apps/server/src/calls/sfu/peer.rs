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

/// A device sends at most this many tracks of each kind: microphone and screen audio, camera and screen video.
const MAX_TRACKS_PER_KIND: usize = 2;
/// A camera layer with no packets for this long counts as gone: the receiver gets the best lower layer that comes.
const LAYER_GONE_AFTER: Duration = Duration::from_millis(1500);
/// A connection that never connects, or stays disconnected this long, closes.
const DEAD_AFTER: Duration = Duration::from_secs(30);
/// An offer of the SFU with no answer for this long: the device lost it for good, and the connection closes so that
/// the device makes a new one.
const ANSWER_WITHIN: Duration = Duration::from_secs(30);
/// How often the bitrate of the screen shares a device receives is measured.
const MEASURE_EVERY: Duration = Duration::from_secs(1);
/// The most a screen share may need.
const SCREEN_MAX_KBPS: u64 = 1500;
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
    /// The sender paused it (camera off, share ended): the slot stays, so turning it on again adds nothing to the offers.
    ToPause(Mid),
    NegotiatingPause(Mid),
    Paused(Mid),
    ToResume(Mid),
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
    /// When a packet of each layer (low, medium, high) last came.
    seen: [Option<Instant>; 3],
    /// Forwarded since the last measurement, and the bitrate it gave.
    bytes: usize,
    kbps: u64,
}

impl TrackOut {
    fn mid(&self) -> Option<Mid> {
        match self.state {
            OutState::ToOpen => None,
            OutState::Negotiating(mid)
            | OutState::Open(mid)
            | OutState::ToPause(mid)
            | OutState::NegotiatingPause(mid)
            | OutState::Paused(mid)
            | OutState::ToResume(mid)
            | OutState::ToStop(mid)
            | OutState::NegotiatingStop(mid) => Some(mid),
        }
    }
}

impl TrackOut {
    /// Not paused or stopped, nor on its way there.
    fn sends(&self) -> bool {
        matches!(
            self.state,
            OutState::ToOpen | OutState::Negotiating(_) | OutState::Open(_) | OutState::ToResume(_)
        )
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
    /// The client's name of this connection: a new one replaces it, and what belongs to another one is ignored.
    connection: Option<String>,
    /// The SFU's offer that waits for its answer, and since when.
    pending: Option<(SdpPendingOffer, Instant)>,
    /// The stream id of the device's screen share (its descriptions say which).
    screen_stream: Option<String>,
    /// The mids of the device's screen share (its descriptions say which).
    screen_mids: Vec<String>,
    pub tracks_in: Vec<TrackIn>,
    /// Tracks the device stopped sending; one may send again on the same transceiver.
    paused: Vec<TrackIn>,
    pub tracks_out: Vec<TrackOut>,
    /// The layer it wants of each other device's camera; Low until it says.
    wants: HashMap<Id, Layer>,
    estimate_kbps: u64,
    /// When the bitrates of the screen shares were last measured.
    measured: Instant,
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
    #[serde(default)]
    screens: Vec<String>,
    #[serde(default)]
    connection: Option<String>,
}

/// The connection an offer opens, when the client names it.
#[must_use]
pub(super) fn offered_connection(payload: &str) -> Option<String> {
    let description: Description = serde_json::from_str(payload).ok()?;
    (description.kind == "offer")
        .then_some(description.connection)
        .flatten()
}

#[derive(serde::Deserialize)]
struct Wishes {
    want: HashMap<Id, Layer>,
}

/// The camera layers' rids, lowest first.
const LAYERS: [&str; 3] = ["l", "m", "h"];

fn layer_index(rid: Rid) -> Option<usize> {
    LAYERS.iter().position(|layer| Rid::from(*layer) == rid)
}

/// The layer to forward for the wish `target`: it, or the best lower one that comes (a sender short of bandwidth
/// stops its top layers). When none comes, `target` (wait for it).
pub fn layer_goal(seen: &[Option<Instant>; 3], target: Rid, now: Instant) -> Rid {
    let wanted = layer_index(target).unwrap_or(0);
    (0..=wanted)
        .rev()
        .find(|index| seen[*index].is_some_and(|at| now.duration_since(at) < LAYER_GONE_AFTER))
        .map_or(target, |index| Rid::from(LAYERS[index]))
}

/// What a screen share needs of a connection, in kb/s: a quarter more than it sent in the last second (`now`), at once
/// when that is more than before, and half the way down when it is less.
#[must_use]
pub fn screen_need(before: u64, now: u64) -> u64 {
    let need = (now * 5 / 4).min(SCREEN_MAX_KBPS);
    if need >= before {
        need
    } else {
        (before + need) / 2
    }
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
    pub fn new(id: Id, rtc: Rtc, cap_kbps: u64, connection: Option<String>) -> Self {
        Self {
            id,
            rtc,
            connection,
            pending: None,
            screen_stream: None,
            screen_mids: Vec::new(),
            tracks_in: Vec::new(),
            paused: Vec::new(),
            tracks_out: Vec::new(),
            wants: HashMap::new(),
            estimate_kbps: 300,
            measured: Instant::now(),
            cap_kbps,
            keyframes_asked: HashMap::new(),
            created: Instant::now(),
            connected: false,
            lost_since: None,
        }
    }

    /// Whether an offer with this connection name is for another connection than this one.
    pub fn replaced_by(&self, connection: Option<&str>) -> bool {
        connection.is_some() && connection != self.connection.as_deref()
    }

    /// A connection that never connected, lost ICE, or did not answer an offer, for 30 seconds.
    pub fn dead(&self, now: Instant) -> bool {
        !self.rtc.is_alive()
            || (!self.connected && now.duration_since(self.created) > DEAD_AFTER)
            || self
                .lost_since
                .is_some_and(|since| now.duration_since(since) > DEAD_AFTER)
            || self
                .pending
                .as_ref()
                .is_some_and(|(_, since)| now.duration_since(*since) > ANSWER_WITHIN)
    }

    /// A description from the device. Returns the answer to send back, if it was an offer it takes.
    pub fn describe(&mut self, payload: &str) -> Option<String> {
        let description: Description = serde_json::from_str(payload).ok()?;
        // What the device's earlier connection still had on its way.
        if self.replaced_by(description.connection.as_deref()) {
            return None;
        }
        let taken = self.take(&description);
        if taken.is_none() {
            // The two sides no longer agree: the connection closes, and the device makes a new one.
            tracing::debug!(participant = %self.id, kind = description.kind, "SFU description not taken");
            self.rtc.disconnect();
        }
        taken.flatten()
    }

    /// `None` when the description could not be taken; otherwise the answer to send, if there is one.
    fn take(&mut self, description: &Description) -> Option<Option<String>> {
        match description.kind.as_str() {
            "offer" => {
                // Glare: the SFU is the impolite side and keeps its own offer; the device rolls back, answers it,
                // and offers again.
                if self.pending.is_some() {
                    return Some(None);
                }
                self.screen_stream.clone_from(&description.screen);
                self.screen_mids.clone_from(&description.screens);
                let offer = SdpOffer::from_sdp_string(&description.sdp).ok()?;
                let answer = self.rtc.sdp_api().accept_offer(offer).ok()?;
                Some(Some(self.payload("answer", &answer.to_sdp_string())))
            }
            "answer" => {
                // An answer sent twice: the first one counted.
                let Some((pending, _)) = self.pending.take() else {
                    return Some(None);
                };
                let answer = SdpAnswer::from_sdp_string(&description.sdp).ok()?;
                self.rtc.sdp_api().accept_answer(pending, answer).ok()?;
                for track in &mut self.tracks_out {
                    track.state = match track.state {
                        OutState::Negotiating(mid) => OutState::Open(mid),
                        OutState::NegotiatingPause(mid) => OutState::Paused(mid),
                        state => state,
                    };
                }
                self.tracks_out
                    .retain(|track| !matches!(track.state, OutState::NegotiatingStop(_)));
                Some(None)
            }
            _ => Some(None),
        }
    }

    fn payload(&self, kind: &str, sdp: &str) -> String {
        serde_json::json!({ "type": kind, "sdp": sdp, "connection": self.connection }).to_string()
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
                OutState::ToPause(mid) => {
                    change.set_direction(mid, str0m::media::Direction::Inactive);
                    track.state = OutState::NegotiatingPause(mid);
                }
                OutState::ToResume(mid) => {
                    change.set_direction(mid, str0m::media::Direction::SendOnly);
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
        self.pending = Some((pending, Instant::now()));
        Some(self.payload("offer", &offer.to_sdp_string()))
    }

    /// Tracks the device paused (camera off, share ended) or sends again on their transceivers. Read from the
    /// connection, not from `Event::MediaChanged`: str0m drops that event when a second description comes before it
    /// was polled (an answer and the next offer).
    fn follow_directions(&mut self, propagate: &mut Vec<Propagate>) {
        let receives = |rtc: &Rtc, mid: Mid| {
            rtc.media(mid)
                .is_some_and(|media| media.direction().is_receiving())
        };
        let mut index = 0;
        while let Some(track) = self.tracks_in.get(index) {
            if receives(&self.rtc, track.mid) {
                index += 1;
                continue;
            }
            let track = self.tracks_in.remove(index);
            propagate.push(Propagate::TrackClose(track.mid));
            self.paused.push(track);
        }
        let mut index = 0;
        while let Some(track) = self.paused.get(index) {
            if !receives(&self.rtc, track.mid) {
                index += 1;
                continue;
            }
            let track = self.paused.remove(index);
            self.track_in(track.mid, track.kind, track.simulcast, propagate);
        }
    }

    /// What the screen shares this device receives need: their bitrate of the last second, going down slowly. Cameras
    /// get the rest (a share that stands still needs little).
    fn measure(&mut self, now: Instant, propagate: &mut Vec<Propagate>) {
        let elapsed = now.duration_since(self.measured);
        if elapsed < MEASURE_EVERY {
            return;
        }
        self.measured = now;
        let mut screens = false;
        for track in &mut self.tracks_out {
            let kbps = track.bytes as u64 * 8 / (elapsed.as_millis() as u64).max(1);
            track.kbps = screen_need(track.kbps, kbps);
            track.bytes = 0;
            screens |= track.screen;
        }
        if screens {
            self.choose_layers(propagate);
        }
    }

    /// The next output of the connection: a packet to send or a time to wake. Events become `propagate` items.
    pub fn poll(&mut self, propagate: &mut Vec<Propagate>) -> Result<Output, str0m::RtcError> {
        self.follow_directions(propagate);
        self.measure(Instant::now(), propagate);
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
                    self.track_in(added.mid, added.kind, added.simulcast.is_some(), propagate);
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
                            rid: track.current.or(track.target),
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

    /// A track the device sends: the others get it, unless the device already sends as many of its kind.
    fn track_in(
        &mut self,
        mid: Mid,
        kind: MediaKind,
        simulcast: bool,
        propagate: &mut Vec<Propagate>,
    ) {
        let same_kind = self
            .tracks_in
            .iter()
            .filter(|track| track.kind == kind)
            .count();
        if same_kind >= MAX_TRACKS_PER_KIND || self.tracks_in.iter().any(|track| track.mid == mid) {
            return;
        }
        let screen = self
            .screen_mids
            .iter()
            .any(|screen| *screen == mid.to_string())
            || self.screen_stream.as_deref().is_some_and(|screen| {
                self.rtc
                    .media(mid)
                    .is_some_and(|media| media.stream_id() == screen)
            });
        let track = TrackIn {
            mid,
            kind,
            screen,
            simulcast,
        };
        self.tracks_in.push(track.clone());
        propagate.push(Propagate::TrackOpen(track));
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
        // The sender turned it on again: its slot is still here.
        let resumed = self
            .tracks_out
            .iter_mut()
            .filter(|out| out.origin == origin && out.origin_mid == track.mid)
            .find_map(|out| {
                out.state = match out.state {
                    OutState::ToPause(mid) => OutState::Open(mid),
                    OutState::NegotiatingPause(mid) | OutState::Paused(mid) => {
                        OutState::ToResume(mid)
                    }
                    _ => return None,
                };
                out.current = None;
                out.target = first;
                out.seen = [None; 3];
                Some(())
            });
        if resumed.is_none() {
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
                seen: [None; 3],
                bytes: 0,
                kbps: 0,
            });
        }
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

    /// `origin` stopped sending its track `mid` (it pauses here), or left (`mid` is none: its tracks stop here).
    pub fn close_tracks_of(&mut self, origin: Id, mid: Option<Mid>) {
        if mid.is_none() {
            self.wants.remove(&origin);
        }
        self.tracks_out.retain_mut(|track| {
            if track.origin != origin || mid.is_some_and(|mid| mid != track.origin_mid) {
                return true;
            }
            let Some(slot) = track.mid() else {
                // Never offered.
                return false;
            };
            if mid.is_none() {
                if !matches!(track.state, OutState::NegotiatingStop(_)) {
                    track.state = OutState::ToStop(slot);
                }
            } else {
                track.state = match track.state {
                    OutState::Open(_) | OutState::Negotiating(_) => OutState::ToPause(slot),
                    // Not resumed yet: still paused, or on its way there.
                    OutState::ToResume(_) => OutState::ToPause(slot),
                    state => state,
                };
            }
            true
        });
    }

    /// The layers of each camera from the wishes and the estimate. A new target asks its sender for a keyframe; the
    /// estimator is told what to look for (the layers wished), so it probes up to them.
    fn choose_layers(&mut self, propagate: &mut Vec<Propagate>) {
        let audio = self
            .tracks_out
            .iter()
            .filter(|track| track.kind == MediaKind::Audio && track.sends())
            .count() as u64;
        let screens: Vec<u64> = self
            .tracks_out
            .iter()
            .filter(|track| track.screen && track.kind == MediaKind::Video && track.sends())
            .map(|track| track.kbps)
            .collect();
        let fixed = audio * 40 + screens.iter().sum::<u64>();
        // The estimator looks for room up to what the shares may need.
        let most = audio * 40 + screens.len() as u64 * SCREEN_MAX_KBPS;
        let budget = (self.estimate_kbps * 9 / 10).saturating_sub(fixed);
        let cameras: Vec<usize> = self
            .tracks_out
            .iter()
            .enumerate()
            .filter(|(_, track)| track.simulcast && track.sends())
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
            Bitrate::kbps((wanted + most).max(300)),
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
            let target = track.target?;
            let now = Instant::now();
            if let Some(index) = data.rid.and_then(layer_index) {
                track.seen[index] = Some(now);
            }
            let goal = Some(layer_goal(&track.seen, target, now));
            // A layer switch waits for a keyframe of the new layer; until then the old one goes on.
            if data.rid == goal && track.current != goal {
                if !data.is_keyframe() {
                    return Some((track.origin_mid, goal));
                }
                if let Some(last) = track.last_time {
                    let next = last.numer() as i64 + 3000;
                    track.offset = next - data.time.numer() as i64;
                }
                track.current = goal;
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
        if track.screen {
            track.bytes += data.data.len();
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
