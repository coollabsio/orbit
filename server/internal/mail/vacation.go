package mail

// When may a vacation auto-reply be sent (RFC 3834 and Orbit's own rules)?

import (
	"slices"
	"strings"

	"github.com/coollabsio/orbit/server/internal/mail/internal/mimeparse"
)

type VacationInput struct {
	// MailFrom is the envelope sender; nil or empty (`<>`) for a bounce.
	MailFrom *string
	// Headers are the message headers as (name, value) pairs.
	Headers [][2]string
	// MailboxAddresses are the normalized addresses of the mailbox that would reply.
	MailboxAddresses         []string
	SenderIsWorkspaceMailbox bool
	InInbox                  bool
	DmarcFailed              bool
	// SenderAuthenticated: the envelope sender is proven (EnvelopeAuthenticated, or a message of this
	// instance): a reply to a forged sender would be backscatter.
	SenderAuthenticated bool
	RepliedWithin7Days  bool
}

// EnvelopeAuthenticated reports whether the envelope sender's domain (MAIL FROM) is authenticated: SPF
// passed for that very domain, or DMARC passed for that very domain as the From domain. Relaxed alignment
// is not enough: a sender who controls child.example.org passes DMARC for it and could forge
// MAIL FROM:<victim@example.org>. Only then may an automatic reply go to the envelope sender.
func EnvelopeAuthenticated(auth AuthOutcome, envelopeDomain string) bool {
	envelope := strings.TrimRight(envelopeDomain, ".")
	same := func(domain *string) bool {
		return domain != nil && vacationEqualFold(strings.TrimRight(*domain, "."), envelope)
	}
	return auth.Spf == VerdictPass && same(auth.SpfDomain) || auth.Dmarc == DmarcVerdictPass && same(auth.AlignedDomain)
}

// VacationAllowed reports whether a vacation reply may be sent for this message.
func VacationAllowed(input VacationInput) bool {
	if input.MailFrom == nil {
		return false
	}
	if sender := strings.TrimSpace(*input.MailFrom); sender == "" || sender == "<>" {
		return false
	}
	for _, value := range vacationHeader(input.Headers, "Auto-Submitted") {
		if !vacationEqualFold(strings.TrimSpace(value), "no") {
			return false
		}
	}
	for _, value := range vacationHeader(input.Headers, "Precedence") {
		switch parseASCIILower(strings.TrimSpace(value)) {
		case "bulk", "list", "junk":
			return false
		}
	}
	if len(vacationHeader(input.Headers, "List-Id")) > 0 || len(vacationHeader(input.Headers, "List-Unsubscribe")) > 0 {
		return false
	}
	if input.SenderIsWorkspaceMailbox || !input.InInbox || input.DmarcFailed || !input.SenderAuthenticated ||
		input.RepliedWithin7Days {
		return false
	}
	for _, name := range []string{"To", "Cc"} {
		for _, value := range vacationHeader(input.Headers, name) {
			for _, addr := range vacationAddresses(name, value) {
				if slices.Contains(input.MailboxAddresses, addr) {
					return true
				}
			}
		}
	}
	return false
}

func vacationHeader(headers [][2]string, name string) []string {
	var values []string
	for _, header := range headers {
		if vacationEqualFold(header[0], name) {
			values = append(values, header[1])
		}
	}
	return values
}

// vacationAddresses returns the normalized addresses in one address header value, parsed the way
// mail-parser parses the header in a message.
func vacationAddresses(name, value string) []string {
	message := mimeparse.Parse([]byte(name + ": " + value + "\r\n\r\n"))
	if message == nil {
		return nil
	}
	headerName, _ := mimeparse.ParseHeaderName(name)
	parsed := message.Header(headerName)
	if parsed == nil || parsed.Kind != mimeparse.ValueAddress {
		return nil
	}
	var out []string
	for _, addr := range parsed.Address.Iter() {
		if addr.Address == nil {
			continue
		}
		if normalized, err := NormalizeAddress(strings.TrimSpace(*addr.Address)); err == nil {
			out = append(out, normalized.String())
		}
	}
	return out
}

// vacationEqualFold is an ASCII case-insensitive comparison.
func vacationEqualFold(a, b string) bool {
	return len(a) == len(b) && parseASCIILower(a) == parseASCIILower(b)
}
