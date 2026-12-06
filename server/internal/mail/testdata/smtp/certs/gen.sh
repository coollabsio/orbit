#!/usr/bin/env bash
# Regenerates the certificate fixtures of the smtp golden corpus (then rerun the golden binary).
set -euo pipefail
cd "$(dirname "$0")"
rm -f *.pem
days="-not_before 20250101000000Z -not_after 20300101000000Z"
self() { # name key subj [ext...]
  local name=$1 key=$2 subj=$3; shift 3
  local exts=()
  for e in "$@"; do exts+=(-addext "$e"); done
  openssl req -x509 -new -key "$key" -subj "$subj" $days -out "$name.pem" -nodes "${exts[@]}" 2>/dev/null \
    || openssl req -x509 -new -key "$key" -subj "$subj" -days 1800 -out "$name.pem" -nodes "${exts[@]}"
}
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out p256.key.pem
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-384 -out p384.key.pem
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-521 -out p521.key.pem
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out rsa2048.key.pem
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:1024 -out rsa1024.key.pem
openssl genpkey -algorithm ED25519 -out ed25519.key.pem
openssl ec -in p256.key.pem -out p256.sec1.key.pem 2>/dev/null
openssl rsa -in rsa2048.key.pem -traditional -out rsa2048.pkcs1.key.pem 2>/dev/null
openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out other.key.pem

self san_p256 p256.key.pem "/CN=ignored.example" "subjectAltName=DNS:mx.orbit.test,DNS:Mail.Orbit.Test"
self cn_rsa rsa2048.key.pem "/CN=MX.Orbit.Test"
self wildcard_p384 p384.key.pem "/CN=x" "subjectAltName=DNS:*.orbit.test,DNS:orbit.example"
self ip_only p256.key.pem "/CN=ip.orbit.test" "subjectAltName=IP:192.0.2.1,email:a@orbit.test"
self two_cn p256.key.pem "/CN=one.orbit.test/CN=Two.Orbit.Test"
self no_names p256.key.pem "/O=Orbit"
self ed25519 ed25519.key.pem "/CN=ed.orbit.test" "subjectAltName=DNS:ed.orbit.test"
self p521 p521.key.pem "/CN=p521.orbit.test"
self rsa1024 rsa1024.key.pem "/CN=small.orbit.test"
openssl req -x509 -new -key p256.key.pem -subj "/CN=old.orbit.test" -not_before 20200101000000Z -not_after 20210101000000Z -out expired.pem

# A chain: leaf signed by an intermediate CA.
openssl req -x509 -new -key other.key.pem -subj "/CN=Orbit Test CA" $days -out ca.pem \
  -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=keyCertSign"
leaf() { # name key: an end-entity certificate for leaf.orbit.test and mx.orbit.test, signed by the CA
  openssl req -new -key "$2" -subj "/CN=leaf" -addext "subjectAltName=DNS:leaf.orbit.test,DNS:mx.orbit.test" -out "$1.csr"
  openssl x509 -req -in "$1.csr" -CA ca.pem -CAkey other.key.pem -copy_extensions copy $days -out "$1.pem" 2>/dev/null
  rm "$1.csr"
}
leaf leaf p256.key.pem
leaf rsa_leaf rsa2048.key.pem
cat leaf.pem ca.pem > chain.pem

# Broken PEM files.
printf 'not a certificate\n' > broken_text.pem
printf -- '-----BEGIN CERTIFICATE-----\ngarbage\n-----END CERTIFICATE-----\n' > broken_garbage.pem
printf -- '-----BEGIN CERTIFICATE-----\nMIIB!!!\n-----END CERTIFICATE-----\n' > broken_char.pem
printf -- '-----BEGIN CERTIFICATE-----\nAA==AA==\n-----END CERTIFICATE-----\n' > broken_padding.pem
head -n 3 san_p256.pem > broken_noend.pem
{ printf -- '-----BEGIN CERTIFICATE----\n'; tail -n +2 san_p256.pem; } > broken_start.pem
{ printf -- '-----BEGIN FOO-----\nAAAA\n-----END FOO-----\n'; cat san_p256.pem; } > unknown_then_cert.pem
tr -d '\n' < san_p256.pem | sed 's/-----END/\r-----END/; s/CERTIFICATE-----M/CERTIFICATE-----\rM/' > cr_only.pem
{ cat p256.key.pem; cat san_p256.pem; } > key_then_cert.pem
printf -- '-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n' > key_garbage.pem
