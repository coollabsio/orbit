//! The call settings of the instance: saved in Admin → Calls (`instance_settings.calls_*`), and replaced by
//! `ORBIT_CALLS_*` variables when they are set. The public IP and the ports only come from the environment, because
//! Docker and the firewall must match them.

use std::net::IpAddr;
use std::ops::RangeInclusive;

pub use orbit_platform::{CallRoute, TurnMode};
use orbit_platform::{Database, Id, Row, TimestampMillis, valid_ice_url};
use thiserror::Error;

use crate::audit::{self, AuditOutcome};
use crate::repositories::environment_settings::EnvironmentSettings;
use crate::secret_box::encrypt_secret;

pub const DEFAULT_TURN_PORT: u16 = 3478;
pub const DEFAULT_SFU_PORT: u16 = 3479;
pub const DEFAULT_RELAY_PORTS: RangeInclusive<u16> = 49160..=49359;
/// The screen heights Admin offers for a screen share.
pub const SCREEN_HEIGHTS: [u32; 4] = [720, 1080, 1440, 2160];

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct CallSettings {
    pub enabled: bool,
    /// Devices in a peer-to-peer call; a larger call moves to the SFU.
    pub p2p_limit: u8,
    pub route: CallRoute,
    /// Devices in a call through the SFU.
    pub max_people: u8,
    /// The UDP port of the SFU (only from `ORBIT_CALLS_SFU_PORT`).
    pub sfu_port: u16,
    /// `ORBIT_CALLS_SFU=false` runs no SFU: calls stay peer to peer.
    pub sfu_enabled: bool,
    pub turn_mode: TurnMode,
    pub turn_urls: Vec<String>,
    /// The external TURN server's shared secret, encrypted under the app key.
    pub turn_secret: Option<Vec<u8>>,
    pub camera_max_kbps: u32,
    pub screen_max_height: u32,
    pub screen_max_fps: u32,
    /// From `ORBIT_CALLS_PUBLIC_IP`; the TURN server finds one itself when it is not set.
    pub public_ip: Option<IpAddr>,
    pub turn_port: u16,
    pub relay_ports: RangeInclusive<u16>,
    pub allow_private: bool,
    /// The fields that a variable sets, which Admin cannot change.
    pub locked: Vec<&'static str>,
}

/// A change in Admin → Calls; `None` keeps the value.
#[derive(Clone, Debug, Default)]
pub struct CallSettingsInput {
    pub enabled: Option<bool>,
    pub p2p_limit: Option<u8>,
    pub route: Option<CallRoute>,
    pub max_people: Option<u8>,
    pub turn_mode: Option<TurnMode>,
    pub turn_urls: Option<Vec<String>>,
    /// The plain secret; encrypted before it is saved.
    pub turn_secret: Option<String>,
    pub camera_max_kbps: Option<u32>,
    pub screen_max_height: Option<u32>,
    pub screen_max_fps: Option<u32>,
}

#[derive(Debug, Error)]
pub enum CallSettingsError {
    #[error("{0}")]
    Invalid(&'static str),
    /// The field's `ORBIT_CALLS_*` variable is set.
    #[error("{0} is set by the environment")]
    Locked(&'static str),
    #[error("call settings are unavailable")]
    Unavailable(#[from] sqlx::Error),
}

pub async fn load(database: &Database) -> Result<CallSettings, sqlx::Error> {
    let row = sqlx::query(
        "SELECT calls_enabled, calls_p2p_limit, calls_route, calls_max_people, calls_turn_mode, calls_turn_urls, calls_turn_secret, \
         calls_camera_max_kbps, calls_screen_max_height, calls_screen_max_fps FROM instance_settings WHERE id = 1",
    )
    .fetch_one(database.pool())
    .await?;
    let environment = EnvironmentSettings::of(database);
    let calls = &environment.calls;
    let mut locked = Vec::new();
    let mut lock = |set: bool, name: &'static str| {
        if set {
            locked.push(name);
        }
    };
    lock(calls.enabled.is_some(), "enabled");
    lock(calls.p2p_limit.is_some(), "p2p_limit");
    lock(calls.route.is_some(), "route");
    lock(calls.max_people.is_some(), "max_people");
    lock(calls.turn_mode.is_some(), "turn_mode");
    lock(calls.turn_urls.is_some(), "turn_urls");
    lock(environment.calls_turn_secret.is_some(), "turn_secret");
    let number =
        |column: &str, default: u32| u32::try_from(row.get::<i64, _>(column)).unwrap_or(default);
    Ok(CallSettings {
        enabled: calls
            .enabled
            .unwrap_or(row.get::<i64, _>("calls_enabled") == 1),
        p2p_limit: calls.p2p_limit.unwrap_or_else(|| {
            u8::try_from(row.get::<i64, _>("calls_p2p_limit"))
                .ok()
                .filter(|limit| (2..=6).contains(limit))
                .unwrap_or(4)
        }),
        route: calls.route.unwrap_or_else(|| {
            CallRoute::parse(&row.get::<String, _>("calls_route")).unwrap_or(CallRoute::P2p)
        }),
        max_people: calls.max_people.unwrap_or_else(|| {
            u8::try_from(row.get::<i64, _>("calls_max_people"))
                .ok()
                .filter(|limit| (2..=100).contains(limit))
                .unwrap_or(25)
        }),
        sfu_port: calls.sfu_port.unwrap_or(DEFAULT_SFU_PORT),
        sfu_enabled: calls.sfu.unwrap_or(true),
        turn_mode: calls.turn_mode.unwrap_or_else(|| {
            TurnMode::parse(&row.get::<String, _>("calls_turn_mode")).unwrap_or(TurnMode::Builtin)
        }),
        turn_urls: calls.turn_urls.clone().unwrap_or_else(|| {
            row.get::<Option<String>, _>("calls_turn_urls")
                .map(|urls| split_urls(&urls))
                .unwrap_or_default()
        }),
        turn_secret: environment
            .calls_turn_secret
            .clone()
            .or_else(|| row.get::<Option<Vec<u8>>, _>("calls_turn_secret")),
        camera_max_kbps: number("calls_camera_max_kbps", 2500),
        screen_max_height: number("calls_screen_max_height", 1440),
        screen_max_fps: number("calls_screen_max_fps", 30),
        public_ip: calls.public_ip,
        turn_port: calls.turn_port.unwrap_or(DEFAULT_TURN_PORT),
        relay_ports: calls
            .relay_ports
            .map_or(DEFAULT_RELAY_PORTS, |(first, last)| first..=last),
        allow_private: calls.allow_private.unwrap_or(false),
        locked,
    })
}

/// Saves a change from Admin → Calls, with an audit row.
pub async fn save(
    database: &Database,
    app_key: &[u8; 32],
    actor_id: Id,
    input: CallSettingsInput,
    request_id: &str,
    now: TimestampMillis,
) -> Result<(), CallSettingsError> {
    let current = load(database).await?;
    for (set, name) in [
        (input.enabled.is_some(), "enabled"),
        (input.p2p_limit.is_some(), "p2p_limit"),
        (input.route.is_some(), "route"),
        (input.max_people.is_some(), "max_people"),
        (input.turn_mode.is_some(), "turn_mode"),
        (input.turn_urls.is_some(), "turn_urls"),
        (input.turn_secret.is_some(), "turn_secret"),
    ] {
        if set && current.locked.contains(&name) {
            return Err(CallSettingsError::Locked(name));
        }
    }
    if input
        .p2p_limit
        .is_some_and(|limit| !(2..=6).contains(&limit))
    {
        return Err(CallSettingsError::Invalid(
            "the peer-to-peer limit must be 2 to 6",
        ));
    }
    if input
        .max_people
        .is_some_and(|limit| !(2..=100).contains(&limit))
    {
        return Err(CallSettingsError::Invalid(
            "the most people in a call must be 2 to 100",
        ));
    }
    if input
        .camera_max_kbps
        .is_some_and(|kbps| !(300..=8000).contains(&kbps))
    {
        return Err(CallSettingsError::Invalid(
            "the camera bitrate must be 300 to 8000 kb/s",
        ));
    }
    if input
        .screen_max_height
        .is_some_and(|height| !SCREEN_HEIGHTS.contains(&height))
    {
        return Err(CallSettingsError::Invalid(
            "the screen height must be 720, 1080, 1440 or 2160",
        ));
    }
    if input
        .screen_max_fps
        .is_some_and(|fps| !(5..=60).contains(&fps))
    {
        return Err(CallSettingsError::Invalid(
            "the screen frame rate must be 5 to 60",
        ));
    }
    let urls = input
        .turn_urls
        .as_ref()
        .map(|urls| {
            let urls: Vec<String> = urls
                .iter()
                .map(|url| url.trim().to_owned())
                .filter(|url| !url.is_empty())
                .collect();
            if urls.iter().all(|url| valid_ice_url(url)) {
                Ok(urls)
            } else {
                Err(CallSettingsError::Invalid(
                    "each TURN URL must start with turn:, turns: or stun:",
                ))
            }
        })
        .transpose()?;
    let secret = input
        .turn_secret
        .as_deref()
        .map(str::trim)
        .filter(|secret| !secret.is_empty())
        .map(|secret| {
            encrypt_secret(app_key, secret)
                .map_err(|()| CallSettingsError::Invalid("the TURN secret could not be encrypted"))
        })
        .transpose()?;
    let mode = input.turn_mode.unwrap_or(current.turn_mode);
    if mode == TurnMode::External {
        let has_urls = urls.as_ref().unwrap_or(&current.turn_urls);
        if has_urls.is_empty() || (secret.is_none() && current.turn_secret.is_none()) {
            return Err(CallSettingsError::Invalid(
                "an external TURN server needs its URLs and its shared secret",
            ));
        }
    }
    let mut transaction = database.immediate_transaction().await?;
    sqlx::query(
        "UPDATE instance_settings SET calls_enabled = COALESCE($1, calls_enabled), \
         calls_p2p_limit = COALESCE($2, calls_p2p_limit), calls_route = COALESCE($10, calls_route), \
         calls_max_people = COALESCE($11, calls_max_people), calls_turn_mode = COALESCE($3, calls_turn_mode), \
         calls_turn_urls = COALESCE($4, calls_turn_urls), calls_turn_secret = COALESCE($5, calls_turn_secret), \
         calls_camera_max_kbps = COALESCE($6, calls_camera_max_kbps), \
         calls_screen_max_height = COALESCE($7, calls_screen_max_height), \
         calls_screen_max_fps = COALESCE($8, calls_screen_max_fps), updated_at = $9 WHERE id = 1",
    )
    .bind(input.enabled.map(i64::from))
    .bind(input.p2p_limit.map(i64::from))
    .bind(input.turn_mode.map(TurnMode::as_str))
    .bind(urls.as_ref().map(|urls| urls.join(",")))
    .bind(secret)
    .bind(input.camera_max_kbps.map(i64::from))
    .bind(input.screen_max_height.map(i64::from))
    .bind(input.screen_max_fps.map(i64::from))
    .bind(now.as_millis())
    .bind(input.route.map(CallRoute::as_str))
    .bind(input.max_people.map(i64::from))
    .execute(&mut *transaction)
    .await?;
    audit::record_global(
        &mut transaction,
        Some(actor_id),
        "instance.calls_updated",
        AuditOutcome::Success,
        "installation",
        None,
        request_id,
        serde_json::json!({
            "enabled": input.enabled,
            "p2p_limit": input.p2p_limit,
            "route": input.route.map(CallRoute::as_str),
            "max_people": input.max_people,
            "turn_mode": input.turn_mode.map(TurnMode::as_str),
            "turn_urls": urls,
            "turn_secret_changed": input.turn_secret.is_some(),
            "camera_max_kbps": input.camera_max_kbps,
            "screen_max_height": input.screen_max_height,
            "screen_max_fps": input.screen_max_fps,
        }),
        now,
    )
    .await?;
    transaction.commit().await?;
    Ok(())
}

fn split_urls(urls: &str) -> Vec<String> {
    urls.split(',')
        .map(|url| url.trim().to_owned())
        .filter(|url| !url.is_empty())
        .collect()
}
