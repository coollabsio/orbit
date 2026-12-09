package maildns

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// RecordKind is which record of the setup list (its value is the snake_case name).
type RecordKind string

const (
	RecordKindVerify RecordKind = "verify"
	RecordKindMx     RecordKind = "mx"
	RecordKindDkim   RecordKind = "dkim"
	RecordKindSpf    RecordKind = "spf"
	RecordKindDmarc  RecordKind = "dmarc"
)

// ExpectedRecord is one record an admin publishes for a domain.
type ExpectedRecord struct {
	Kind RecordKind
	// RecordType is TXT or MX.
	RecordType string
	// Name is the full name, without a trailing dot.
	Name string
	// Value is the TXT text, or the MX exchange.
	Value string
	// Priority is set for MX only.
	Priority *uint16
}

// VerifyValue is the TXT value at _orbit-verify.<domain>.
func VerifyValue(token string) string { return "orbit-verify=" + token }

// ExpectedRecords is the records of the setup page. A domain routed to a provider gets the provider's MX hosts;
// otherwise the MX record is listed only when hostname is known ("" for none); in relay mode it names the relay
// instead.
func ExpectedRecords(domain *mailstore.Domain, hostname string) []ExpectedRecord {
	records := []ExpectedRecord{{Kind: RecordKindVerify, RecordType: "TXT", Name: "_orbit-verify." + domain.Name,
		Value: VerifyValue(domain.VerifyToken)}}
	if domain.Provider != nil {
		for index, mx := range domain.Provider.MxHosts {
			// u16::try_from(index).unwrap_or(9) + 1, times 10, in u16 arithmetic.
			step := uint16(9)
			if index <= 0xffff {
				step = uint16(index)
			}
			priority := MxPreference * (step + 1)
			records = append(records, ExpectedRecord{Kind: RecordKindMx, RecordType: "MX", Name: domain.Name,
				Value: host(mx), Priority: &priority})
		}
	} else if hostname != "" {
		priority := MxPreference
		records = append(records, ExpectedRecord{Kind: RecordKindMx, RecordType: "MX", Name: domain.Name,
			Value: host(hostname), Priority: &priority})
	}
	if domain.Dkim != nil {
		records = append(records, ExpectedRecord{Kind: RecordKindDkim, RecordType: "TXT",
			Name:  domain.Dkim.Selector + "._domainkey." + domain.Name,
			Value: "v=DKIM1; k=rsa; p=" + domain.Dkim.PublicKey})
	}
	var route *mailstore.SendRouteKind
	var routeSpf *string
	if domain.SendRoute != nil {
		route = &domain.SendRoute.Kind
		routeSpf = domain.SendRoute.Spf
	}
	records = append(records,
		ExpectedRecord{Kind: RecordKindSpf, RecordType: "TXT", Name: domain.Name,
			Value: ExpectedSpf(route, hostname, routeSpf)},
		ExpectedRecord{Kind: RecordKindDmarc, RecordType: "TXT", Name: "_dmarc." + domain.Name,
			Value: "v=DMARC1; p=none"})
	return records
}

// ExpectedSpf is the SPF record the domain publishes for its send route. The domain's own MX hosts always stay
// allowed. Direct sending adds Orbit's host; a provider adds its include. routeSpf is the route's spf setting for
// a relay Orbit knows no include of: a mechanism list such as include:relay.example (or a whole v=spf1 record,
// used as it is). hostname "" is none.
func ExpectedSpf(route *mailstore.SendRouteKind, hostname string, routeSpf *string) string {
	known := ""
	if route != nil {
		switch *route {
		case mailstore.SendRouteKindPostmark:
			known = "include:spf.mtasv.net"
		case mailstore.SendRouteKindResend, mailstore.SendRouteKindSes:
			known = "include:amazonses.com"
		case mailstore.SendRouteKindMailgun:
			known = "include:mailgun.org"
		}
	}
	spf := ""
	if routeSpf != nil {
		spf = strings.TrimFunc(*routeSpf, unicode.IsSpace)
	}
	if known == "" && spf != "" && hasVersion(spf, "v=spf1") {
		return spf
	}
	parts := []string{"v=spf1"}
	if route != nil && *route == mailstore.SendRouteKindDirect && hostname != "" {
		parts = append(parts, "a:"+host(hostname))
	}
	parts = append(parts, "mx")
	switch {
	case known != "":
		parts = append(parts, known)
	case spf != "":
		parts = append(parts, spf)
	}
	parts = append(parts, "~all")
	return strings.Join(parts, " ")
}

// TxtStrings is value cut into the strings of one TXT record: at most 255 bytes each, on character boundaries.
func TxtStrings(value string) []string {
	strings := []string{}
	current := []byte{}
	for _, character := range value {
		if len(current)+utf8.RuneLen(character) > TxtStringMax {
			strings = append(strings, string(current))
			current = []byte{}
		}
		current = utf8.AppendRune(current, character)
	}
	if len(current) > 0 || len(strings) == 0 {
		strings = append(strings, string(current))
	}
	return strings
}

// tagValue is the value of tag in a `k=v; k=v` record (DKIM, DMARC), without spaces. ok false: no such tag.
func tagValue(record, tag string) (string, bool) {
	for _, part := range strings.Split(record, ";") {
		key, value, found := strings.Cut(part, "=")
		if !found {
			continue
		}
		if asciiLower(strings.TrimFunc(key, unicode.IsSpace)) == asciiLower(tag) {
			return strings.Map(func(r rune) rune {
				if unicode.IsSpace(r) {
					return -1
				}
				return r
			}, value), true
		}
	}
	return "", false
}

// hasVersion is whether record starts with the version tag version (v=spf1, v=DMARC1). It slices the record
// at len(version) bytes and panics when that is inside a character; Go answers false there.
func hasVersion(record, version string) bool {
	record = strings.TrimLeftFunc(record, unicode.IsSpace)
	if len(record) < len(version) || asciiLower(record[:len(version)]) != asciiLower(version) {
		return false
	}
	rest := record[len(version):]
	return rest == "" || rest[0] == ' ' || rest[0] == ';'
}

// lookupStatus maps a lookup error to its status: ErrNotFound is missing, anything else unknown.
func lookupStatus(err error) mailstore.RecordStatus {
	if errors.Is(err, ErrNotFound) {
		return mailstore.RecordMissing
	}
	return mailstore.RecordUnknown
}

func verifyStatus(token string, records []string, err error) mailstore.RecordStatus {
	if err != nil {
		return lookupStatus(err)
	}
	expected := VerifyValue(token)
	for _, record := range records {
		trimmed := strings.TrimFunc(record, unicode.IsSpace)
		if trimmed == expected || trimmed == token {
			return mailstore.RecordOk
		}
	}
	if len(records) > 0 {
		return mailstore.RecordWrong(records[0])
	}
	return mailstore.RecordMissing
}

func mxFound(records []Mx) mailstore.RecordStatus {
	found := make([]string, len(records))
	for i, record := range records {
		found[i] = fmt.Sprintf("%d %s", record.Preference, record.Exchange)
	}
	return mailstore.RecordWrong(strings.Join(found, ", "))
}

// mxStatus: providerHosts nil is no provider route (none); hostname "" is none.
func mxStatus(hostname string, mode config.MailMode, providerHosts []string, hasProvider bool, records []Mx,
	err error) mailstore.RecordStatus {
	if err != nil {
		return lookupStatus(err)
	}
	if len(records) == 0 {
		return mailstore.RecordMissing
	}
	// A provider route: mail must reach the provider (any MX when it names no host).
	if hasProvider {
		if len(providerHosts) == 0 {
			return mailstore.RecordOk
		}
		for _, record := range records {
			for _, mx := range providerHosts {
				if host(mx) == record.Exchange {
					return mailstore.RecordOk
				}
			}
		}
		return mxFound(records)
	}
	// Direct mode: senders must reach Orbit itself. Relay mode: the MX names the relay, which Orbit does not know.
	if mode == config.MailModeDirect && hostname != "" {
		want := host(hostname)
		for _, record := range records {
			if record.Exchange == want {
				return mailstore.RecordOk
			}
		}
		return mxFound(records)
	}
	return mailstore.RecordOk
}

func dkimStatus(publicKey string, records []string, err error) mailstore.RecordStatus {
	if err != nil {
		return lookupStatus(err)
	}
	for _, record := range records {
		if key, ok := tagValue(record, "p"); ok && key == publicKey {
			return mailstore.RecordOk
		}
	}
	if len(records) > 0 {
		return mailstore.RecordWrong(records[0])
	}
	return mailstore.RecordMissing
}

func versioned(records []string, version string) []string {
	var matched []string
	for _, record := range records {
		if hasVersion(record, version) {
			matched = append(matched, record)
		}
	}
	return matched
}

func spfStatus(records []string, err error) mailstore.RecordStatus {
	if err != nil {
		return lookupStatus(err)
	}
	switch spf := versioned(records, "v=spf1"); len(spf) {
	case 0:
		return mailstore.RecordMissing
	case 1:
		return mailstore.RecordOk
	default:
		// Two SPF records are a permanent error for every receiver (RFC 7208 §4.5).
		return mailstore.RecordWrong(strings.Join(spf, " | "))
	}
}

func dmarcStatus(records []string, err error) (mailstore.RecordStatus, *string) {
	if err != nil {
		return lookupStatus(err), nil
	}
	switch dmarc := versioned(records, "v=DMARC1"); len(dmarc) {
	case 0:
		return mailstore.RecordMissing, nil
	case 1:
		if policy, ok := tagValue(dmarc[0], "p"); ok {
			policy = asciiLower(policy)
			if policy == "none" || policy == "quarantine" || policy == "reject" {
				return mailstore.RecordOk, &policy
			}
		}
		return mailstore.RecordWrong(dmarc[0]), nil
	default:
		return mailstore.RecordWrong(strings.Join(dmarc, " | ")), nil
	}
}
