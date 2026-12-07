package session

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"io"

	"golang.org/x/crypto/hkdf"

	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// Socket tickets let a WebSocket that cannot send the session (a native app's WebView) open
// the co-editing socket of one document. A ticket is base64url (no padding) of `session id (36 ASCII bytes) ||
// expiry (i64 Unix ms, big-endian) || HMAC-SHA256`, keyed by a subkey of the app key; the HMAC also covers the
// document kind and id. The session is still checked when the ticket is used.

// TicketLifetimeMillis is how long a ticket stays valid after it is issued.
const TicketLifetimeMillis = 60_000

const (
	ticketIDLen      = 36
	ticketPayloadLen = ticketIDLen + 8
	ticketLen        = ticketPayloadLen + 32
)

// DocKind is what a collaborative document belongs to (snake_case in JSON).
type DocKind string

const (
	DocPage DocKind = "page"
	DocTask DocKind = "task"
)

// SocketTickets issues and verifies socket tickets.
type SocketTickets struct{ key []byte }

// NewSocketTickets derives the ticket key from the app key.
func NewSocketTickets(appKey *[32]byte) SocketTickets {
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, appKey[:], nil, []byte("orbit socket ticket v1")), key); err != nil {
		panic(err)
	}
	return SocketTickets{key: key}
}

// Issue is a ticket for sessionID to open the document until expiresAt.
func (t SocketTickets) Issue(sessionID id.ID, kind DocKind, docID id.ID, expiresAt timestamp.Millis) string {
	ticket := make([]byte, 0, ticketLen)
	ticket = append(ticket, sessionID.String()...)
	ticket = binary.BigEndian.AppendUint64(ticket, uint64(expiresAt.Int64()))
	ticket = append(ticket, t.mac(ticket, kind, docID)...)
	return base64.RawURLEncoding.EncodeToString(ticket)
}

// Verify is the session of a ticket this server signed for the document that has not expired at now.
func (t SocketTickets) Verify(ticket string, kind DocKind, docID id.ID, now timestamp.Millis) (id.ID, bool) {
	bytes, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil || len(bytes) != ticketLen {
		return id.ID{}, false
	}
	payload, signature := bytes[:ticketPayloadLen], bytes[ticketPayloadLen:]
	if !hmac.Equal(t.mac(payload, kind, docID), signature) {
		return id.ID{}, false
	}
	expiresAt := int64(binary.BigEndian.Uint64(payload[ticketIDLen:]))
	if now.Int64() >= expiresAt {
		return id.ID{}, false
	}
	sessionID, err := id.Parse(string(payload[:ticketIDLen]))
	return sessionID, err == nil
}

func (t SocketTickets) mac(payload []byte, kind DocKind, docID id.ID) []byte {
	mac := hmac.New(sha256.New, t.key)
	mac.Write(payload)
	if kind == DocPage {
		mac.Write([]byte("p"))
	} else {
		mac.Write([]byte("t"))
	}
	mac.Write([]byte(docID.String()))
	return mac.Sum(nil)
}
