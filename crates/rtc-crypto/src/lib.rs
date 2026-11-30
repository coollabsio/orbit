//! DTLS, SRTP and the hashes of WebRTC for `str0m`, all in Rust: `dimpl` with only its RustCrypto backend, and a
//! certificate from `rcgen` on `ring` (already in Orbit for TLS). No aws-lc, no OpenSSL.
//!
//! Adapted from `str0m-rust-crypto` 0.7.0 (MIT OR Apache-2.0, <https://github.com/algesten/str0m>). The only change:
//! the certificate comes from [`certificate`], because that crate's `rcgen` feature pulls in aws-lc.

#![allow(clippy::collapsible_if)]

mod dtls;
mod sha1;
mod sha256;
mod srtp;

use std::sync::Arc;

use dtls::RustCryptoDtlsProvider;
use rcgen::{CertificateParams, DistinguishedName, DnType, IsCa, KeyPair, PKCS_ECDSA_P256_SHA256};
use sha1::{RustCryptoSha1HmacProvider, RustCryptoSha1Provider};
use sha256::RustCryptoSha256Provider;
use srtp::RustCryptoSrtpProvider;
pub use str0m_proto::crypto::CryptoProvider;
pub use str0m_proto::crypto::dtls::DtlsCert;

/// The crypto of every `Rtc`: pass it to `RtcConfig::set_crypto_provider`.
#[must_use]
pub fn provider() -> Arc<CryptoProvider> {
    static SRTP: RustCryptoSrtpProvider = RustCryptoSrtpProvider;
    static SHA1_HMAC: RustCryptoSha1HmacProvider = RustCryptoSha1HmacProvider;
    static SHA1: RustCryptoSha1Provider = RustCryptoSha1Provider;
    static SHA256: RustCryptoSha256Provider = RustCryptoSha256Provider;
    static DTLS: RustCryptoDtlsProvider = RustCryptoDtlsProvider;
    Arc::new(CryptoProvider {
        srtp_provider: &SRTP,
        sha1_hmac_provider: &SHA1_HMAC,
        sha1_provider: &SHA1,
        sha256_provider: &SHA256,
        dtls_provider: &DTLS,
    })
}

/// A self-signed ECDSA P-256 certificate for DTLS. Make one when the SFU starts and give it to every `Rtc`
/// (`RtcConfig::set_dtls_cert`): browsers only check its fingerprint, which the SDP carries.
pub fn certificate() -> Result<DtlsCert, rcgen::Error> {
    let key_pair = KeyPair::generate_for(&PKCS_ECDSA_P256_SHA256)?;
    let mut params = CertificateParams::new(Vec::<String>::new())?;
    let mut name = DistinguishedName::new();
    name.push(DnType::OrganizationName, "Orbit");
    name.push(DnType::CommonName, "Orbit SFU");
    params.distinguished_name = name;
    params.is_ca = IsCa::NoCa;
    let not_before = time::OffsetDateTime::now_utc();
    params.not_before = not_before;
    params.not_after = not_before + time::Duration::days(365);
    // A serial unique across machines (Firefox refuses repeated serials of one issuer).
    let mut serial = [0u8; 16];
    getrandom(&mut serial);
    params.serial_number = Some(serial.to_vec().into());
    let cert = params.self_signed(&key_pair)?;
    Ok(DtlsCert {
        certificate: cert.der().to_vec(),
        private_key: key_pair.serialize_der(),
    })
}

/// Random bytes from the OS, through `ring` (no extra crate).
fn getrandom(out: &mut [u8]) {
    use ring_rand::SecureRandom;
    ring_rand::SystemRandom::new()
        .fill(out)
        .expect("the OS gives random bytes");
}

mod ring_rand {
    pub use ::ring::rand::{SecureRandom, SystemRandom};
}
