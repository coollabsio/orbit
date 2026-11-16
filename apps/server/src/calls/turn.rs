//! The built-in TURN server (UDP): it relays the media of two devices that cannot reach each other directly.
//! Credentials are short-lived and in the coturn REST format (`username = "{expiry}:{user id}"`,
//! `password = base64(HMAC-SHA1(secret, username))`), so the same code makes them for an external coturn.
//! Relays never go to loopback, private or link-local addresses unless `ORBIT_CALLS_TURN_ALLOW_PRIVATE` is set: a
//! TURN server must not let a caller reach the server's own network.

use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::sync::Arc;

use base64::Engine;
use base64::engine::general_purpose::STANDARD as BASE64;
use hkdf::Hkdf;
use hmac::{Hmac, Mac};
use orbit_platform::Id;
use sha1::Sha1;
use sha2::Sha256;
use tokio::net::UdpSocket;
use tokio_util::sync::CancellationToken;
use turn::auth::{AuthHandler, generate_auth_key};
use turn::relay::RelayAddressGenerator;
use turn::server::Server;
use turn::server::config::{ConnConfig, ServerConfig};
use webrtc_util::Conn;

use super::IceServerView;
use super::settings::{CallSettings, TurnMode};
use crate::secret_box::decrypt_secret;

/// Credentials last this long. A browser refreshes its allocation with the credentials it joined with for the whole
/// call, so they must outlast the longest call (the TURN REST draft suggests a day).
pub const CREDENTIAL_TTL_SECS: u64 = 86_400;
const REALM: &str = "orbit";

/// The built-in TURN secret, the same on every server of a cluster (they share the app key).
#[must_use]
pub fn builtin_secret(app_key: &[u8; 32]) -> [u8; 32] {
    let mut secret = [0; 32];
    Hkdf::<Sha256>::new(None, app_key)
        .expand(b"orbit turn v1", &mut secret)
        .expect("32 bytes is a valid HKDF length");
    secret
}

/// coturn REST credentials for `user_id`, valid until `now_unix + ttl`.
#[must_use]
pub fn turn_credentials(secret: &[u8], user_id: Id, now_unix: u64, ttl: u64) -> (String, String) {
    let username = format!("{}:{user_id}", now_unix + ttl);
    let password = password(secret, &username);
    (username, password)
}

fn password(secret: &[u8], username: &str) -> String {
    let mut mac = Hmac::<Sha1>::new_from_slice(secret).expect("HMAC takes a key of any length");
    mac.update(username.as_bytes());
    BASE64.encode(mac.finalize().into_bytes())
}

/// The STUN and TURN servers for `user_id`'s devices. Empty when TURN is off or cannot be offered (no app key,
/// no address).
#[must_use]
pub fn ice_servers(
    settings: &CallSettings,
    app_key: Option<&[u8; 32]>,
    user_id: Id,
    now_unix: u64,
) -> Vec<IceServerView> {
    match settings.turn_mode {
        TurnMode::Off => Vec::new(),
        TurnMode::Builtin => {
            let (Some(app_key), Some(ip)) = (app_key, settings.public_ip.or_else(detect_public_ip))
            else {
                return Vec::new();
            };
            let host = match ip {
                IpAddr::V4(ip) => ip.to_string(),
                IpAddr::V6(ip) => format!("[{ip}]"),
            };
            let port = settings.turn_port;
            let (username, credential) = turn_credentials(
                &builtin_secret(app_key),
                user_id,
                now_unix,
                CREDENTIAL_TTL_SECS,
            );
            vec![
                IceServerView {
                    urls: vec![format!("stun:{host}:{port}")],
                    username: None,
                    credential: None,
                },
                IceServerView {
                    urls: vec![format!("turn:{host}:{port}?transport=udp")],
                    username: Some(username),
                    credential: Some(credential),
                },
            ]
        }
        TurnMode::External => {
            let secret = app_key
                .zip(settings.turn_secret.as_deref())
                .and_then(|(key, sealed)| decrypt_secret(key, sealed).ok());
            let Some(secret) = secret.filter(|_| !settings.turn_urls.is_empty()) else {
                return Vec::new();
            };
            let (username, credential) =
                turn_credentials(secret.as_bytes(), user_id, now_unix, CREDENTIAL_TTL_SECS);
            vec![IceServerView {
                urls: settings.turn_urls.clone(),
                username: Some(username),
                credential: Some(credential),
            }]
        }
    }
}

/// The address of the default route (no packet is sent). Behind NAT this is a private address: then
/// `ORBIT_CALLS_PUBLIC_IP` is needed, and Admin says so.
#[must_use]
pub fn detect_public_ip() -> Option<IpAddr> {
    let socket = std::net::UdpSocket::bind("0.0.0.0:0").ok()?;
    socket.connect("1.1.1.1:53").ok()?;
    Some(socket.local_addr().ok()?.ip())
}

/// Loopback, private, link-local, shared (CGNAT), multicast and other non-public addresses.
#[must_use]
pub fn is_private(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(ip) => private_v4(ip),
        IpAddr::V6(ip) => match ip.to_ipv4_mapped() {
            Some(ip) => private_v4(ip),
            None => private_v6(ip),
        },
    }
}

fn private_v4(ip: Ipv4Addr) -> bool {
    let [a, b, ..] = ip.octets();
    ip.is_private()
        || ip.is_loopback()
        || ip.is_link_local()
        || ip.is_unspecified()
        || ip.is_broadcast()
        || ip.is_multicast()
        || ip.is_documentation()
        || a == 0
        || (a == 100 && (64..128).contains(&b))
        || (a == 198 && (b == 18 || b == 19))
        || a >= 240
}

fn private_v6(ip: Ipv6Addr) -> bool {
    let first = ip.segments()[0];
    ip.is_loopback()
        || ip.is_unspecified()
        || ip.is_multicast()
        || (first & 0xfe00) == 0xfc00
        || (first & 0xffc0) == 0xfe80
}

/// Accepts the credentials of [`turn_credentials`] until they expire.
struct RestAuth {
    secret: [u8; 32],
}

impl AuthHandler for RestAuth {
    fn auth_handle(
        &self,
        username: &str,
        realm: &str,
        _source: SocketAddr,
    ) -> Result<Vec<u8>, turn::Error> {
        let expiry = username
            .split_once(':')
            .and_then(|(expiry, _)| expiry.parse::<u64>().ok())
            .ok_or_else(|| turn::Error::Other("not an Orbit TURN username".into()))?;
        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .map_or(0, |since| since.as_secs());
        if expiry < now {
            return Err(turn::Error::Other("expired TURN credentials".into()));
        }
        Ok(generate_auth_key(
            username,
            realm,
            &password(&self.secret, username),
        ))
    }
}

/// Relays in the configured port range, which drop traffic to and from private addresses.
struct Relays {
    public_ip: IpAddr,
    ports: std::ops::RangeInclusive<u16>,
    allow_private: bool,
    /// The port of this server's SFU, which relays may reach on this server's own address.
    sfu_port: Option<u16>,
}

#[async_trait::async_trait]
impl RelayAddressGenerator for Relays {
    fn validate(&self) -> Result<(), turn::Error> {
        Ok(())
    }

    fn supports_family(&self, use_ipv4: bool) -> bool {
        self.public_ip.is_ipv4() == use_ipv4
    }

    async fn allocate_conn(
        &self,
        use_ipv4: bool,
        _requested_port: u16,
    ) -> Result<(Arc<dyn Conn + Send + Sync>, SocketAddr), turn::Error> {
        if !self.supports_family(use_ipv4) {
            return Err(turn::Error::ErrInvalidRequestedFamilyValue);
        }
        let any: IpAddr = if use_ipv4 {
            Ipv4Addr::UNSPECIFIED.into()
        } else {
            Ipv6Addr::UNSPECIFIED.into()
        };
        let (first, last) = (*self.ports.start(), *self.ports.end());
        let span = u32::from(last - first) + 1;
        let start = rand_core::RngCore::next_u32(&mut rand_core::OsRng) % span;
        // Every port of the range at most once, from a random place.
        for step in 0..span {
            let port = first + u16::try_from((start + step) % span).unwrap_or(0);
            if let Ok(socket) = UdpSocket::bind(SocketAddr::new(any, port)).await {
                let relay = SocketAddr::new(self.public_ip, port);
                let conn: Arc<dyn Conn + Send + Sync> = Arc::new(PublicOnly {
                    socket,
                    own: self.public_ip,
                    sfu_port: self.sfu_port,
                    allow_private: self.allow_private,
                });
                return Ok((conn, relay));
            }
        }
        Err(turn::Error::ErrMaxRetriesExceeded)
    }
}

/// A relay socket that neither sends to nor accepts from a private address or this server.
struct PublicOnly {
    socket: UdpSocket,
    own: IpAddr,
    sfu_port: Option<u16>,
    allow_private: bool,
}

impl PublicOnly {
    fn refused(&self, address: SocketAddr) -> bool {
        refuses(address, self.own, self.sfu_port, self.allow_private)
    }
}

/// A relay never reaches private addresses or this server's own address (services the firewall keeps from the
/// internet, and its own relay ports), unless the instance is on a LAN (`allow_private`). The one exception is this
/// server's SFU port: a device that can only use TURN reaches the SFU through it.
pub fn refuses(
    address: SocketAddr,
    own: IpAddr,
    sfu_port: Option<u16>,
    allow_private: bool,
) -> bool {
    if address.ip() == own && sfu_port == Some(address.port()) {
        return false;
    }
    !allow_private && (is_private(address.ip()) || address.ip() == own)
}

#[async_trait::async_trait]
impl Conn for PublicOnly {
    async fn connect(&self, address: SocketAddr) -> webrtc_util::Result<()> {
        if self.refused(address) {
            return Err(webrtc_util::Error::Other(
                "TURN does not relay to private addresses".into(),
            ));
        }
        Ok(self.socket.connect(address).await?)
    }

    async fn recv(&self, buf: &mut [u8]) -> webrtc_util::Result<usize> {
        Ok(self.socket.recv(buf).await?)
    }

    async fn recv_from(&self, buf: &mut [u8]) -> webrtc_util::Result<(usize, SocketAddr)> {
        loop {
            let (size, from) = self.socket.recv_from(buf).await?;
            if !self.refused(from) {
                return Ok((size, from));
            }
        }
    }

    async fn send(&self, buf: &[u8]) -> webrtc_util::Result<usize> {
        Ok(self.socket.send(buf).await?)
    }

    async fn send_to(&self, buf: &[u8], target: SocketAddr) -> webrtc_util::Result<usize> {
        if self.refused(target) {
            // Dropped, as a lost UDP packet would be.
            return Ok(buf.len());
        }
        Ok(self.socket.send_to(buf, target).await?)
    }

    fn local_addr(&self) -> webrtc_util::Result<SocketAddr> {
        Ok(self.socket.local_addr()?)
    }

    fn remote_addr(&self) -> Option<SocketAddr> {
        self.socket.peer_addr().ok()
    }

    async fn close(&self) -> webrtc_util::Result<()> {
        Ok(())
    }

    fn as_any(&self) -> &(dyn std::any::Any + Send + Sync) {
        self
    }
}

/// Where the TURN listener binds: every address of the family of the address devices reach it at.
#[must_use]
pub fn listen_address(public_ip: IpAddr, port: u16) -> SocketAddr {
    let any: IpAddr = if public_ip.is_ipv4() {
        Ipv4Addr::UNSPECIFIED.into()
    } else {
        Ipv6Addr::UNSPECIFIED.into()
    };
    SocketAddr::new(any, port)
}

/// The TURN listener of this server, bound before it runs.
pub struct TurnListener {
    socket: Arc<UdpSocket>,
    relays: Relays,
    secret: [u8; 32],
}

impl TurnListener {
    /// Binds UDP `turn_port` on every address. `None` when the settings do not ask for the built-in server.
    pub async fn bind(
        settings: &CallSettings,
        app_key: &[u8; 32],
    ) -> std::io::Result<Option<Self>> {
        if !settings.enabled || settings.turn_mode != TurnMode::Builtin {
            return Ok(None);
        }
        let public_ip = settings
            .public_ip
            .or_else(detect_public_ip)
            .ok_or_else(|| {
                std::io::Error::other("no address for TURN relays: set ORBIT_CALLS_PUBLIC_IP")
            })?;
        let socket = UdpSocket::bind(listen_address(public_ip, settings.turn_port)).await?;
        Ok(Some(Self {
            socket: Arc::new(socket),
            relays: Relays {
                public_ip,
                ports: settings.relay_ports.clone(),
                allow_private: settings.allow_private,
                sfu_port: settings.sfu_enabled.then_some(settings.sfu_port),
            },
            secret: builtin_secret(app_key),
        }))
    }

    pub fn local_addr(&self) -> std::io::Result<SocketAddr> {
        self.socket.local_addr()
    }

    /// Serves until `token` is cancelled.
    pub async fn run(self, token: CancellationToken) -> Result<(), String> {
        let server = Server::new(ServerConfig {
            conn_configs: vec![ConnConfig {
                conn: self.socket,
                relay_addr_generator: Box::new(self.relays),
            }],
            realm: REALM.to_owned(),
            auth_handler: Arc::new(RestAuth {
                secret: self.secret,
            }),
            channel_bind_timeout: std::time::Duration::from_secs(0),
            alloc_close_notify: None,
        })
        .await
        .map_err(|error| error.to_string())?;
        token.cancelled().await;
        server.close().await.map_err(|error| error.to_string())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::calls::settings::{DEFAULT_RELAY_PORTS, DEFAULT_TURN_PORT};

    fn settings(mode: TurnMode) -> CallSettings {
        CallSettings {
            enabled: true,
            p2p_limit: 4,
            route: crate::calls::settings::CallRoute::P2p,
            max_people: 25,
            sfu_port: crate::calls::settings::DEFAULT_SFU_PORT,
            sfu_enabled: true,
            turn_mode: mode,
            turn_urls: vec!["turns:turn.example.com:443".to_owned()],
            turn_secret: Some(crate::secret_box::encrypt_secret(&[7; 32], "shared").unwrap()),
            camera_max_kbps: 2500,
            screen_max_height: 1440,
            screen_max_fps: 30,
            public_ip: Some("203.0.113.7".parse().unwrap()),
            turn_port: DEFAULT_TURN_PORT,
            relay_ports: DEFAULT_RELAY_PORTS,
            allow_private: false,
            locked: Vec::new(),
        }
    }

    #[test]
    fn credentials_match_coturn_format() {
        let user: Id = "01a1dae8-6a9a-76f4-97ed-702f91ad9fcd".parse().unwrap();
        let (username, password) = turn_credentials(b"secret", user, 1_700_000_000, 3600);
        assert_eq!(username, "1700003600:01a1dae8-6a9a-76f4-97ed-702f91ad9fcd");
        // `echo -n "$username" | openssl dgst -sha1 -hmac secret -binary | base64`
        assert_eq!(password, "R/IY3tHIQIyQhDt2KlD0fXG2RgI=");
    }

    #[test]
    fn ice_servers_by_mode() {
        let user = Id::new_v7();
        assert!(ice_servers(&settings(TurnMode::Off), Some(&[7; 32]), user, 1).is_empty());

        let builtin = ice_servers(&settings(TurnMode::Builtin), Some(&[7; 32]), user, 1);
        assert_eq!(builtin[0].urls, ["stun:203.0.113.7:3478"]);
        assert_eq!(builtin[1].urls, ["turn:203.0.113.7:3478?transport=udp"]);
        let (username, password) =
            turn_credentials(&builtin_secret(&[7; 32]), user, 1, CREDENTIAL_TTL_SECS);
        assert_eq!(builtin[1].username.as_deref(), Some(username.as_str()));
        assert_eq!(builtin[1].credential.as_deref(), Some(password.as_str()));
        assert!(ice_servers(&settings(TurnMode::Builtin), None, user, 1).is_empty());

        let external = ice_servers(&settings(TurnMode::External), Some(&[7; 32]), user, 1);
        assert_eq!(external[0].urls, ["turns:turn.example.com:443"]);
        let (_, password) = turn_credentials(b"shared", user, 1, CREDENTIAL_TTL_SECS);
        assert_eq!(external[0].credential.as_deref(), Some(password.as_str()));
    }

    #[test]
    fn private_addresses() {
        for private in [
            "10.0.0.1",
            "192.168.1.1",
            "172.16.0.1",
            "127.0.0.1",
            "169.254.1.1",
            "100.64.0.1",
            "0.0.0.0",
            "::1",
            "fd00::1",
            "fe80::1",
            "::ffff:10.0.0.1",
        ] {
            assert!(is_private(private.parse().unwrap()), "{private}");
        }
        for public in [
            "203.0.112.1",
            "8.8.8.8",
            "2001:4860:4860::8888",
            "::ffff:8.8.8.8",
        ] {
            assert!(!is_private(public.parse().unwrap()), "{public}");
        }
    }

    #[test]
    fn credentials_outlast_a_long_call() {
        // Browsers refresh their TURN allocation with the same credentials for the whole call.
        let user = Id::new_v7();
        let servers = ice_servers(&settings(TurnMode::Builtin), Some(&[7; 32]), user, 1_000);
        let expiry: u64 = servers[1]
            .username
            .as_deref()
            .unwrap()
            .split(':')
            .next()
            .unwrap()
            .parse()
            .unwrap();
        assert_eq!(expiry, 1_000 + 86_400);
    }

    #[test]
    fn relays_refuse_the_servers_own_address() {
        let own: IpAddr = "203.0.113.7".parse().unwrap();
        assert!(refuses("203.0.113.7:22".parse().unwrap(), own, None, false));
        assert!(refuses("10.0.0.1:5000".parse().unwrap(), own, None, false));
        assert!(!refuses("8.8.8.8:5000".parse().unwrap(), own, None, false));
        assert!(!refuses("10.0.0.1:5000".parse().unwrap(), own, None, true));
    }

    #[test]
    fn rest_auth_checks_expiry_and_password() {
        let auth = RestAuth { secret: [3; 32] };
        let source: SocketAddr = "203.0.113.9:5000".parse().unwrap();
        let now = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_secs();
        let (username, password) = turn_credentials(&[3; 32], Id::new_v7(), now, 60);
        assert_eq!(
            auth.auth_handle(&username, REALM, source).unwrap(),
            generate_auth_key(&username, REALM, &password)
        );
        let (expired, _) = turn_credentials(&[3; 32], Id::new_v7(), now - 120, 60);
        assert!(auth.auth_handle(&expired, REALM, source).is_err());
        assert!(auth.auth_handle("nobody", REALM, source).is_err());
    }
}
