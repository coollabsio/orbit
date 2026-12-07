package inbound

import (
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mail"
)

// Cloudflare Email Routing: an Email Worker (WorkerScript) posts each raw message as the body
// (application/octet-stream), with the envelope in x-orbit-from and x-orbit-to (percent-encoded)
// and x-orbit-signature = hex HMAC-SHA256 of
// "<x-orbit-timestamp>.<x-orbit-from>.<x-orbit-to>.<hex SHA-256 of the body>". The Worker hashes the
// message instead of copying it into base64 and JSON, so a 25 MiB message fits its memory. It runs
// while the sender is still connected: Orbit's {"reject": "…"} becomes message.setReject (a bounce),
// and any other failure throws, which Cloudflare reports to the sender as a temporary failure.
// https://developers.cloudflare.com/email-routing/email-workers/runtime-api/

// WorkerScript is the Email Worker the admin pastes into Cloudflare, with the Worker variables
// ORBIT_WEBHOOK_URL and ORBIT_SIGNING_SECRET (a secret). As the consumer of the queue of an Email
// Sending event subscription, its queue handler posts each batch of events (a JSON array of the
// messages' bodies) to ORBIT_EVENTS_URL (/api/v1/mail/events/cloudflare/{route_id}), with
// x-orbit-signature = hex HMAC-SHA256 of "<x-orbit-timestamp>.<body>" keyed with the route's event
// secret ORBIT_EVENT_SECRET (package events); any answer but 2xx retries the batch.
const WorkerScript = `// Orbit mail: forwards each message to Orbit, and the events of the mail Orbit sends.
// Variables: ORBIT_WEBHOOK_URL, and the secret ORBIT_SIGNING_SECRET.
// For sending events: ORBIT_EVENTS_URL, and the secret ORBIT_EVENT_SECRET (ORBIT_SIGNING_SECRET
// when it is not set: a route made from the provider shares its signing secret).
const hex = (bytes) => [...new Uint8Array(bytes)].map((b) => b.toString(16).padStart(2, "0")).join("");

export default {
  async email(message, env) {
    const raw = await new Response(message.raw).arrayBuffer();
    const from = encodeURIComponent(message.from || "");
    const to = encodeURIComponent(message.to || "");
    const timestamp = Math.floor(Date.now() / 1000).toString();
    const digest = hex(await crypto.subtle.digest("SHA-256", raw));
    const key = await crypto.subtle.importKey(
      "raw", new TextEncoder().encode(env.ORBIT_SIGNING_SECRET),
      { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
    const signed = [timestamp, from, to, digest].join(".");
    const signature = hex(await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(signed)));
    const response = await fetch(env.ORBIT_WEBHOOK_URL, {
      method: "POST",
      headers: {
        "content-type": "application/octet-stream",
        "x-orbit-timestamp": timestamp,
        "x-orbit-from": from,
        "x-orbit-to": to,
        "x-orbit-signature": signature,
      },
      body: raw,
    });
    if (response.status === 200) {
      const reply = await response.json().catch(() => ({}));
      if (reply.reject) message.setReject(reply.reject);
      return;
    }
    if (response.status === 413) {
      message.setReject("Message too large");
      return;
    }
    // Anything else (Orbit down, a storage error): a temporary failure, so the sender retries.
    throw new Error("Orbit answered " + response.status);
  },

  async queue(batch, env) {
    const body = JSON.stringify(batch.messages.map((message) => message.body));
    const timestamp = Math.floor(Date.now() / 1000).toString();
    const key = await crypto.subtle.importKey(
      "raw", new TextEncoder().encode(env.ORBIT_EVENT_SECRET || env.ORBIT_SIGNING_SECRET),
      { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
    const signature = hex(await crypto.subtle.sign(
      "HMAC", key, new TextEncoder().encode(timestamp + "." + body)));
    const response = await fetch(env.ORBIT_EVENTS_URL, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        "x-orbit-timestamp": timestamp,
        "x-orbit-signature": signature,
      },
      body,
    });
    // Anything but 2xx: the whole batch is delivered again later.
    if (!response.ok) throw new Error("Orbit answered " + response.status);
  },
};
`

// CloudflareEnvelope is the header values of a Worker request, as sent (nil: the header is missing).
type CloudflareEnvelope struct {
	Timestamp *string
	Signature *string
	// From is the percent-encoded envelope sender (empty for the null sender).
	From *string
	// To is the percent-encoded envelope recipient.
	To *string
}

// percentDecoded percent-decodes value (as encodeURIComponent wrote it); false when a % is not
// followed by two hex digits or the result is not UTF-8.
func percentDecoded(value string) (string, bool) {
	out := make([]byte, 0, len(value))
	for index := 0; index < len(value); {
		if value[index] == '%' {
			if index+3 > len(value) || !utf8.ValidString(value[index+1:index+3]) {
				return "", false
			}
			decoded, ok := hexByte(value[index+1 : index+3])
			if !ok {
				return "", false
			}
			out = append(out, decoded)
			index += 3
		} else {
			out = append(out, value[index])
			index++
		}
	}
	if !utf8.Valid(out) {
		return "", false
	}
	return string(out), true
}

// CloudflareVerifyAndParse checks the signature and the timestamp (seconds), then the size, then
// reads the message (raw is the body).
func CloudflareVerifyAndParse(envelope CloudflareEnvelope, raw, secret []byte, now int64, maxRaw int) (Delivery, error) {
	if envelope.Timestamp == nil || envelope.Signature == nil || envelope.From == nil || envelope.To == nil {
		return Delivery{}, ErrUnauthorized
	}
	timestamp, from, to := *envelope.Timestamp, *envelope.From, *envelope.To
	digest := sha256.Sum256(raw)
	signed := timestamp + "." + from + "." + to + "." + hex.EncodeToString(digest[:])
	if err := VerifyHexHmac(secret, []byte(signed), *envelope.Signature); err != nil {
		return Delivery{}, err
	}
	if err := Fresh(timestamp, now); err != nil {
		return Delivery{}, err
	}
	// after the signature: only a signed request can be the provider's error
	if len(raw) > maxRaw {
		return Delivery{}, ErrTooLarge
	}
	var recipient *string
	if decoded, ok := percentDecoded(to); ok {
		recipient = address(&decoded)
	}
	if recipient == nil {
		return Delivery{}, ErrMalformed("to")
	}
	var mailFrom *string
	if decoded, ok := percentDecoded(from); ok {
		mailFrom = address(&decoded)
	}
	return Delivery{
		Raw:        append([]byte(nil), raw...),
		MailFrom:   mailFrom,
		Recipients: []string{*recipient},
		Spf:        SpfFromHeader(mail.SpfHeaderReceivedSpf),
	}, nil
}
