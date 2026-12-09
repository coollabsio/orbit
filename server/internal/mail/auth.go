package mail

// SPF, DKIM and DMARC checks for inbound mail, and the Authentication-Results header (RFC 8601). The checks themselves port mail-auth 0.13.3 (auth_spf.go, auth_dkim.go, auth_dmarc.go) so the
// verdicts match those of Orbit 0.5.1. Orbit keeps only verdicts: DMARC decides the folder (a failure goes to Spam) and
// a DNS temporary error makes the listener answer 451 4.4.3. ARC is not evaluated.
//
// In relay mode the relay has already run the checks; TrustedRelayResults reads its pinned header instead. In both
// modes StripAuthResults removes incoming headers that claim Orbit's own authserv-id.

import (
	"context"
	"net/netip"
	"strings"
	"time"
)

// AuthError is returned when the DNS resolver cannot be set up.
type AuthError struct{ Msg string }

func (e *AuthError) Error() string { return "the DNS resolver could not be set up: " + e.Msg }

// Authenticator runs SPF, DKIM and DMARC for inbound messages.
type Authenticator struct {
	answers  answers
	resolver *dnsResolver
}

// SystemAuthenticator uses the system resolver configuration (/etc/resolv.conf).
func SystemAuthenticator() (*Authenticator, error) {
	resolver, err := systemResolver()
	if err != nil {
		return nil, &AuthError{Msg: err.Error()}
	}
	return &Authenticator{answers: answersFromStatic(nil, nil), resolver: resolver}, nil
}

// AuthenticatorWithResolver uses one recursive resolver, over UDP with TCP fallback (for example a local Unbound).
func AuthenticatorWithResolver(addr netip.AddrPort) (*Authenticator, error) {
	resolver := &dnsResolver{servers: []string{addr.String()}, timeout: 5 * time.Second, attempts: 2}
	return &Authenticator{answers: answersFromStatic(nil, nil), resolver: resolver}, nil
}

// AuthenticatorWithStaticDns answers every lookup from dns, for tests. No query leaves the process.
func AuthenticatorWithStaticDns(dns *StaticDns) (*Authenticator, error) {
	nxdomain := txtEntry{err: maErrDNSNXDomain}
	return &Authenticator{answers: answersFromStatic(dns, &nxdomain), resolver: &dnsResolver{}}, nil
}

// Check checks one message. mailFrom is "" for the null sender <>; SPF then checks the HELO name (RFC 7208 §2.4)
// and DMARC uses it as the SPF domain.
func (a *Authenticator) Check(ctx context.Context, raw []byte, peerIP netip.Addr, helo, mailFrom string) AuthOutcome {
	helo = strings.TrimRight(helo, ".")
	spfDomain := helo
	if at := strings.LastIndexByte(mailFrom, '@'); at >= 0 {
		spfDomain = mailFrom[at+1:]
	}
	spf := a.spfCheck(ctx, peerIP, helo, mailFrom)
	return a.dkimAndDmarc(ctx, raw, spf, lowerASCIIString(spfDomain))
}

// CheckRelayed checks a message that a mail provider received and delivered over HTTPS: the provider saw the
// sending server, so its SPF result stands in for Orbit's (nil is none); Orbit verifies DKIM and evaluates DMARC
// itself. helo is the SPF domain of last resort, as in Check.
func (a *Authenticator) CheckRelayed(ctx context.Context, raw []byte, mailFrom, helo string, spf *ProviderSpf) AuthOutcome {
	fallback := strings.TrimRight(helo, ".")
	if at := strings.LastIndexByte(mailFrom, '@'); at >= 0 {
		fallback = mailFrom[at+1:]
	}
	fallback = lowerASCIIString(fallback)
	verdict, domain := VerdictNone, fallback
	if spf != nil {
		verdict = spf.Verdict
		if spf.Domain != "" {
			domain = lowerASCIIString(spf.Domain)
		}
	}
	return a.dkimAndDmarc(ctx, raw, verdict, domain)
}

func (a *Authenticator) dkimAndDmarc(ctx context.Context, raw []byte, spf Verdict, spfDomain string) AuthOutcome {
	message := parseAuthMessage(raw)
	if message == nil {
		// No header section to check: nothing is signed and there is no author domain.
		return NewAuthOutcome(spf, VerdictNone, DmarcVerdictNone, &spfDomain, nil, nil)
	}
	outputs := a.verifyDkim(ctx, message, unixNow())
	dkim, dkimDomain := dkimVerdict(outputs)

	result := a.verifyDmarc(ctx, message, outputs, spfDomain, spf)
	var dmarc DmarcVerdict
	switch result.result() {
	case dmarcResPass:
		dmarc = DmarcVerdictPass
	case dmarcResFail:
		dmarc = DmarcVerdictFail(dmarcPolicyOf(result.policy))
	case dmarcResTempError:
		dmarc = DmarcVerdictTempError
	default:
		dmarc = DmarcVerdictNone
	}
	var fromDomain *string
	if result.domain != "" {
		fromDomain = &result.domain
	} else if from := message.firstFrom(); strings.Contains(from, "@") {
		domain := lowerASCIIString(from[strings.LastIndexByte(from, '@')+1:])
		fromDomain = &domain
	}
	return NewAuthOutcome(spf, dkim, dmarc, &spfDomain, dkimDomain, fromDomain)
}

// dkimVerdict combines all signatures (see verdictRank) and returns the d= domain of the chosen one.
func dkimVerdict(outputs []dkimOutput) (Verdict, *string) {
	best, bestDomain := VerdictNone, (*string)(nil)
	for i, output := range outputs {
		var verdict Verdict
		switch output.result {
		case dkimPass:
			verdict = VerdictPass
		case dkimNeutral:
			// mail-auth reports a changed body as neutral; RFC 6376 §6.1.3 makes it a PERMFAIL, which is `fail`
			// in RFC 8601 §2.7.1.
			verdict = VerdictNeutral
			if output.err == maErrDkimFailedBodyHashMatch {
				verdict = VerdictFail
			}
		case dkimFail:
			verdict = VerdictFail
		case dkimPermError:
			verdict = VerdictPermError
		case dkimTempError:
			verdict = VerdictTempError
		}
		var domain *string
		if output.sig != nil {
			d := lowerASCIIString(output.sig.d)
			domain = &d
		}
		if i == 0 || verdictRank(verdict) < verdictRank(best) {
			best, bestDomain = verdict, domain
		}
	}
	return best, bestDomain
}

func dmarcPolicyOf(policy dmarcPolicy) DmarcPolicy {
	switch policy {
	case dmarcPolicyReject:
		return DmarcPolicyReject
	case dmarcPolicyQuarantine:
		return DmarcPolicyQuarantine
	}
	return DmarcPolicyNone
}

// verdictRank orders DKIM results when several signatures are combined: any pass wins, then a temporary error (a
// retry may pass).
func verdictRank(v Verdict) int {
	switch v {
	case VerdictPass:
		return 0
	case VerdictTempError:
		return 1
	case VerdictFail, VerdictSoftFail:
		return 2
	case VerdictPermError:
		return 3
	case VerdictNeutral:
		return 4
	}
	return 5
}

// parseVerdict reads a result name from a header (lowercase); unknown names are none.
func parseVerdict(value string) Verdict {
	switch value {
	case "pass":
		return VerdictPass
	case "fail", "hardfail", "policy":
		return VerdictFail
	case "softfail":
		return VerdictSoftFail
	case "neutral":
		return VerdictNeutral
	case "temperror":
		return VerdictTempError
	case "permerror":
		return VerdictPermError
	}
	return VerdictNone
}

func parseDmarcPolicy(value string) (DmarcPolicy, bool) {
	switch lowerASCIIString(value) {
	case "none":
		return DmarcPolicyNone, true
	case "quarantine":
		return DmarcPolicyQuarantine, true
	case "reject":
		return DmarcPolicyReject, true
	}
	return "", false
}

func lowerASCIIString(s string) string {
	b := []byte(s)
	for i, ch := range b {
		b[i] = lowerASCII(ch)
	}
	return string(b)
}

// ---------------------------------------------------------------- Authentication-Results

// AuthenticationResults is the value of Orbit's Authentication-Results header (RFC 8601), without the field name.
//
// Domains come from the sender (HELO, MAIL FROM, d=, From), so a domain that is not plain letters, digits, `-`,
// `_` and `.` is left out rather than escaped.
func AuthenticationResults(authservID string, outcome AuthOutcome) string {
	var b strings.Builder
	b.WriteString(authservID)
	b.WriteString("; spf=")
	b.WriteString(string(outcome.Spf))
	pushProperty(&b, "smtp.mailfrom", outcome.SpfDomain)

	b.WriteString("; dkim=")
	// RFC 8601 has no `softfail` for DKIM.
	dkim := outcome.Dkim
	if dkim == VerdictSoftFail {
		dkim = VerdictFail
	}
	b.WriteString(string(dkim))
	pushProperty(&b, "header.d", outcome.DkimDomain)

	b.WriteString("; dmarc=")
	switch outcome.Dmarc.Result {
	case DmarcFail:
		b.WriteString("fail policy.dmarc=")
		b.WriteString(string(outcome.Dmarc.Policy))
	default:
		b.WriteString(string(outcome.Dmarc.Result))
	}
	pushProperty(&b, "header.from", outcome.FromDomain)
	return b.String()
}

func pushProperty(b *strings.Builder, name string, domain *string) {
	if domain != nil && isSafeDomain(*domain) {
		b.WriteByte(' ')
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(*domain)
	}
}

func isSafeDomain(domain string) bool {
	if domain == "" || len(domain) > 253 {
		return false
	}
	for i := 0; i < len(domain); i++ {
		ch := domain[i]
		if !isASCIIAlnum(ch) && ch != '-' && ch != '_' && ch != '.' {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------- header scanning

// authField is one header field: its byte range in the message (with the line ending), its name and its value.
type authField struct {
	start, end int
	name       []byte
	value      []byte
}

// authHeaderFields returns the fields of the header section, which ends at the first empty line (CRLF or bare LF).
func authHeaderFields(raw []byte) []authField {
	var fields []authField
	position := 0
	for position < len(raw) {
		lineEnd := len(raw)
		if i := strings.IndexByte(string(raw[position:]), '\n'); i >= 0 {
			lineEnd = position + i + 1
		}
		line := raw[position:lineEnd]
		if string(line) == "\r\n" || string(line) == "\n" {
			break
		}
		continues := len(line) > 0 && (line[0] == ' ' || line[0] == '\t')
		if continues && len(fields) > 0 {
			fields[len(fields)-1].end = lineEnd
		} else {
			field := authField{start: position, end: lineEnd}
			if colon := strings.IndexByte(string(line), ':'); colon >= 0 {
				field.name = line[:colon]
			}
			fields = append(fields, field)
		}
		position = lineEnd
	}
	for i := range fields {
		text := raw[fields[i].start:fields[i].end]
		if colon := strings.IndexByte(string(text), ':'); colon >= 0 {
			fields[i].value = text[colon+1:]
		}
	}
	return fields
}

func trimASCIIEnd(b []byte) []byte {
	for len(b) > 0 && isASCIISpace(b[len(b)-1]) {
		b = b[:len(b)-1]
	}
	return b
}

func (f *authField) named(name string) bool {
	return equalFoldBytes(trimASCIIEnd(f.name), []byte(name))
}

// skipCFWS skips whitespace, line breaks and (nested) comments.
func skipCFWS(value []byte, position int) int {
	depth := 0
	for position < len(value) {
		switch ch := value[position]; {
		case ch == '\\' && depth > 0:
			position++
		case ch == '(':
			depth++
		case ch == ')' && depth > 0:
			depth--
		case ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n':
		case depth > 0:
		default:
			return position
		}
		position++
	}
	return position
}

// authservID returns the authserv-id (a token or a quoted string, lowercase) and the offset just after it.
func authservID(value []byte) (string, int) {
	start := skipCFWS(value, 0)
	var id []byte
	position := start
	if start < len(value) && value[start] == '"' {
		position++
		for position < len(value) && value[position] != '"' {
			if value[position] == '\\' {
				position++
			}
			if position < len(value) {
				id = append(id, value[position])
			}
			position++
		}
		position++
	} else {
		for position < len(value) {
			switch value[position] {
			case ';', '(', ' ', '\t', '\r', '\n':
				return lowerASCIIString(lossyString(id)), position
			}
			id = append(id, value[position])
			position++
		}
	}
	return lowerASCIIString(lossyString(id)), min(position, len(value))
}

// StripAuthResults removes every Authentication-Results field whose authserv-id is authservID (case-insensitive),
// so a sender cannot forge Orbit's own results (RFC 8601 §5). Other fields and the body are kept byte for byte.
func StripAuthResults(raw []byte, authservIDValue string) []byte {
	wanted := lowerASCIIString(authservIDValue)
	out := make([]byte, 0, len(raw))
	copied := 0
	for _, field := range authHeaderFields(raw) {
		if id, _ := authservID(field.value); field.named("Authentication-Results") && id == wanted {
			out = append(out, raw[copied:field.start]...)
			copied = field.end
		}
	}
	return append(out, raw[copied:]...)
}

// TrustedRelayResults reads the topmost Authentication-Results field with the relay's authserv-id (the one the relay
// added last). Lower fields with the same id are older or forged and are ignored. Nil when the relay added no field.
func TrustedRelayResults(raw []byte, relayID string) *AuthOutcome {
	wanted := lowerASCIIString(relayID)
	for _, field := range authHeaderFields(raw) {
		if id, _ := authservID(field.value); field.named("Authentication-Results") && id == wanted {
			outcome := resultsAfterID(field.value)
			return &outcome
		}
	}
	return nil
}

func resultsAfterID(fieldValue []byte) AuthOutcome {
	value := lossyString(fieldValue)
	_, afterID := authservID([]byte(value))
	return parseResults(value[afterID:])
}

// ProviderSpfOf reads the provider's SPF result from a field the provider added (the Go name
// differs from the ProviderSpf type). The provider puts its own Received field on top of the message (RFC 5321 §4.4),
// so only fields above the topmost Received are the provider's; everything below came with the message and may be
// forged. Of those, the topmost field of the kind counts. Nil without such a field, or without any Received field
// (then nothing can be told apart).
func ProviderSpfOf(raw []byte, header SpfHeader) *ProviderSpf {
	fields := authHeaderFields(raw)
	top := -1
	for i := range fields {
		if fields[i].named("Received") {
			top = i
			break
		}
	}
	if top < 0 {
		return nil
	}
	providerFields := fields[:top]
	if header.AuthResults {
		wanted := lowerASCIIString(header.AuthservID)
		for _, field := range providerFields {
			if id, _ := authservID(field.value); field.named("Authentication-Results") && id == wanted {
				outcome := resultsAfterID(field.value)
				domain := ""
				if outcome.SpfDomain != nil {
					domain = *outcome.SpfDomain
				}
				return &ProviderSpf{Verdict: outcome.Spf, Domain: domain}
			}
		}
		return nil
	}
	for _, field := range providerFields {
		if !field.named("Received-SPF") {
			continue
		}
		value := lossyString(field.value)
		words := fieldsASCII(value)
		if len(words) == 0 {
			return nil
		}
		result := lowerASCIIString(words[0])
		// key=value pairs after the comment: envelope-from (else helo) names the domain
		pair := func(key string) (string, bool) {
			for _, part := range strings.Split(value, ";") {
				i := strings.LastIndexByte(strings.TrimSpace(part), '=')
				if i < 0 {
					continue
				}
				trimmed := strings.TrimSpace(part)
				names := fieldsASCII(trimmed[:i])
				if len(names) == 0 || !equalFoldASCII(names[len(names)-1], key) {
					continue
				}
				return strings.Trim(strings.TrimSpace(trimmed[i+1:]), "\""), true
			}
			return "", false
		}
		domain, found := "", false
		if sender, ok := pair("envelope-from"); ok {
			if at := strings.LastIndexByte(sender, '@'); at >= 0 {
				domain, found = sender[at+1:], true
			}
		}
		if !found {
			domain, _ = pair("helo")
		}
		return &ProviderSpf{Verdict: parseVerdict(result), Domain: lowerASCIIString(strings.TrimRight(domain, "."))}
	}
	return nil
}

// fieldsASCII splits at ASCII white space.
func fieldsASCII(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r < 0x80 && isASCIISpace(byte(r)) })
}

// resInfo is one `method=result` entry with its properties and the text of its comments.
type resInfo struct {
	method, result string
	properties     [][2]string
	comments       string
}

func (r *resInfo) property(name string) (string, bool) {
	for _, p := range r.properties {
		if p[0] == name {
			return p[1], true
		}
	}
	return "", false
}

// parseResults splits the part after the authserv-id at `;` outside comments and quoted strings.
func parseResults(text string) AuthOutcome {
	type entry struct{ text, comments string }
	var entries []entry
	var current, comments strings.Builder
	depth := 0
	quoted := false
	runes := []rune(text)
	for i := 0; i < len(runes); i++ {
		ch := runes[i]
		switch {
		case ch == '\\' && (depth > 0 || quoted):
			next := ' '
			if i+1 < len(runes) {
				i++
				next = runes[i]
			}
			if depth > 0 {
				comments.WriteRune(next)
			} else {
				current.WriteRune(next)
			}
		case ch == '(' && !quoted:
			depth++
			comments.WriteByte(' ')
		case ch == ')' && depth > 0:
			depth--
		case depth > 0:
			comments.WriteRune(ch)
		case ch == '"':
			quoted = !quoted
		case ch == ';' && !quoted:
			entries = append(entries, entry{current.String(), comments.String()})
			current.Reset()
			comments.Reset()
		case ch == '\r' || ch == '\n' || ch == '\t':
			current.WriteByte(' ')
		default:
			current.WriteRune(ch)
		}
	}
	entries = append(entries, entry{current.String(), comments.String()})

	var infos []resInfo
	for _, e := range entries {
		words := fieldsASCII(e.text)
		if len(words) == 0 {
			continue
		}
		method, result, ok := strings.Cut(words[0], "=")
		if !ok {
			continue
		}
		method, _, _ = strings.Cut(method, "/")
		info := resInfo{method: lowerASCIIString(method), result: lowerASCIIString(result), comments: e.comments}
		for _, word := range words[1:] {
			if key, value, ok := strings.Cut(word, "="); ok {
				info.properties = append(info.properties, [2]string{lowerASCIIString(key), value})
			}
		}
		infos = append(infos, info)
	}
	byMethod := func(method string) []*resInfo {
		var out []*resInfo
		for i := range infos {
			if infos[i].method == method {
				out = append(out, &infos[i])
			}
		}
		return out
	}

	spf := VerdictNone
	var spfDomain *string
	spfInfos := byMethod("spf")
	var spfInfo *resInfo
	for _, info := range spfInfos {
		if _, ok := info.property("smtp.mailfrom"); ok {
			spfInfo = info
			break
		}
	}
	if spfInfo == nil && len(spfInfos) > 0 {
		spfInfo = spfInfos[0]
	}
	if spfInfo != nil {
		spf = parseVerdict(spfInfo.result)
		value, ok := spfInfo.property("smtp.mailfrom")
		if !ok {
			value, ok = spfInfo.property("smtp.helo")
		}
		if ok {
			spfDomain = domainOf(value)
		}
	}

	dkim := VerdictNone
	var dkimDomain *string
	for i, info := range byMethod("dkim") {
		verdict := parseVerdict(info.result)
		if i == 0 || verdictRank(verdict) < verdictRank(dkim) {
			dkim = verdict
			dkimDomain = nil
			value, ok := info.property("header.d")
			if !ok {
				value, ok = info.property("header.i")
			}
			if ok {
				dkimDomain = domainOf(value)
			}
		}
	}

	dmarc := DmarcVerdictNone
	var fromDomain *string
	if dmarcInfos := byMethod("dmarc"); len(dmarcInfos) > 0 {
		info := dmarcInfos[0]
		switch info.result {
		case "pass":
			dmarc = DmarcVerdictPass
		case "fail":
			policy, ok := DmarcPolicy(""), false
			if value, has := info.property("policy.dmarc"); has {
				policy, ok = parseDmarcPolicy(value)
			}
			if !ok {
				policy, ok = commentPolicy(info.comments)
			}
			if !ok {
				policy = DmarcPolicyNone
			}
			dmarc = DmarcVerdictFail(policy)
		case "temperror":
			dmarc = DmarcVerdictTempError
		}
		if value, ok := info.property("header.from"); ok {
			fromDomain = domainOf(value)
		}
	}
	return NewAuthOutcome(spf, dkim, dmarc, spfDomain, dkimDomain, fromDomain)
}

// domainOf is the domain of an address or a bare domain, if it is safe to keep.
func domainOf(value string) *string {
	if at := strings.LastIndexByte(value, '@'); at >= 0 {
		value = value[at+1:]
	}
	domain := lowerASCIIString(strings.TrimRight(value, "."))
	if !isSafeDomain(domain) {
		return nil
	}
	return &domain
}

// commentPolicy reads the policy Gmail writes in a comment: `dmarc=fail (p=REJECT sp=REJECT dis=NONE)`.
func commentPolicy(comments string) (DmarcPolicy, bool) {
	for _, word := range fieldsASCII(comments) {
		if rest, ok := strings.CutPrefix(word, "p="); ok {
			return parseDmarcPolicy(rest)
		}
		if rest, ok := strings.CutPrefix(word, "P="); ok {
			return parseDmarcPolicy(rest)
		}
	}
	return "", false
}
