//! Which simulcast layer of each camera a receiver gets.

use serde::Deserialize;

/// A camera layer, as the client names its simulcast encodings (`rid`).
#[derive(Clone, Copy, Debug, Deserialize, Eq, Hash, Ord, PartialEq, PartialOrd)]
#[serde(rename_all = "lowercase")]
pub enum Layer {
    Off,
    #[serde(rename = "l")]
    Low,
    #[serde(rename = "m")]
    Medium,
    #[serde(rename = "h")]
    High,
}

impl Layer {
    /// The `rid` of the layer's encoding.
    #[must_use]
    pub const fn rid(self) -> Option<&'static str> {
        match self {
            Self::Off => None,
            Self::Low => Some("l"),
            Self::Medium => Some("m"),
            Self::High => Some("h"),
        }
    }

    const fn lower(self) -> Self {
        match self {
            Self::High => Self::Medium,
            Self::Medium => Self::Low,
            Self::Low | Self::Off => Self::Off,
        }
    }

    /// The most this layer sends, in kb/s, for a camera capped at `cap_kbps` (the client's `sendEncodings`).
    #[must_use]
    pub fn kbps(self, cap_kbps: u64) -> u64 {
        match self {
            Self::Off => 0,
            Self::Low => LOW_KBPS,
            Self::Medium => (cap_kbps / 3).max(MEDIUM_MIN_KBPS),
            Self::High => cap_kbps,
        }
    }
}

pub const LOW_KBPS: u64 = 150;
pub const MEDIUM_MIN_KBPS: u64 = 300;

/// The layers a receiver gets for the cameras it wants (`wants`, in order), within `budget_kbps`. Each starts at
/// what it wants; while the total is over the budget, the most expensive one goes down a layer. Low layers turn off
/// last, so a slow receiver keeps seeing faces before it loses any.
#[must_use]
pub fn pick(wants: &[Layer], budget_kbps: u64, cap_kbps: u64) -> Vec<Layer> {
    let mut picked = wants.to_vec();
    let total = |picked: &[Layer]| picked.iter().map(|layer| layer.kbps(cap_kbps)).sum::<u64>();
    while total(&picked) > budget_kbps {
        // The most expensive above Low first; then the Low layers, from the last.
        let index = picked
            .iter()
            .enumerate()
            .filter(|(_, layer)| **layer > Layer::Low)
            .max_by_key(|(index, layer)| (layer.kbps(cap_kbps), std::cmp::Reverse(*index)))
            .map(|(index, _)| index)
            .or_else(|| picked.iter().rposition(|layer| *layer == Layer::Low));
        let Some(index) = index else { break };
        picked[index] = picked[index].lower();
    }
    picked
}
