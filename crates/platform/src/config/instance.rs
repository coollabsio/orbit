//! Instance settings from the environment: the mail server, the S3 bucket, the sign-in providers, open registration
//! automatic backups and calls. Without these variables, the root user saves them in Admin. A set variable replaces the
//! saved value, and Admin shows it read-only.

use std::collections::BTreeMap;
use std::net::IpAddr;
use std::path::Path;

use serde::{Deserialize, Serialize};
use utoipa::ToSchema;

use super::{ConfigError, Secret, read_secret_file};
use crate::S3Config;

const OPEN_REGISTRATION: &str = "ORBIT_OPEN_REGISTRATION";
const AUTOMATIC_BACKUPS: &str = "ORBIT_AUTOMATIC_BACKUPS";
const SMTP_HOST: &str = "ORBIT_SMTP_HOST";
const SMTP_PORT: &str = "ORBIT_SMTP_PORT";
const SMTP_SECURITY: &str = "ORBIT_SMTP_SECURITY";
const SMTP_USERNAME: &str = "ORBIT_SMTP_USERNAME";
const SMTP_PASSWORD: &str = "ORBIT_SMTP_PASSWORD";
const SMTP_FROM: &str = "ORBIT_SMTP_FROM";
const SMTP_FROM_NAME: &str = "ORBIT_SMTP_FROM_NAME";
const S3_ENDPOINT: &str = "ORBIT_S3_ENDPOINT";
const S3_REGION: &str = "ORBIT_S3_REGION";
const S3_BUCKET: &str = "ORBIT_S3_BUCKET";
const S3_PREFIX: &str = "ORBIT_S3_PREFIX";
const S3_ACCESS_KEY_ID: &str = "ORBIT_S3_ACCESS_KEY_ID";
const S3_SECRET_ACCESS_KEY: &str = "ORBIT_S3_SECRET_ACCESS_KEY";
const S3_PATH_STYLE: &str = "ORBIT_S3_PATH_STYLE";
const S3_ATTACHMENTS: &str = "ORBIT_S3_ATTACHMENTS";
const S3_BACKUPS: &str = "ORBIT_S3_BACKUPS";
const S3_KEEP_DELETED_DAYS: &str = "ORBIT_S3_KEEP_DELETED_DAYS";
const IMAGE_PROXY_FETCHES: &str = "ORBIT_IMAGE_PROXY_FETCHES";
const GOOGLE_CLIENT_ID: &str = "ORBIT_GOOGLE_CLIENT_ID";
const GOOGLE_CLIENT_SECRET: &str = "ORBIT_GOOGLE_CLIENT_SECRET";
const GITHUB_CLIENT_ID: &str = "ORBIT_GITHUB_CLIENT_ID";
const GITHUB_CLIENT_SECRET: &str = "ORBIT_GITHUB_CLIENT_SECRET";
const OIDC_ISSUER: &str = "ORBIT_OIDC_ISSUER";
const OIDC_CLIENT_ID: &str = "ORBIT_OIDC_CLIENT_ID";
const OIDC_CLIENT_SECRET: &str = "ORBIT_OIDC_CLIENT_SECRET";
const OIDC_DISPLAY_NAME: &str = "ORBIT_OIDC_DISPLAY_NAME";
const CALLS_ENABLED: &str = "ORBIT_CALLS_ENABLED";
const CALLS_P2P_LIMIT: &str = "ORBIT_CALLS_P2P_LIMIT";
const CALLS_TURN: &str = "ORBIT_CALLS_TURN";
const CALLS_TURN_URLS: &str = "ORBIT_CALLS_TURN_URLS";
const CALLS_TURN_SECRET: &str = "ORBIT_CALLS_TURN_SECRET";
const CALLS_PUBLIC_IP: &str = "ORBIT_CALLS_PUBLIC_IP";
const CALLS_TURN_PORT: &str = "ORBIT_CALLS_TURN_PORT";
const CALLS_TURN_RELAY_PORTS: &str = "ORBIT_CALLS_TURN_RELAY_PORTS";
const CALLS_TURN_ALLOW_PRIVATE: &str = "ORBIT_CALLS_TURN_ALLOW_PRIVATE";
const CALLS_ROUTE: &str = "ORBIT_CALLS_ROUTE";
const CALLS_MAX_PEOPLE: &str = "ORBIT_CALLS_MAX_PEOPLE";
const CALLS_SFU_PORT: &str = "ORBIT_CALLS_SFU_PORT";
const CALLS_SFU: &str = "ORBIT_CALLS_SFU";
const OIDC_PROVISION: &str = "ORBIT_OIDC_PROVISION";
const FRAME_ORIGINS: &str = "ORBIT_FRAME_ORIGINS";

const SECRETS: [&str; 6] = [
    SMTP_PASSWORD,
    CALLS_TURN_SECRET,
    S3_SECRET_ACCESS_KEY,
    GOOGLE_CLIENT_SECRET,
    GITHUB_CLIENT_SECRET,
    OIDC_CLIENT_SECRET,
];
const SMTP_KEYS: [&str; 7] = [
    SMTP_HOST,
    SMTP_PORT,
    SMTP_SECURITY,
    SMTP_USERNAME,
    SMTP_PASSWORD,
    SMTP_FROM,
    SMTP_FROM_NAME,
];
const S3_KEYS: [&str; 7] = [
    S3_ENDPOINT,
    S3_REGION,
    S3_BUCKET,
    S3_PREFIX,
    S3_ACCESS_KEY_ID,
    S3_SECRET_ACCESS_KEY,
    S3_PATH_STYLE,
];
const OTHER_KEYS: [&str; 29] = [
    CALLS_ENABLED,
    CALLS_SFU,
    CALLS_ROUTE,
    CALLS_MAX_PEOPLE,
    CALLS_SFU_PORT,
    CALLS_P2P_LIMIT,
    CALLS_TURN,
    CALLS_TURN_URLS,
    CALLS_TURN_SECRET,
    CALLS_PUBLIC_IP,
    CALLS_TURN_PORT,
    CALLS_TURN_RELAY_PORTS,
    CALLS_TURN_ALLOW_PRIVATE,
    OPEN_REGISTRATION,
    AUTOMATIC_BACKUPS,
    S3_ATTACHMENTS,
    S3_BACKUPS,
    S3_KEEP_DELETED_DAYS,
    IMAGE_PROXY_FETCHES,
    GOOGLE_CLIENT_ID,
    GOOGLE_CLIENT_SECRET,
    GITHUB_CLIENT_ID,
    GITHUB_CLIENT_SECRET,
    OIDC_ISSUER,
    OIDC_CLIENT_ID,
    OIDC_CLIENT_SECRET,
    OIDC_DISPLAY_NAME,
    OIDC_PROVISION,
    FRAME_ORIGINS,
];

/// The variable is read by [`InstanceConfig::from_environment`].
pub(super) fn is_instance_key(key: &str) -> bool {
    let key = key
        .strip_suffix("_FILE")
        .filter(|base| SECRETS.contains(base))
        .unwrap_or(key);
    SMTP_KEYS.contains(&key) || S3_KEYS.contains(&key) || OTHER_KEYS.contains(&key)
}

#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq, Serialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum SmtpSecurity {
    /// TLS from the first byte (usually port 465).
    Tls,
    /// Plain connection upgraded with STARTTLS (usually port 587). Refuses servers without STARTTLS.
    Starttls,
    /// No encryption. Only for a mail relay on the same host or private network.
    None,
}

impl SmtpSecurity {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Tls => "tls",
            Self::Starttls => "starttls",
            Self::None => "none",
        }
    }

    #[must_use]
    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "tls" => Some(Self::Tls),
            "starttls" => Some(Self::Starttls),
            "none" => Some(Self::None),
            _ => None,
        }
    }

    const fn default_port(self) -> u16 {
        match self {
            Self::Tls => 465,
            Self::Starttls => 587,
            Self::None => 25,
        }
    }
}

#[derive(Clone, Copy, Debug, Default, Deserialize, Eq, PartialEq, Serialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum BackupSchedule {
    #[default]
    Off,
    Hourly,
    Daily,
}

impl BackupSchedule {
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Off => "off",
            Self::Hourly => "hourly",
            Self::Daily => "daily",
        }
    }

    #[must_use]
    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "off" => Some(Self::Off),
            "hourly" => Some(Self::Hourly),
            "daily" => Some(Self::Daily),
            _ => None,
        }
    }
}

/// The mail server from `ORBIT_SMTP_*`.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct SmtpConfig {
    pub host: String,
    pub port: u16,
    pub security: SmtpSecurity,
    pub username: Option<String>,
    pub password: Option<Secret>,
    pub from_address: String,
    pub from_name: Option<String>,
}

/// A sign-in provider's OAuth client from `ORBIT_GOOGLE_*` or `ORBIT_GITHUB_*`.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct OAuthClientConfig {
    pub client_id: String,
    pub client_secret: Secret,
}

/// The OpenID Connect provider from `ORBIT_OIDC_*`.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct OidcConfig {
    /// Without a trailing `/`. Discovery reads `{issuer}/.well-known/openid-configuration`.
    pub issuer: String,
    pub client: OAuthClientConfig,
    /// "Continue with {display_name}"; "SSO" when not set.
    pub display_name: String,
}

/// The instance settings that the environment sets. `None` keeps the value saved in Admin.
#[derive(Clone, Debug, Default, Eq, PartialEq)]
pub struct InstanceConfig {
    pub registration_open: Option<bool>,
    pub backup_schedule: Option<BackupSchedule>,
    pub smtp: Option<SmtpConfig>,
    pub s3: Option<S3Config>,
    pub attachments_in_s3: Option<bool>,
    pub backups_in_s3: Option<bool>,
    /// Days (1–365) a deleted or replaced attachment file stays in S3.
    pub s3_keep_deleted_days: Option<u32>,
    /// Outside images (1–256) that one server loads at once for the image proxy.
    pub image_proxy_fetches: Option<u32>,
    pub google: Option<OAuthClientConfig>,
    pub github: Option<OAuthClientConfig>,
    pub oidc: Option<OidcConfig>,
    /// A first OpenID Connect sign-in creates an account, also when registration is closed.
    pub oidc_provision: Option<bool>,
    /// The custom page policy (`ORBIT_FRAME_ORIGINS`: `any`, `off` or comma-separated origins), in place of the
    /// one saved in Admin.
    pub frame_policy: Option<crate::FramePolicy>,
    pub calls: CallsConfig,
}

/// Where a call's media goes when a direct path between two devices fails.
#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq, Serialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum TurnMode {
    /// Orbit's own TURN server.
    Builtin,
    /// A TURN server of the operator (coturn style shared secret).
    External,
    /// No TURN: calls only work where the devices reach each other (a LAN).
    Off,
}

impl TurnMode {
    #[must_use]
    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "builtin" => Some(Self::Builtin),
            "external" => Some(Self::External),
            "off" => Some(Self::Off),
            _ => None,
        }
    }

    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Builtin => "builtin",
            Self::External => "external",
            Self::Off => "off",
        }
    }
}

/// How the media of calls travels.
#[derive(Clone, Copy, Debug, Deserialize, Eq, PartialEq, Serialize, ToSchema)]
#[serde(rename_all = "lowercase")]
pub enum CallRoute {
    /// Devices send to each other; a call past the peer-to-peer limit moves to the SFU.
    P2p,
    /// Every call goes through Orbit's SFU: devices never see each other's IP addresses.
    Relay,
}

impl CallRoute {
    #[must_use]
    pub fn parse(value: &str) -> Option<Self> {
        match value {
            "p2p" => Some(Self::P2p),
            "relay" => Some(Self::Relay),
            _ => None,
        }
    }

    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::P2p => "p2p",
            Self::Relay => "relay",
        }
    }
}

/// The call settings from `ORBIT_CALLS_*`. `None` keeps the value saved in Admin (or the default, for the ones
/// that only the environment sets: the public IP and the ports).
#[derive(Clone, Debug, Default, Eq, PartialEq)]
pub struct CallsConfig {
    pub enabled: Option<bool>,
    /// 2–6 devices in a peer-to-peer call.
    pub p2p_limit: Option<u8>,
    pub turn_mode: Option<TurnMode>,
    /// `turn:`, `turns:` or `stun:` URLs of an external TURN server.
    pub turn_urls: Option<Vec<String>>,
    pub turn_secret: Option<Secret>,
    /// The address devices reach this server at; found from the default route when not set.
    pub public_ip: Option<IpAddr>,
    pub turn_port: Option<u16>,
    /// The UDP ports of TURN relays, first and last.
    pub relay_ports: Option<(u16, u16)>,
    /// Let TURN relay to private, loopback and link-local addresses (for an instance on a LAN).
    pub allow_private: Option<bool>,
    pub route: Option<CallRoute>,
    /// 2–100 devices in a call through the SFU.
    pub max_people: Option<u8>,
    /// The UDP port of the SFU.
    pub sfu_port: Option<u16>,
    /// `false` keeps every call peer to peer (no SFU, no UDP port), for a host that cannot open the port.
    pub sfu: Option<bool>,
}

impl InstanceConfig {
    /// The variables of one group (`ORBIT_SMTP_*`, `ORBIT_S3_*`, one provider) are set together.
    pub(super) fn from_environment(
        environment: &BTreeMap<String, String>,
    ) -> Result<Self, ConfigError> {
        let values = Values(environment);
        for key in SECRETS {
            if environment.contains_key(key) && environment.contains_key(&format!("{key}_FILE")) {
                return Err(ConfigError::AmbiguousSecret {
                    key: key.to_owned(),
                });
            }
        }
        let s3 = s3(&values)?;
        let attachments_in_s3 = values.flag(S3_ATTACHMENTS)?;
        let backups_in_s3 = values.flag(S3_BACKUPS)?;
        for (key, on) in [
            (S3_ATTACHMENTS, attachments_in_s3),
            (S3_BACKUPS, backups_in_s3),
        ] {
            if on == Some(true) && s3.is_none() {
                return Err(invalid(
                    key,
                    "needs the bucket in ORBIT_S3_ENDPOINT, ORBIT_S3_BUCKET, ORBIT_S3_ACCESS_KEY_ID and ORBIT_S3_SECRET_ACCESS_KEY",
                ));
            }
        }
        let config = Self {
            registration_open: values.flag(OPEN_REGISTRATION)?,
            backup_schedule: values
                .policy(AUTOMATIC_BACKUPS)
                .map(|value| {
                    BackupSchedule::parse(&value)
                        .ok_or_else(|| invalid(AUTOMATIC_BACKUPS, "must be off, hourly or daily"))
                })
                .transpose()?,
            smtp: smtp(&values)?,
            s3,
            attachments_in_s3,
            backups_in_s3,
            s3_keep_deleted_days: values
                .policy(S3_KEEP_DELETED_DAYS)
                .map(|value| {
                    value
                        .parse::<u32>()
                        .ok()
                        .filter(|days| (1..=365).contains(days))
                        .ok_or_else(|| {
                            invalid(
                                S3_KEEP_DELETED_DAYS,
                                "must be a number of days from 1 to 365",
                            )
                        })
                })
                .transpose()?,
            image_proxy_fetches: values
                .policy(IMAGE_PROXY_FETCHES)
                .map(|value| {
                    value
                        .parse::<u32>()
                        .ok()
                        .filter(|fetches| (1..=256).contains(fetches))
                        .ok_or_else(|| {
                            invalid(IMAGE_PROXY_FETCHES, "must be a number from 1 to 256")
                        })
                })
                .transpose()?,
            google: oauth_client(&values, GOOGLE_CLIENT_ID, GOOGLE_CLIENT_SECRET)?,
            github: oauth_client(&values, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET)?,
            oidc: oidc(&values)?,
            calls: calls(&values)?,
            oidc_provision: values.flag(OIDC_PROVISION)?,
            frame_policy: values
                .text(FRAME_ORIGINS)
                .map(|value| {
                    crate::FramePolicy::from_env(&value, "").map_err(|entry| {
                        invalid(
                            FRAME_ORIGINS,
                            &format!(
                                "{entry:?} must be `any`, `off`, or an https origin without a path, query or wildcard"
                            ),
                        )
                    })
                })
                .transpose()?,
        };
        if config.registration_open == Some(true)
            && config.smtp.is_none()
            && config.google.is_none()
            && config.github.is_none()
            && config.oidc.is_none()
        {
            return Err(invalid(
                OPEN_REGISTRATION,
                "needs a way to confirm the email of a new account: set ORBIT_SMTP_* or a sign-in provider",
            ));
        }
        Ok(config)
    }

    /// The variables that are set, as `orbit config show` prints them. Secrets are redacted.
    #[must_use]
    pub fn redacted_lines(&self) -> Vec<String> {
        let mut lines = Vec::new();
        let mut push = |key: &str, value: &str| lines.push(format!("{key}={value}"));
        if let Some(open) = self.registration_open {
            push(OPEN_REGISTRATION, &open.to_string());
        }
        if let Some(schedule) = self.backup_schedule {
            push(AUTOMATIC_BACKUPS, schedule.as_str());
        }
        if let Some(smtp) = &self.smtp {
            push(SMTP_HOST, &smtp.host);
            push(SMTP_PORT, &smtp.port.to_string());
            push(SMTP_SECURITY, smtp.security.as_str());
            if let Some(username) = &smtp.username {
                push(SMTP_USERNAME, username);
            }
            if smtp.password.is_some() {
                push(SMTP_PASSWORD, "[REDACTED]");
            }
            push(SMTP_FROM, &smtp.from_address);
            if let Some(name) = &smtp.from_name {
                push(SMTP_FROM_NAME, name);
            }
        }
        if let Some(s3) = &self.s3 {
            push(S3_ENDPOINT, &s3.endpoint);
            push(S3_REGION, &s3.region);
            push(S3_BUCKET, &s3.bucket);
            push(S3_PREFIX, &s3.prefix);
            push(S3_ACCESS_KEY_ID, &s3.access_key_id);
            push(S3_SECRET_ACCESS_KEY, "[REDACTED]");
            push(S3_PATH_STYLE, &s3.path_style.to_string());
        }
        if let Some(on) = self.attachments_in_s3 {
            push(S3_ATTACHMENTS, &on.to_string());
        }
        if let Some(on) = self.backups_in_s3 {
            push(S3_BACKUPS, &on.to_string());
        }
        if let Some(days) = self.s3_keep_deleted_days {
            push(S3_KEEP_DELETED_DAYS, &days.to_string());
        }
        if let Some(fetches) = self.image_proxy_fetches {
            push(IMAGE_PROXY_FETCHES, &fetches.to_string());
        }
        for (client, id_key, secret_key) in [
            (&self.google, GOOGLE_CLIENT_ID, GOOGLE_CLIENT_SECRET),
            (&self.github, GITHUB_CLIENT_ID, GITHUB_CLIENT_SECRET),
        ] {
            if let Some(client) = client {
                push(id_key, &client.client_id);
                push(secret_key, "[REDACTED]");
            }
        }
        if let Some(oidc) = &self.oidc {
            push(OIDC_ISSUER, &oidc.issuer);
            push(OIDC_CLIENT_ID, &oidc.client.client_id);
            push(OIDC_CLIENT_SECRET, "[REDACTED]");
            push(OIDC_DISPLAY_NAME, &oidc.display_name);
        }
        if let Some(provision) = self.oidc_provision {
            push(OIDC_PROVISION, &provision.to_string());
        }
        if let Some(policy) = &self.frame_policy {
            match policy {
                crate::FramePolicy::Listed(origins) => push(FRAME_ORIGINS, &origins.join(",")),
                policy => push(FRAME_ORIGINS, policy.mode()),
            }
        }
        let calls = &self.calls;
        if let Some(on) = calls.enabled {
            push(CALLS_ENABLED, &on.to_string());
        }
        if let Some(limit) = calls.p2p_limit {
            push(CALLS_P2P_LIMIT, &limit.to_string());
        }
        if let Some(mode) = calls.turn_mode {
            push(CALLS_TURN, mode.as_str());
        }
        if let Some(urls) = &calls.turn_urls {
            push(CALLS_TURN_URLS, &urls.join(","));
        }
        if calls.turn_secret.is_some() {
            push(CALLS_TURN_SECRET, "[REDACTED]");
        }
        if let Some(ip) = calls.public_ip {
            push(CALLS_PUBLIC_IP, &ip.to_string());
        }
        if let Some(port) = calls.turn_port {
            push(CALLS_TURN_PORT, &port.to_string());
        }
        if let Some((first, last)) = calls.relay_ports {
            push(CALLS_TURN_RELAY_PORTS, &format!("{first}-{last}"));
        }
        if let Some(on) = calls.allow_private {
            push(CALLS_TURN_ALLOW_PRIVATE, &on.to_string());
        }
        if let Some(route) = calls.route {
            push(CALLS_ROUTE, route.as_str());
        }
        if let Some(limit) = calls.max_people {
            push(CALLS_MAX_PEOPLE, &limit.to_string());
        }
        if let Some(port) = calls.sfu_port {
            push(CALLS_SFU_PORT, &port.to_string());
        }
        if let Some(on) = calls.sfu {
            push(CALLS_SFU, &on.to_string());
        }
        lines
    }
}

struct Values<'a>(&'a BTreeMap<String, String>);

impl Values<'_> {
    /// Trimmed; an empty value counts as not set.
    fn text(&self, key: &str) -> Option<String> {
        self.0
            .get(key)
            .map(|value| value.trim().to_owned())
            .filter(|value| !value.is_empty())
    }

    /// Trimmed; an empty value stays set, so its parser rejects it instead of keeping the saved value.
    fn policy(&self, key: &str) -> Option<String> {
        self.0.get(key).map(|value| value.trim().to_owned())
    }

    /// `KEY`, or the contents of the file in `KEY_FILE`.
    fn secret(&self, key: &str) -> Result<Option<String>, ConfigError> {
        let file_key = format!("{key}_FILE");
        match self.text(&file_key) {
            Some(path) => Ok(Some(
                read_secret_file(&file_key, Path::new(&path))?
                    .trim()
                    .to_owned(),
            )
            .filter(|value| !value.is_empty())),
            None => Ok(self.text(key)),
        }
    }

    fn flag(&self, key: &'static str) -> Result<Option<bool>, ConfigError> {
        self.policy(key)
            .map(|value| match value.to_ascii_lowercase().as_str() {
                "true" | "1" => Ok(true),
                "false" | "0" => Ok(false),
                _ => Err(invalid(key, "must be true or false")),
            })
            .transpose()
    }

    fn any(&self, keys: &[&str]) -> bool {
        keys.iter()
            .any(|key| self.0.contains_key(*key) || self.0.contains_key(&format!("{key}_FILE")))
    }
}

fn calls(values: &Values<'_>) -> Result<CallsConfig, ConfigError> {
    let port = |key: &'static str, text: &str| {
        text.trim()
            .parse::<u16>()
            .ok()
            .filter(|port| *port > 0)
            .ok_or_else(|| invalid(key, "must be a port from 1 to 65535"))
    };
    let config = CallsConfig {
        enabled: values.flag(CALLS_ENABLED)?,
        p2p_limit: values
            .policy(CALLS_P2P_LIMIT)
            .map(|value| {
                value
                    .parse::<u8>()
                    .ok()
                    .filter(|limit| (2..=6).contains(limit))
                    .ok_or_else(|| invalid(CALLS_P2P_LIMIT, "must be a number from 2 to 6"))
            })
            .transpose()?,
        turn_mode: values
            .policy(CALLS_TURN)
            .map(|value| {
                TurnMode::parse(&value.to_ascii_lowercase())
                    .ok_or_else(|| invalid(CALLS_TURN, "must be builtin, external or off"))
            })
            .transpose()?,
        turn_urls: values
            .text(CALLS_TURN_URLS)
            .map(|value| {
                let urls: Vec<String> = value
                    .split(',')
                    .map(|url| url.trim().to_owned())
                    .filter(|url| !url.is_empty())
                    .collect();
                if urls.is_empty() || !urls.iter().all(|url| valid_ice_url(url)) {
                    return Err(invalid(
                        CALLS_TURN_URLS,
                        "must be turn:, turns: or stun: URLs separated by commas",
                    ));
                }
                Ok(urls)
            })
            .transpose()?,
        turn_secret: values.secret(CALLS_TURN_SECRET)?.map(Secret::new),
        public_ip: values
            .policy(CALLS_PUBLIC_IP)
            .map(|value| {
                value
                    .parse::<IpAddr>()
                    .map_err(|_| invalid(CALLS_PUBLIC_IP, "must be an IPv4 or IPv6 address"))
            })
            .transpose()?,
        turn_port: values
            .policy(CALLS_TURN_PORT)
            .map(|value| port(CALLS_TURN_PORT, &value))
            .transpose()?,
        relay_ports: values
            .policy(CALLS_TURN_RELAY_PORTS)
            .map(|value| {
                let wrong = || {
                    invalid(
                        CALLS_TURN_RELAY_PORTS,
                        "must be a range such as 49160-49359",
                    )
                };
                let (first, last) = value.split_once('-').ok_or_else(wrong)?;
                let (first, last) = (
                    port(CALLS_TURN_RELAY_PORTS, first).map_err(|_| wrong())?,
                    port(CALLS_TURN_RELAY_PORTS, last).map_err(|_| wrong())?,
                );
                if first > last {
                    return Err(wrong());
                }
                Ok((first, last))
            })
            .transpose()?,
        allow_private: values.flag(CALLS_TURN_ALLOW_PRIVATE)?,
        route: values
            .policy(CALLS_ROUTE)
            .map(|value| {
                CallRoute::parse(&value.to_ascii_lowercase())
                    .ok_or_else(|| invalid(CALLS_ROUTE, "must be p2p or relay"))
            })
            .transpose()?,
        max_people: values
            .policy(CALLS_MAX_PEOPLE)
            .map(|value| {
                value
                    .parse::<u8>()
                    .ok()
                    .filter(|limit| (2..=100).contains(limit))
                    .ok_or_else(|| invalid(CALLS_MAX_PEOPLE, "must be a number from 2 to 100"))
            })
            .transpose()?,
        sfu_port: values
            .policy(CALLS_SFU_PORT)
            .map(|value| port(CALLS_SFU_PORT, &value))
            .transpose()?,
        sfu: values.flag(CALLS_SFU)?,
    };
    if config.turn_mode == Some(TurnMode::External)
        && (config.turn_urls.is_none() || config.turn_secret.is_none())
    {
        return Err(invalid(
            CALLS_TURN_URLS,
            "and ORBIT_CALLS_TURN_SECRET are required with ORBIT_CALLS_TURN=external",
        ));
    }
    Ok(config)
}

/// A `turn:`, `turns:` or `stun:` URL, as WebRTC takes it (`turn:host:port?transport=udp`).
#[must_use]
pub fn valid_ice_url(url: &str) -> bool {
    ["turn:", "turns:", "stun:"].iter().any(|scheme| {
        url.strip_prefix(scheme)
            .is_some_and(|rest| !rest.is_empty() && !rest.contains(char::is_whitespace))
    })
}

fn invalid(key: &'static str, detail: &str) -> ConfigError {
    ConfigError::InvalidSetting {
        key,
        detail: detail.to_owned(),
    }
}

fn required(values: &Values<'_>, key: &'static str, group: &str) -> Result<String, ConfigError> {
    values.text(key).ok_or_else(|| {
        invalid(
            key,
            &format!("is required with the other {group} variables"),
        )
    })
}

fn smtp(values: &Values<'_>) -> Result<Option<SmtpConfig>, ConfigError> {
    if !values.any(&SMTP_KEYS) {
        return Ok(None);
    }
    let host = required(values, SMTP_HOST, "ORBIT_SMTP_*")?;
    if host.len() > 253 || host.contains(char::is_whitespace) {
        return Err(invalid(SMTP_HOST, "must be the mail server's host name"));
    }
    let security = values
        .text(SMTP_SECURITY)
        .map(|value| {
            SmtpSecurity::parse(&value)
                .ok_or_else(|| invalid(SMTP_SECURITY, "must be tls, starttls or none"))
        })
        .transpose()?
        .unwrap_or(SmtpSecurity::Starttls);
    let port = values
        .text(SMTP_PORT)
        .map(|value| {
            value
                .parse::<u16>()
                .ok()
                .filter(|port| *port > 0)
                .ok_or_else(|| invalid(SMTP_PORT, "must be a port from 1 to 65535"))
        })
        .transpose()?
        .unwrap_or_else(|| security.default_port());
    let from_address = required(values, SMTP_FROM, "ORBIT_SMTP_*")?;
    if !valid_address(&from_address) {
        return Err(invalid(SMTP_FROM, "must be one email address"));
    }
    let from_name = values.text(SMTP_FROM_NAME);
    if from_name
        .as_ref()
        .is_some_and(|name| name.chars().count() > 120)
    {
        return Err(invalid(SMTP_FROM_NAME, "must be at most 120 characters"));
    }
    Ok(Some(SmtpConfig {
        host,
        port,
        security,
        username: values.text(SMTP_USERNAME),
        password: values.secret(SMTP_PASSWORD)?.map(Secret::new),
        from_address,
        from_name,
    }))
}

/// A rough check for `orbit config check`; the server checks the address fully when it starts.
fn valid_address(address: &str) -> bool {
    address.len() <= 320
        && !address.contains(char::is_whitespace)
        && address
            .rsplit_once('@')
            .is_some_and(|(local, domain)| !local.is_empty() && !domain.is_empty())
}

fn s3(values: &Values<'_>) -> Result<Option<S3Config>, ConfigError> {
    if !values.any(&S3_KEYS) {
        return Ok(None);
    }
    let group = "ORBIT_S3_*";
    let endpoint = required(values, S3_ENDPOINT, group)?
        .trim_end_matches('/')
        .to_owned();
    if !(endpoint.starts_with("https://") || endpoint.starts_with("http://"))
        || endpoint.len() > 2048
    {
        return Err(invalid(
            S3_ENDPOINT,
            "must be the http(s) URL of the S3 server",
        ));
    }
    let bucket = required(values, S3_BUCKET, group)?;
    if !(3..=63).contains(&bucket.len()) {
        return Err(invalid(
            S3_BUCKET,
            "must be a bucket name of 3 to 63 characters",
        ));
    }
    let region = values
        .text(S3_REGION)
        .unwrap_or_else(|| "us-east-1".to_owned());
    if region.len() > 64 {
        return Err(invalid(S3_REGION, "must be at most 64 characters"));
    }
    let prefix = values
        .text(S3_PREFIX)
        .unwrap_or_default()
        .trim_matches('/')
        .to_owned();
    if prefix.len() > 512
        || !prefix
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.' | '/'))
        || prefix.split('/').any(|part| part == "." || part == "..")
    {
        return Err(invalid(
            S3_PREFIX,
            "may use letters, digits, '-', '_', '.' and '/' (at most 512)",
        ));
    }
    let access_key_id = required(values, S3_ACCESS_KEY_ID, group)?;
    let secret_access_key = values.secret(S3_SECRET_ACCESS_KEY)?.ok_or_else(|| {
        invalid(
            S3_SECRET_ACCESS_KEY,
            "is required with the other ORBIT_S3_* variables",
        )
    })?;
    Ok(Some(S3Config {
        endpoint,
        region,
        bucket,
        prefix,
        access_key_id,
        secret_access_key,
        path_style: values.flag(S3_PATH_STYLE)?.unwrap_or(false),
    }))
}

fn oauth_client(
    values: &Values<'_>,
    id_key: &'static str,
    secret_key: &'static str,
) -> Result<Option<OAuthClientConfig>, ConfigError> {
    if !values.any(&[id_key, secret_key]) {
        return Ok(None);
    }
    let client_id = values
        .text(id_key)
        .ok_or_else(|| invalid(id_key, &format!("is required with {secret_key}")))?;
    if client_id.len() > 256 {
        return Err(invalid(id_key, "must be at most 256 characters"));
    }
    let client_secret = values
        .secret(secret_key)?
        .ok_or_else(|| invalid(secret_key, &format!("is required with {id_key}")))?;
    if client_secret.len() > 512 {
        return Err(invalid(secret_key, "must be at most 512 characters"));
    }
    Ok(Some(OAuthClientConfig {
        client_id,
        client_secret: Secret::new(client_secret),
    }))
}

/// The issuer of an OpenID Connect provider without a trailing `/`, or `None` when it is not an `http(s)` URL without
/// query or fragment (OpenID Connect Discovery 1.0, section 2) of at most 255 characters: the identity key is the
/// issuer and `sub` together.
#[must_use]
pub fn oidc_issuer(value: &str) -> Option<String> {
    let issuer = value.trim().trim_end_matches('/');
    let valid = url::Url::parse(issuer).is_ok_and(|url| {
        matches!(url.scheme(), "https" | "http")
            && url.host().is_some()
            && url.query().is_none()
            && url.fragment().is_none()
    });
    (valid && issuer.len() <= 255).then(|| issuer.to_owned())
}

/// The name on the OpenID Connect sign-in button: "SSO" when empty, `None` when longer than 50 characters.
#[must_use]
pub fn oidc_display_name(value: Option<&str>) -> Option<String> {
    let name = value
        .map(str::trim)
        .filter(|name| !name.is_empty())
        .unwrap_or("SSO");
    (name.chars().count() <= 50).then(|| name.to_owned())
}

fn oidc(values: &Values<'_>) -> Result<Option<OidcConfig>, ConfigError> {
    let keys = [
        OIDC_ISSUER,
        OIDC_CLIENT_ID,
        OIDC_CLIENT_SECRET,
        OIDC_DISPLAY_NAME,
    ];
    if !values.any(&keys) {
        return Ok(None);
    }
    let issuer = oidc_issuer(&required(values, OIDC_ISSUER, "ORBIT_OIDC_*")?).ok_or_else(|| {
        invalid(
            OIDC_ISSUER,
            "must be an http(s) issuer URL without query or fragment, at most 255 characters",
        )
    })?;
    let client = oauth_client(values, OIDC_CLIENT_ID, OIDC_CLIENT_SECRET)?
        .ok_or_else(|| invalid(OIDC_CLIENT_ID, "is required with ORBIT_OIDC_ISSUER"))?;
    let display_name = oidc_display_name(values.text(OIDC_DISPLAY_NAME).as_deref())
        .ok_or_else(|| invalid(OIDC_DISPLAY_NAME, "must be at most 50 characters"))?;
    Ok(Some(OidcConfig {
        issuer,
        client,
        display_name,
    }))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn parse(pairs: &[(&str, &str)]) -> Result<InstanceConfig, ConfigError> {
        InstanceConfig::from_environment(
            &pairs
                .iter()
                .map(|(key, value)| ((*key).to_owned(), (*value).to_owned()))
                .collect(),
        )
    }

    fn invalid_key(result: Result<InstanceConfig, ConfigError>) -> &'static str {
        match result {
            Err(ConfigError::InvalidSetting { key, .. }) => key,
            other => panic!("expected an invalid setting, got {other:?}"),
        }
    }

    #[test]
    fn nothing_set_keeps_every_saved_setting() {
        assert_eq!(parse(&[]).unwrap(), InstanceConfig::default());
    }

    #[test]
    fn smtp_defaults_to_starttls_on_587_and_reads_the_password_file() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("password");
        std::fs::write(&path, "hunter2\n").unwrap();
        let config = parse(&[
            ("ORBIT_SMTP_HOST", "smtp.example.com"),
            ("ORBIT_SMTP_FROM", "orbit@example.com"),
            ("ORBIT_SMTP_PASSWORD_FILE", path.to_str().unwrap()),
        ])
        .unwrap();
        let smtp = config.smtp.unwrap();
        assert_eq!(
            (
                smtp.port,
                smtp.security,
                smtp.password.as_ref().map(Secret::expose)
            ),
            (587, SmtpSecurity::Starttls, Some("hunter2"))
        );
        assert_eq!(
            parse(&[
                ("ORBIT_SMTP_HOST", "smtp.example.com"),
                ("ORBIT_SMTP_FROM", "orbit@example.com"),
                ("ORBIT_SMTP_SECURITY", "tls"),
            ])
            .unwrap()
            .smtp
            .unwrap()
            .port,
            465
        );
    }

    #[test]
    fn a_partial_group_names_the_missing_variable() {
        assert_eq!(
            invalid_key(parse(&[("ORBIT_SMTP_HOST", "smtp.example.com")])),
            SMTP_FROM
        );
        assert_eq!(
            invalid_key(parse(&[
                ("ORBIT_S3_ENDPOINT", "https://s3.example.com"),
                ("ORBIT_S3_BUCKET", "orbit-files"),
                ("ORBIT_S3_ACCESS_KEY_ID", "key"),
            ])),
            S3_SECRET_ACCESS_KEY
        );
        assert_eq!(
            invalid_key(parse(&[("ORBIT_GITHUB_CLIENT_ID", "id")])),
            GITHUB_CLIENT_SECRET
        );
    }

    #[test]
    fn s3_options_need_the_bucket_and_registration_needs_a_way_to_confirm_emails() {
        assert_eq!(
            invalid_key(parse(&[("ORBIT_S3_ATTACHMENTS", "true")])),
            S3_ATTACHMENTS
        );
        assert_eq!(
            parse(&[("ORBIT_S3_BACKUPS", "false")])
                .unwrap()
                .backups_in_s3,
            Some(false)
        );
        assert_eq!(
            invalid_key(parse(&[("ORBIT_OPEN_REGISTRATION", "true")])),
            OPEN_REGISTRATION
        );
        let config = parse(&[
            ("ORBIT_OPEN_REGISTRATION", "true"),
            ("ORBIT_GOOGLE_CLIENT_ID", "id"),
            ("ORBIT_GOOGLE_CLIENT_SECRET", "secret"),
            ("ORBIT_AUTOMATIC_BACKUPS", "daily"),
        ])
        .unwrap();
        assert_eq!(
            (config.registration_open, config.backup_schedule),
            (Some(true), Some(BackupSchedule::Daily))
        );
    }

    #[test]
    fn s3_keep_deleted_days_is_1_to_365_and_needs_no_bucket() {
        let days = |value| parse(&[(S3_KEEP_DELETED_DAYS, value)]);
        assert_eq!(days(" 7 ").unwrap().s3_keep_deleted_days, Some(7));
        assert_eq!(days("365").unwrap().s3_keep_deleted_days, Some(365));
        for value in ["0", "366", "-1", "40d"] {
            assert_eq!(invalid_key(days(value)), S3_KEEP_DELETED_DAYS);
        }
    }

    #[test]
    fn calls_variables_parse_and_check_ranges() {
        let config = parse(&[
            (CALLS_ENABLED, "false"),
            (CALLS_P2P_LIMIT, "3"),
            (CALLS_TURN, "external"),
            (CALLS_TURN_URLS, "turn:a.example:3478, turns:b.example:443"),
            (CALLS_TURN_SECRET, "shared"),
            (CALLS_PUBLIC_IP, "203.0.113.7"),
            (CALLS_TURN_PORT, "3479"),
            (CALLS_TURN_RELAY_PORTS, "50000-50100"),
            (CALLS_TURN_ALLOW_PRIVATE, "true"),
        ])
        .unwrap()
        .calls;
        assert_eq!(config.enabled, Some(false));
        assert_eq!(config.p2p_limit, Some(3));
        assert_eq!(config.turn_mode, Some(TurnMode::External));
        assert_eq!(
            config.turn_urls,
            Some(vec![
                "turn:a.example:3478".to_owned(),
                "turns:b.example:443".to_owned()
            ])
        );
        assert_eq!(
            config.turn_secret.as_ref().map(Secret::expose),
            Some("shared")
        );
        assert_eq!(config.public_ip, Some("203.0.113.7".parse().unwrap()));
        assert_eq!(config.turn_port, Some(3479));
        assert_eq!(config.relay_ports, Some((50000, 50100)));
        assert_eq!(config.allow_private, Some(true));
        assert_eq!(parse(&[]).unwrap().calls, CallsConfig::default());
        for (key, value) in [
            (CALLS_P2P_LIMIT, "1"),
            (CALLS_P2P_LIMIT, "7"),
            (CALLS_TURN, "coturn"),
            (CALLS_PUBLIC_IP, "nope"),
            (CALLS_TURN_PORT, "0"),
            (CALLS_TURN_RELAY_PORTS, "50100-50000"),
            (CALLS_TURN_RELAY_PORTS, "50000"),
        ] {
            assert_eq!(invalid_key(parse(&[(key, value)])), key, "{key}={value}");
        }
        assert_eq!(
            invalid_key(parse(&[(CALLS_TURN, "external")])),
            CALLS_TURN_URLS
        );
        assert!(is_instance_key("ORBIT_CALLS_TURN_SECRET_FILE"));
    }

    #[test]
    fn calls_sfu_variables_parse_and_check_ranges() {
        let config = parse(&[
            (CALLS_ROUTE, "relay"),
            (CALLS_MAX_PEOPLE, "50"),
            (CALLS_SFU_PORT, "3500"),
            (CALLS_SFU, "false"),
        ])
        .unwrap()
        .calls;
        assert_eq!(config.sfu, Some(false));
        assert_eq!(config.route, Some(CallRoute::Relay));
        assert_eq!(config.max_people, Some(50));
        assert_eq!(config.sfu_port, Some(3500));
        for (key, value) in [
            (CALLS_ROUTE, "mesh"),
            (CALLS_MAX_PEOPLE, "1"),
            (CALLS_MAX_PEOPLE, "101"),
            (CALLS_SFU_PORT, "0"),
        ] {
            assert_eq!(invalid_key(parse(&[(key, value)])), key, "{key}={value}");
        }
    }

    #[test]
    fn image_proxy_fetches_is_1_to_256() {
        let fetches = |value| parse(&[(IMAGE_PROXY_FETCHES, value)]);
        assert_eq!(fetches(" 8 ").unwrap().image_proxy_fetches, Some(8));
        assert_eq!(fetches("256").unwrap().image_proxy_fetches, Some(256));
        for value in ["0", "257", "-1", "ten", " "] {
            assert_eq!(invalid_key(fetches(value)), IMAGE_PROXY_FETCHES);
        }
    }

    #[test]
    fn an_empty_flag_or_schedule_is_an_error() {
        for key in [
            OPEN_REGISTRATION,
            AUTOMATIC_BACKUPS,
            S3_ATTACHMENTS,
            S3_BACKUPS,
            S3_KEEP_DELETED_DAYS,
        ] {
            assert_eq!(invalid_key(parse(&[(key, " ")])), key);
        }
    }

    #[test]
    fn a_secret_and_its_file_together_are_ambiguous() {
        assert!(matches!(
            parse(&[
                ("ORBIT_S3_SECRET_ACCESS_KEY", "secret"),
                ("ORBIT_S3_SECRET_ACCESS_KEY_FILE", "/run/secrets/s3"),
            ]),
            Err(ConfigError::AmbiguousSecret { .. })
        ));
    }

    #[test]
    fn redacted_lines_hide_every_secret() {
        let config = parse(&[
            ("ORBIT_S3_ENDPOINT", "https://s3.example.com/"),
            ("ORBIT_S3_BUCKET", "orbit-files"),
            ("ORBIT_S3_ACCESS_KEY_ID", "key"),
            ("ORBIT_S3_SECRET_ACCESS_KEY", "very-secret"),
            ("ORBIT_S3_ATTACHMENTS", "true"),
        ])
        .unwrap();
        let lines = config.redacted_lines().join("\n");
        assert!(
            lines.contains("ORBIT_S3_ENDPOINT=https://s3.example.com\n"),
            "{lines}"
        );
        assert!(
            lines.contains("ORBIT_S3_SECRET_ACCESS_KEY=[REDACTED]"),
            "{lines}"
        );
        assert!(lines.contains("ORBIT_S3_ATTACHMENTS=true"), "{lines}");
        assert!(!lines.contains("very-secret"), "{lines}");
    }

    #[test]
    fn oidc_needs_an_issuer_url_and_a_client() {
        let config = parse(&[
            (OIDC_ISSUER, " https://idp.example/application/o/orbit/ "),
            (OIDC_CLIENT_ID, "orbit"),
            (OIDC_CLIENT_SECRET, "secret"),
        ])
        .unwrap()
        .oidc
        .unwrap();
        assert_eq!(
            (config.issuer.as_str(), config.display_name.as_str()),
            ("https://idp.example/application/o/orbit", "SSO")
        );
        assert_eq!(
            invalid_key(parse(&[(OIDC_CLIENT_ID, "orbit")])),
            OIDC_ISSUER
        );
        assert_eq!(
            invalid_key(parse(&[(OIDC_ISSUER, "https://idp.example")])),
            OIDC_CLIENT_ID
        );
        assert_eq!(
            invalid_key(parse(&[
                (OIDC_ISSUER, "https://idp.example"),
                (OIDC_CLIENT_ID, "orbit"),
            ])),
            OIDC_CLIENT_SECRET
        );
        for issuer in [
            "idp.example",
            "ftp://idp.example",
            "https://idp.example/?realm=x",
            "https://idp.example/#x",
        ] {
            assert_eq!(
                invalid_key(parse(&[
                    (OIDC_ISSUER, issuer),
                    (OIDC_CLIENT_ID, "orbit"),
                    (OIDC_CLIENT_SECRET, "secret"),
                ])),
                OIDC_ISSUER,
                "{issuer}"
            );
        }
        assert!(
            parse(&[
                (OPEN_REGISTRATION, "true"),
                (OIDC_ISSUER, "http://keycloak.lan/realms/home"),
                (OIDC_CLIENT_ID, "orbit"),
                (OIDC_CLIENT_SECRET, "secret"),
                (OIDC_DISPLAY_NAME, "Keycloak"),
            ])
            .is_ok()
        );
    }

    #[test]
    fn oidc_provision_is_a_flag_also_without_oidc_variables() {
        assert_eq!(
            invalid_key(parse(&[(OIDC_PROVISION, "yes")])),
            OIDC_PROVISION
        );
        assert_eq!(
            parse(&[(OIDC_PROVISION, "true")]).unwrap().oidc_provision,
            Some(true)
        );
        assert_eq!(
            parse(&[(OIDC_PROVISION, "false")]).unwrap().oidc_provision,
            Some(false)
        );
        let config = parse(&[
            (OIDC_PROVISION, "true"),
            (OIDC_ISSUER, "https://idp.example"),
            (OIDC_CLIENT_ID, "orbit"),
            (OIDC_CLIENT_SECRET, "secret"),
        ])
        .unwrap();
        assert_eq!(config.oidc_provision, Some(true));
        assert!(
            config
                .redacted_lines()
                .contains(&"ORBIT_OIDC_PROVISION=true".to_owned())
        );
    }
}
