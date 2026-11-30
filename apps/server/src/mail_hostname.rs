//! The mail server's host name: the MX target of every domain, the EHLO and greeting name, and the name the
//! listener's certificate covers. `ORBIT_MAIL_HOSTNAME` wins; else the name saved in Admin → Mail, which each
//! server reloads every 60 s, so a cluster takes a new name within a minute.

use std::sync::{Arc, RwLock};

use crate::repositories::mail::{MailError, MailRepository};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum HostnameSource {
    Environment,
    Settings,
    None,
}

/// One per server, shared by every part that needs the name.
#[derive(Clone, Debug, Default)]
pub struct MailHostname(Arc<Inner>);

#[derive(Debug, Default)]
struct Inner {
    environment: Option<String>,
    saved: RwLock<Option<String>>,
    /// The greeting name while no host name is set: the public origin's host.
    fallback: String,
}

impl MailHostname {
    #[must_use]
    pub fn new(environment: Option<String>, public_origin: &str) -> Self {
        let fallback = public_origin
            .split_once("://")
            .map_or(public_origin, |(_, rest)| rest)
            .split([':', '/'])
            .next()
            .filter(|host| !host.is_empty())
            .unwrap_or("localhost")
            .to_owned();
        Self(Arc::new(Inner {
            environment: environment.filter(|host| !host.is_empty()),
            saved: RwLock::default(),
            fallback,
        }))
    }

    #[must_use]
    pub fn get(&self) -> Option<String> {
        self.0.environment.clone().or_else(|| {
            self.0
                .saved
                .read()
                .unwrap_or_else(std::sync::PoisonError::into_inner)
                .clone()
        })
    }

    #[must_use]
    pub fn source(&self) -> HostnameSource {
        if self.0.environment.is_some() {
            HostnameSource::Environment
        } else if self.get().is_some() {
            HostnameSource::Settings
        } else {
            HostnameSource::None
        }
    }

    /// The name the listener and provider intake greet with: the host name, else the public origin's host.
    #[must_use]
    pub fn greeting(&self) -> String {
        self.get().unwrap_or_else(|| self.0.fallback.clone())
    }

    pub fn set_saved(&self, hostname: Option<String>) {
        *self
            .0
            .saved
            .write()
            .unwrap_or_else(std::sync::PoisonError::into_inner) = hostname;
    }

    pub async fn refresh(&self, mail: &MailRepository) -> Result<(), MailError> {
        if self.0.environment.is_none() {
            self.set_saved(mail.saved_mail_hostname().await?);
        }
        Ok(())
    }
}

/// A fixed name, as `ORBIT_MAIL_HOSTNAME` gives it.
impl From<Option<String>> for MailHostname {
    fn from(hostname: Option<String>) -> Self {
        Self::new(hostname, "")
    }
}

impl From<String> for MailHostname {
    fn from(hostname: String) -> Self {
        Self::new(Some(hostname), "")
    }
}

/// A host name an admin typed, lower-cased: 2 or more labels of 1–63 characters `a–z 0–9 -` that do not start
/// or end with `-`, 253 characters at most.
#[must_use]
pub fn parse_hostname(value: &str) -> Option<String> {
    let host = value.trim().trim_end_matches('.').to_ascii_lowercase();
    let labels: Vec<&str> = host.split('.').collect();
    let valid = host.len() <= 253
        && labels.len() >= 2
        && labels.iter().all(|label| {
            (1..=63).contains(&label.len())
                && !label.starts_with('-')
                && !label.ends_with('-')
                && label
                    .bytes()
                    .all(|byte| byte.is_ascii_lowercase() || byte.is_ascii_digit() || byte == b'-')
        });
    valid.then_some(host)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_typed_host_name_is_checked_and_lower_cased() {
        assert_eq!(
            parse_hostname(" MX.Example.com. ").as_deref(),
            Some("mx.example.com")
        );
        for bad in [
            "",
            "localhost",
            "-mx.example.com",
            "mx_1.example.com",
            "mx..example.com",
        ] {
            assert_eq!(parse_hostname(bad), None, "{bad}");
        }
        assert_eq!(parse_hostname(&format!("{}.com", "a".repeat(64))), None);
    }

    #[test]
    fn the_variable_wins_and_the_origin_host_is_the_greeting_fallback() {
        let saved = MailHostname::new(None, "https://orbit.example.com:8443/app");
        assert_eq!(saved.greeting(), "orbit.example.com");
        assert_eq!(saved.source(), HostnameSource::None);
        saved.set_saved(Some("mx.example.com".to_owned()));
        assert_eq!(saved.get().as_deref(), Some("mx.example.com"));
        assert_eq!(saved.source(), HostnameSource::Settings);

        let environment = MailHostname::new(Some("mx.env.com".to_owned()), "");
        environment.set_saved(Some("mx.example.com".to_owned()));
        assert_eq!(environment.get().as_deref(), Some("mx.env.com"));
        assert_eq!(environment.source(), HostnameSource::Environment);
    }
}
