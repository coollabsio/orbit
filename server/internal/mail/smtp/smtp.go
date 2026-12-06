// Package smtp is the inbound SMTP session: a state machine over a net.Conn, with the limits of spec §4.5.
//
// The session knows no database. It asks a SessionHandler about each recipient and hands it the finished message;
// the server's listener implements the handler. Every reply text lives in Reply. The listener's network pieces are
// here too: the reloadable TLS acceptor, PROXY v2 and the connection limits.
package smtp

import (
	"context"
	"fmt"
	"net"
	"net/netip"
)

// Reply is one SMTP reply: `code enhanced text`. An empty Enhanced writes no enhanced status code (RFC 2034 leaves
// it out of the greeting, the EHLO answer and `354`).
type Reply struct {
	Code     uint16
	Enhanced string
	Text     string
}

// Replies of spec §9 (and the plan's quota deviation), the session rules (spec §4.5) and the protocol.
var (
	ReplyUserUnknown            = Reply{550, "5.1.1", "No such recipient here"}
	ReplyRelayDenied            = Reply{554, "5.7.1", "Relay access denied"}
	ReplyTooManyRecipients      = Reply{452, "4.5.3", "Too many recipients"}
	ReplyNullSenderOneRecipient = Reply{452, "4.5.3", "A null sender message takes one recipient"}
	ReplyTooManyFailures        = Reply{421, "4.7.0", "Too many refused recipients, closing connection"}
	ReplyMessageTooBig          = Reply{552, "5.3.4", "Message too big"}
	ReplyLineTooLong            = Reply{552, "5.3.4", "Message line too long"}
	ReplyBareNewline            = Reply{550, "5.6.0", "Bare CR or LF is not allowed, use CRLF"}
	ReplyStartTlsPipelined      = Reply{554, "5.5.1", "Data sent before the TLS handshake, closing connection"}
	ReplyDnsTemporary           = Reply{451, "4.4.3", "Temporary DNS error while checking the sender, try again later"}
	ReplyStorageTemporary       = Reply{451, "4.3.0", "Temporary error while storing the message, try again later"}
	ReplyQuotaExceeded          = Reply{452, "4.2.2", "Workspace storage is full"}
	ReplyDomainUnavailable      = Reply{550, "5.7.1", "Mail for this domain is not accepted"}
	ReplyMailboxSuspended       = Reply{550, "5.2.1", "Mailbox is disabled"}
	ReplyBadFromHeader          = Reply{550, "5.7.1", "The message must have exactly one From header (RFC 5322)"}
	ReplyShuttingDown           = Reply{421, "4.3.2", "Server shutting down, try again later"}

	ReplyEarlyTalker    = Reply{554, "5.5.0", "Data sent before the greeting, closing connection"}
	ReplyCommandTooLong = Reply{500, "5.5.2", "Command line too long"}
	ReplyTimeout        = Reply{421, "4.4.2", "Timeout, closing connection"}

	ReplyOK                   = Reply{250, "2.0.0", "OK"}
	ReplySenderOK             = Reply{250, "2.1.0", "Sender OK"}
	ReplyRecipientOK          = Reply{250, "2.1.5", "Recipient OK"}
	ReplyStartData            = Reply{354, "", "End data with <CR><LF>.<CR><LF>"}
	ReplyMessageAccepted      = Reply{250, "2.0.0", "Message accepted"}
	ReplyBye                  = Reply{221, "2.0.0", "Bye"}
	ReplyReadyForTls          = Reply{220, "2.0.0", "Ready to start TLS"}
	ReplyCannotVrfy           = Reply{252, "2.1.5", "Cannot verify the user"}
	ReplyEhloFirst            = Reply{503, "5.5.1", "Send EHLO first"}
	ReplyNestedMail           = Reply{503, "5.5.1", "Sender already given"}
	ReplyMailFirst            = Reply{503, "5.5.1", "Send MAIL first"}
	ReplyNoRecipients         = Reply{503, "5.5.1", "No valid recipients"}
	ReplyNotImplemented       = Reply{502, "5.5.1", "Command not implemented"}
	ReplyUnknownCommand       = Reply{500, "5.5.1", "Unknown command"}
	ReplySyntaxError          = Reply{501, "5.5.4", "Syntax error"}
	ReplyBadSender            = Reply{501, "5.1.7", "Bad sender address syntax"}
	ReplyBadRecipient         = Reply{501, "5.1.3", "Bad recipient address syntax"}
	ReplyUnsupportedParameter = Reply{555, "5.5.4", "Parameter not supported"}
)

// String formats the reply line without CRLF.
func (r Reply) String() string {
	if r.Enhanced == "" {
		return fmt.Sprintf("%d %s", r.Code, r.Text)
	}
	return fmt.Sprintf("%d %s %s", r.Code, r.Enhanced, r.Text)
}

// WriteTo appends the reply line with CRLF.
func (r Reply) WriteTo(out []byte) []byte {
	return append(append(out, r.String()...), '\r', '\n')
}

// TlsInfo is the negotiated TLS parameters, recorded with the message (JSON as `{"version":…,"cipher":…}`).
type TlsInfo struct {
	Version string `json:"version"`
	Cipher  string `json:"cipher"`
}

// SessionContext is what the handler knows about the client.
type SessionContext struct {
	PeerIP netip.Addr
	// Helo is the name from the last EHLO/HELO; reset by STARTTLS.
	Helo *string
	Tls  *TlsInfo
}

// AcceptedRecipient is a recipient the handler accepted. The ids are opaque to this package; the server maps them.
type AcceptedRecipient struct {
	AddressID   string
	WorkspaceID string
	// Rcpt is the forward-path as the client sent it.
	Rcpt string
}

// Envelope is one mail transaction.
type Envelope struct {
	// MailFrom is nil for the null sender `<>`.
	MailFrom   *string
	Recipients []AcceptedRecipient
	// DeclaredSize is `SIZE=` from MAIL FROM, when given.
	DeclaredSize *uint64
}

// RcptDecision answers one RCPT TO: Recipient set to accept, else Reply refuses.
type RcptDecision struct {
	Recipient *AcceptedRecipient
	Reply     Reply
}

// AcceptRcpt accepts a recipient.
func AcceptRcpt(r AcceptedRecipient) RcptDecision { return RcptDecision{Recipient: &r} }

// RejectRcpt refuses a recipient with reply.
func RejectRcpt(reply Reply) RcptDecision { return RcptDecision{Reply: reply} }

// DataDecision answers a complete message: Rejected false means stored, else Reply refuses it.
type DataDecision struct {
	Rejected bool
	Reply    Reply
}

// DataAccepted means the message is stored durably.
var DataAccepted = DataDecision{}

// RejectData refuses a message with reply.
func RejectData(reply Reply) DataDecision { return DataDecision{Rejected: true, Reply: reply} }

// SessionHandler is the server side of a session: recipient lookup and message intake. The context it gets is
// never cancelled by a server shutdown: a running call completes, as in Orbit 0.5.1.
type SessionHandler interface {
	// Rcpt decides one RCPT TO. rcpt is the raw forward-path between `<` and `>` (source routes, quotes and `%`
	// included), so the handler's address rules see exactly what the client sent.
	Rcpt(ctx context.Context, sc *SessionContext, rcpt string) RcptDecision
	// Data takes a complete message (dot-unstuffed, CRLF line ends). Accept only once it is stored durably.
	Data(ctx context.Context, sc *SessionContext, envelope *Envelope, raw []byte) DataDecision
}

// StartTls is the TLS upgrade behind STARTTLS. TlsAcceptorHandle implements it; STARTTLS is advertised only when
// RunSession gets a non-nil one. Accept runs the server handshake on conn, within conn's deadline.
type StartTls interface {
	Accept(conn net.Conn) (net.Conn, TlsInfo, error)
}

// SessionError is why a session ended abnormally. Protocol endings (QUIT, timeouts, refusals, shutdown) return nil.
type SessionError struct {
	// Tls is true for a failed TLS handshake, false for a connection error.
	Tls bool
	Err error
}

func (e *SessionError) Error() string {
	if e.Tls {
		return "TLS handshake failed: " + e.Err.Error()
	}
	return "connection error: " + e.Err.Error()
}

func (e *SessionError) Unwrap() error { return e.Err }
