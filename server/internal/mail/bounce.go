package mail

// Bounce return paths and delivery status notifications (RFC 3464).
//
// The envelope sender of each outgoing recipient is `bounce+{token}@domain`. The token is the recipient id and a
// truncated HMAC, so a bounce can be matched to its recipient without a lookup table and cannot be forged.

import (
	"crypto/hmac"
	"crypto/sha256"
	"hash"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail/internal/mimeparse"
)

const (
	bouncePrefix   = "bounce+"
	bounceMacLen   = 10
	bounceIDLen    = 16
	bounceAlphabet = "abcdefghijklmnopqrstuvwxyz234567"
)

func bounceMac(recipientID *[16]byte, key *[32]byte) hash.Hash {
	mac := hmac.New(sha256.New, key[:])
	mac.Write([]byte("orbit-bounce-v1"))
	mac.Write(recipientID[:])
	return mac
}

func bounceBase32Encode(bytes []byte) string {
	var out strings.Builder
	var buffer uint32
	bits := 0
	for _, b := range bytes {
		buffer = buffer<<8 | uint32(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			out.WriteByte(bounceAlphabet[(buffer>>bits)&31])
		}
		buffer &= 1<<bits - 1
	}
	if bits > 0 {
		out.WriteByte(bounceAlphabet[(buffer<<(5-bits))&31])
	}
	return out.String()
}

// bounceBase32Decode decodes lowercase RFC 4648 base32 without padding; false for other characters or non-zero
// spare bits.
func bounceBase32Decode(text string) ([]byte, bool) {
	out := make([]byte, 0, len(text)*5/8)
	var buffer uint32
	bits := 0
	for i := 0; i < len(text); i++ {
		value := strings.IndexByte(bounceAlphabet, text[i])
		if value < 0 {
			return nil, false
		}
		buffer = buffer<<5 | uint32(value)
		bits += 5
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(buffer>>bits))
			buffer &= 1<<bits - 1
		}
	}
	return out, buffer == 0
}

// BounceLocalPart is the local part of the return path for one recipient: `bounce+{base32(id ‖ hmac10)}`,
// lowercase, no padding.
func BounceLocalPart(recipientID [16]byte, key [32]byte) string {
	tag := bounceMac(&recipientID, &key).Sum(nil)
	raw := make([]byte, 0, bounceIDLen+bounceMacLen)
	raw = append(raw, recipientID[:]...)
	raw = append(raw, tag[:bounceMacLen]...)
	return bouncePrefix + bounceBase32Encode(raw)
}

// ParseBounceLocalPart reads a bounce local part (ASCII case-insensitive) and returns the recipient id when the
// MAC matches.
func ParseBounceLocalPart(local string, key [32]byte) ([16]byte, bool) {
	token, ok := strings.CutPrefix(parseASCIILower(local), bouncePrefix)
	if !ok {
		return [16]byte{}, false
	}
	raw, ok := bounceBase32Decode(token)
	if !ok || len(raw) != bounceIDLen+bounceMacLen {
		return [16]byte{}, false
	}
	var id [16]byte
	copy(id[:], raw[:bounceIDLen])
	expected := bounceMac(&id, &key).Sum(nil)
	if !hmac.Equal(expected[:bounceMacLen], raw[bounceIDLen:]) {
		return [16]byte{}, false
	}
	return id, true
}

// DsnAction is the Action field of one DSN recipient.
type DsnAction int

const (
	DsnFailed DsnAction = iota
	DsnDelayed
	DsnDelivered
	DsnOther
)

// DsnRecipient is the result for one recipient of a DSN.
type DsnRecipient struct {
	// Address is Final-Recipient, lower case, without its address type and `<>`.
	Address string
	// Original is Original-Recipient (the address as sent, before an alias expanded it), in the same form.
	Original *string
	Action   DsnAction
	Status   string
	// Diagnostic is Diagnostic-Code, when not empty.
	Diagnostic *string
}

// IsHard is true for a permanent failure status (`5.x.x`).
func IsHard(status string) bool {
	return strings.HasPrefix(strings.TrimSpace(status), "5.")
}

// ParseDsn parses a `multipart/report; report-type=delivery-status` message. It returns the per-recipient results,
// or false when the message is not a delivery status notification.
func ParseDsn(raw []byte) ([]DsnRecipient, bool) {
	message := mimeparse.Parse(raw)
	if message == nil || len(message.Parts) == 0 {
		return nil, false
	}
	contentType := message.Parts[0].ContentType()
	if contentType == nil || parseASCIILower(contentType.CType) != "multipart" ||
		contentType.CSubtype == nil || parseASCIILower(*contentType.CSubtype) != "report" {
		return nil, false
	}
	if reportType, ok := contentType.Attribute("report-type"); !ok || parseASCIILower(reportType) != "delivery-status" {
		return nil, false
	}
	var statusPart *mimeparse.Part
	for i := range message.Parts {
		ct := message.Parts[i].ContentType()
		if ct != nil && parseASCIILower(ct.CType) == "message" && ct.CSubtype != nil &&
			parseASCIILower(*ct.CSubtype) == "delivery-status" {
			statusPart = &message.Parts[i]
			break
		}
	}
	if statusPart == nil {
		return nil, false
	}
	var body []byte
	switch statusPart.Body.Kind {
	case mimeparse.BodyText, mimeparse.BodyHTML:
		body = []byte(statusPart.Body.Text)
	case mimeparse.BodyBinary, mimeparse.BodyInlineBinary:
		body = statusPart.Body.Bytes
	default:
		return nil, false
	}
	var recipients []DsnRecipient
	// Group 0 is the per-message block; every later group describes one recipient.
	groups := dsnGroups(mimeparse.Lossy(body))
	for _, group := range groups[min(1, len(groups)):] {
		value, ok := dsnField(group, "final-recipient")
		if !ok {
			continue
		}
		address, ok := dsnRecipient(value)
		if !ok {
			continue
		}
		recipient := DsnRecipient{Address: address, Action: DsnOther}
		if value, ok := dsnField(group, "original-recipient"); ok {
			if original, ok := dsnRecipient(value); ok {
				recipient.Original = &original
			}
		}
		action, _ := dsnField(group, "action")
		switch parseASCIILower(action) {
		case "failed":
			recipient.Action = DsnFailed
		case "delayed":
			recipient.Action = DsnDelayed
		case "delivered":
			recipient.Action = DsnDelivered
		}
		recipient.Status, _ = dsnField(group, "status")
		if diagnostic, ok := dsnField(group, "diagnostic-code"); ok && diagnostic != "" {
			recipient.Diagnostic = &diagnostic
		}
		recipients = append(recipients, recipient)
	}
	return recipients, len(recipients) > 0
}

// dsnRecipient is an address field of a DSN (`rfc822; <Ann@Example.org>`): without the address type and the
// angle brackets, lower case; false when empty.
func dsnRecipient(value string) (string, bool) {
	if _, rest, ok := strings.Cut(value, ";"); ok {
		value = rest
	}
	value = strings.TrimSpace(value)
	value = strings.TrimRight(strings.TrimLeft(value, "<"), ">")
	address := parseASCIILower(strings.TrimSpace(value))
	return address, address != ""
}

type dsnFieldValue struct{ name, value string }

// dsnGroups splits header-like text into blank-line separated groups of unfolded (lowercase name, value) fields.
func dsnGroups(text string) [][]dsnFieldValue {
	var groups [][]dsnFieldValue
	var current []dsnFieldValue
	for _, line := range rustLines(text) {
		switch {
		case strings.TrimSpace(line) == "":
			if len(current) > 0 {
				groups = append(groups, current)
				current = nil
			}
		case strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t"):
			if len(current) > 0 {
				last := &current[len(current)-1]
				last.value += " " + strings.TrimSpace(line)
			}
		default:
			if name, value, ok := strings.Cut(line, ":"); ok {
				current = append(current, dsnFieldValue{parseASCIILower(strings.TrimSpace(name)), strings.TrimSpace(value)})
			}
		}
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups
}

func dsnField(group []dsnFieldValue, name string) (string, bool) {
	for _, field := range group {
		if field.name == name {
			return field.value, true
		}
	}
	return "", false
}

// rustLines is str::lines: split after each '\n', then drop that '\n' and a '\r' before it.
func rustLines(text string) []string {
	var lines []string
	for text != "" {
		line, rest, found := strings.Cut(text, "\n")
		if found {
			line = strings.TrimSuffix(line, "\r")
		}
		lines = append(lines, line)
		text = rest
	}
	return lines
}
