//! The Cloudflare API calls for automatic DNS-01: check the token on the zone, create the TXT record, delete it.
//! The token never goes into an error text: the texts land in `last_error` and on the admin page.

use reqwest::StatusCode;
use serde::Deserialize;
use serde_json::json;

const API: &str = "https://api.cloudflare.com/client/v4";

pub struct Cloudflare {
    http: reqwest::Client,
    base: String,
}

#[derive(Deserialize)]
struct Envelope<T> {
    #[serde(default)]
    errors: Vec<ApiMessage>,
    result: Option<T>,
}

#[derive(Deserialize)]
struct ApiMessage {
    #[serde(default)]
    code: i64,
    #[serde(default)]
    message: String,
}

/// Cloudflare's error codes for a token it does not accept: 9106 for a malformed one (with HTTP 400), 9109 and
/// 10000 for an unknown or expired one.
const TOKEN_REFUSED: [i64; 3] = [9106, 9109, 10000];
/// "Could not route to /zones/…": a zone ID Cloudflare does not know (with HTTP 400).
const ZONE_UNKNOWN: [i64; 2] = [7000, 7003];

#[derive(Deserialize)]
struct Record {
    id: String,
}

impl Cloudflare {
    #[must_use]
    pub fn new(http: reqwest::Client) -> Self {
        Self::with_base(http, API.to_owned())
    }

    /// Tests point the client at a local server.
    #[must_use]
    pub fn with_base(http: reqwest::Client, base: String) -> Self {
        Self {
            base: base.trim_end_matches('/').to_owned(),
            http,
        }
    }

    /// Lists the TXT records at `name`: proves that the token can read the zone's DNS records.
    pub async fn check(&self, token: &str, zone_id: &str, name: &str) -> Result<(), String> {
        let response = self
            .http
            .get(format!("{}/zones/{zone_id}/dns_records", self.base))
            .bearer_auth(token)
            .query(&[("type", "TXT"), ("name", name)])
            .send()
            .await;
        read::<Vec<Record>>(response).await.map(|_| ())
    }

    /// Creates the TXT record and answers its ID.
    pub async fn create_txt(
        &self,
        token: &str,
        zone_id: &str,
        name: &str,
        value: &str,
    ) -> Result<String, String> {
        let response = self
            .http
            .post(format!("{}/zones/{zone_id}/dns_records", self.base))
            .bearer_auth(token)
            .json(&json!({ "type": "TXT", "name": name, "content": value, "ttl": 60 }))
            .send()
            .await;
        let record = read::<Record>(response)
            .await?
            .ok_or_else(|| "Cloudflare did not answer the new record.".to_owned())?;
        if is_cloudflare_id(&record.id) {
            Ok(record.id)
        } else {
            Err("Cloudflare answered a record ID that is not valid.".to_owned())
        }
    }

    /// Deletes the TXT record; one that is gone already counts as deleted.
    pub async fn delete(&self, token: &str, zone_id: &str, record_id: &str) -> Result<(), String> {
        let response = self
            .http
            .delete(format!(
                "{}/zones/{zone_id}/dns_records/{record_id}",
                self.base
            ))
            .bearer_auth(token)
            .send()
            .await;
        match response {
            Ok(response) if response.status() == StatusCode::NOT_FOUND => Ok(()),
            response => read::<serde_json::Value>(response).await.map(|_| ()),
        }
    }
}

/// Cloudflare zone and record IDs: 32 lower-case hex digits. They go into the request path.
#[must_use]
pub fn is_cloudflare_id(value: &str) -> bool {
    value.len() == 32
        && value
            .bytes()
            .all(|byte| byte.is_ascii_digit() || (b'a'..=b'f').contains(&byte))
}

async fn read<T: for<'de> Deserialize<'de>>(
    response: Result<reqwest::Response, reqwest::Error>,
) -> Result<Option<T>, String> {
    let response = response
        .map_err(|error| format!("Cloudflare could not be reached: {}", error.without_url()))?;
    let status = response.status();
    let body = response.text().await.unwrap_or_default();
    if status.is_success() {
        return serde_json::from_str::<Envelope<T>>(&body)
            .map(|envelope| envelope.result)
            .map_err(|_| "Cloudflare sent an answer Orbit cannot read.".to_owned());
    }
    let error = serde_json::from_str::<Envelope<serde_json::Value>>(&body)
        .ok()
        .and_then(|envelope| envelope.errors.into_iter().next());
    let code = error.as_ref().map_or(0, |error| error.code);
    let message = error
        .map(|error| error.message)
        .filter(|message| !message.is_empty());
    Err(match status {
        _ if TOKEN_REFUSED.contains(&code) => {
            "Cloudflare refused the token. It needs Zone → DNS → Edit for this zone.".to_owned()
        }
        _ if ZONE_UNKNOWN.contains(&code) => "Cloudflare does not know this zone ID.".to_owned(),
        StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN => {
            "Cloudflare refused the token. It needs Zone → DNS → Edit for this zone.".to_owned()
        }
        StatusCode::NOT_FOUND => "Cloudflare does not know this zone ID.".to_owned(),
        StatusCode::TOO_MANY_REQUESTS => {
            "Cloudflare limits the requests. Try again in a few minutes.".to_owned()
        }
        _ => match message {
            Some(message) => format!("Cloudflare answered {status}: {message}"),
            None => format!("Cloudflare answered {status}."),
        },
    })
}
