//! Voice and video calls (docs: `docs/operations.md`, Calls). The database holds the state of every call, so any
//! server of a cluster can answer; the devices send their media to each other (peer to peer), through TURN when
//! a direct path fails.

pub mod settings;

use orbit_platform::Id;
use serde::Serialize;
use utoipa::ToSchema;

use self::settings::CallSettings;

/// One entry of `RTCConfiguration.iceServers`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub struct IceServerView {
    pub urls: Vec<String>,
    #[schema(required = true)]
    pub username: Option<String>,
    #[schema(required = true)]
    pub credential: Option<String>,
}

/// The limits a device keeps to in a call.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, ToSchema)]
pub struct CallLimitsView {
    /// Devices in a peer-to-peer call.
    pub p2p_limit: u8,
    pub camera_max_kbps: u32,
    pub screen_max_height: u32,
    pub screen_max_fps: u32,
}

impl CallLimitsView {
    #[must_use]
    pub fn of(settings: &CallSettings) -> Self {
        Self {
            p2p_limit: settings.p2p_limit,
            camera_max_kbps: settings.camera_max_kbps,
            screen_max_height: settings.screen_max_height,
            screen_max_fps: settings.screen_max_fps,
        }
    }
}

/// The STUN and TURN servers for `user_id`'s devices.
#[must_use]
pub fn ice_servers(
    _settings: &CallSettings,
    _app_key: Option<&[u8; 32]>,
    _user_id: Id,
) -> Vec<IceServerView> {
    Vec::new()
}
