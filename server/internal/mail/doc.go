// Package mail holds the mail rules that need no database or HTTP code: address rules, MIME parsing, the SPF, DKIM
// and DMARC checks, DKIM signing and keys, message building, the sanitized HTML view document, DSN bounces and the
// vacation rules. The inbound SMTP session, provider intake and provider events are the sub-packages smtp,
// inbound and events.
//
// The outputs are byte-identical to the outputs of Orbit 0.5.1 where they are stored or sent (part ids, body text,
// AuthOutcome JSON, Authentication-Results, DKIM-Signature, sanitized HTML, built messages). Each area has a
// golden test (*_golden_test.go) over testdata/<area>; the regenerate command is at the top of each test file.
//
// The MIME parser (internal/mimeparse) follows mail-parser 0.11.9, so part ids match the stored ones. The SPF,
// DKIM and DMARC checks follow mail-auth 0.13.3 with their own DNS client. The message builder
// (internal/mailbuild) follows mail-builder 1.0.0. The HTML sanitizer (internal/sanitize) follows ammonia 4.2.4,
// on a patched copy of x/net/html that builds the same tree as html5ever. internal/serdejson reads request
// bodies as serde_json does, so the same bodies are accepted and refused.
package mail
