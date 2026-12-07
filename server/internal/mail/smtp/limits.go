package smtp

import "time"

// MaxCommandLine is the longest command line, CRLF included (RFC 5321 §4.5.3.1.4).
const MaxCommandLine = 512

// MaxTextLine is the longest line of message text, CRLF included. RFC 5321 allows 1000; real mail breaks that, so
// Orbit takes 4 KB.
const MaxTextLine = 4096

// TarpitDelay is the pause before each refused recipient answer, so address guessing is slow.
const TarpitDelay = time.Second

// tarpitDelay is TarpitDelay; tests shorten it.
var tarpitDelay = TarpitDelay

// SessionLimits are the limits of one SMTP session (spec §4.5).
type SessionLimits struct {
	// MaxMessageBytes is the largest raw message, after dot-unstuffing, CRLF line ends included. Advertised as SIZE.
	MaxMessageBytes uint64
	MaxRecipients   int
	// MaxFailedRcpt is the refused recipients allowed in one session; the next one ends the session with `421 4.7.0`.
	MaxFailedRcpt int
	// CommandTimeout is the wait for each command (RFC 5321 §4.5.3.2 gives 5 minutes).
	CommandTimeout time.Duration
	// DataTimeout is the wait for each read of message text (RFC 5321 §4.5.3.2 gives 3 minutes for a block, 10 for
	// the end).
	DataTimeout time.Duration
	// SessionTimeout limits the whole session.
	SessionTimeout time.Duration
	// GreetingDelay is the silence asked of the client before the greeting; a client that talks first is refused.
	GreetingDelay time.Duration
}

// DefaultSessionLimits returns the defaults: 50 MiB, 100 recipients, 10 failures, 5/10/30 minutes, 1 s greeting.
func DefaultSessionLimits() SessionLimits {
	return SessionLimits{
		MaxMessageBytes: 52_428_800,
		MaxRecipients:   100,
		MaxFailedRcpt:   10,
		CommandTimeout:  5 * time.Minute,
		DataTimeout:     10 * time.Minute,
		SessionTimeout:  30 * time.Minute,
		GreetingDelay:   time.Second,
	}
}
