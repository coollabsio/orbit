package mail

// DMARC as mail-auth 0.13.3 implements it: the RFC 9989 DNS tree walk finds
// the policy record and the organizational domain (no public suffix list), `psd=` stops the walk, `np` applies to
// author domains that answer NXDOMAIN, and `t=y` lowers the policy one step. `pct` is not read.

import (
	"context"
	"strings"

	"golang.org/x/net/idna"
)

type dmarcPolicy uint8

const (
	dmarcPolicyUnspecified dmarcPolicy = iota
	dmarcPolicyNone
	dmarcPolicyQuarantine
	dmarcPolicyReject
)

type dmarcPsd uint8

const (
	dmarcPsdDefault dmarcPsd = iota
	dmarcPsdYes
	dmarcPsdNo
)

type dmarcRecord struct {
	adkimStrict, aspfStrict bool
	p, sp, np               dmarcPolicy
	psd                     dmarcPsd
	hasRua                  bool
	t                       bool
}

var (
	dmarcTagAdkim = tagKey("adkim")
	dmarcTagAspf  = tagKey("aspf")
	dmarcTagFo    = tagKey("fo")
	dmarcTagNp    = tagKey("np")
	dmarcTagP     = tagKey("p")
	dmarcTagRua   = tagKey("rua")
	dmarcTagRuf   = tagKey("ruf")
	dmarcTagSp    = tagKey("sp")
	dmarcTagPsd   = tagKey("psd")
	dmarcTagT     = tagKey("t")
)

func parseDmarc(record []byte) (*dmarcRecord, error) {
	it := &tagIter{b: record}
	if key, _ := it.key(); key != uint64('v') || !it.matchBytes("DMARC1") || !it.seekTagEnd() {
		return nil, maErrDNSInvalidRecordType
	}
	d := &dmarcRecord{}
	for {
		key, ok := it.key()
		if !ok {
			break
		}
		var err error
		switch key {
		case dmarcTagAdkim:
			d.adkimStrict, err = dmarcAlignment(it)
		case dmarcTagAspf:
			d.aspfStrict, err = dmarcAlignment(it)
		case dmarcTagFo:
			err = dmarcReport(it)
		case dmarcTagNp:
			d.np, err = dmarcParsePolicy(it)
		case dmarcTagP:
			d.p, err = dmarcParsePolicy(it)
		case dmarcTagRua:
			var count int
			count, err = dmarcURIs(it)
			d.hasRua = count > 0
		case dmarcTagRuf:
			_, err = dmarcURIs(it)
		case dmarcTagSp:
			d.sp, err = dmarcParsePolicy(it)
		case dmarcTagPsd:
			switch it.value() {
			case tagValueY:
				d.psd = dmarcPsdYes
			case tagValueN:
				d.psd = dmarcPsdNo
			default:
				d.psd = dmarcPsdDefault
			}
		case dmarcTagT:
			d.t = it.value() == tagValueY
		default:
			it.skipThroughSemicolon()
		}
		if err != nil {
			return nil, err
		}
	}
	if d.sp == dmarcPolicyUnspecified {
		d.sp = d.p
	}
	if d.np == dmarcPolicyUnspecified {
		d.np = d.sp
	}
	return d, nil
}

func dmarcAlignment(it *tagIter) (bool, error) {
	ch, _ := it.nextSkipWhitespaces()
	var strict bool
	switch ch {
	case 'r', 'R':
	case 's', 'S':
		strict = true
	default:
		return false, maErrParse
	}
	if !it.seekTagEnd() {
		return false, maErrParse
	}
	return strict, nil
}

func dmarcReport(it *tagIter) error {
	for {
		switch ch, _ := it.nextSkipWhitespaces(); ch {
		case '0', '1', 'd', 'D', 's', 'S':
		default:
			return maErrParse
		}
		switch ch, _ := it.nextSkipWhitespaces(); ch {
		case ':':
		case ';', 0:
			return nil
		default:
			return maErrParse
		}
	}
}

func dmarcParsePolicy(it *tagIter) (dmarcPolicy, error) {
	ch, _ := it.nextSkipWhitespaces()
	var p dmarcPolicy
	switch {
	case (ch == 'n' || ch == 'N') && it.matchBytes("one"):
		p = dmarcPolicyNone
	case (ch == 'q' || ch == 'Q') && it.matchBytes("uarantine"):
		p = dmarcPolicyQuarantine
	case (ch == 'r' || ch == 'R') && it.matchBytes("eject"):
		p = dmarcPolicyReject
	default:
		return 0, maErrParse
	}
	if !it.seekTagEnd() {
		return 0, maErrParse
	}
	return p, nil
}

func isURIStop(ch byte, stopColon bool) bool {
	switch ch {
	case '%', '!', ',', ';', '@', '\t', '\n', '\x0c', '\r', ' ':
		return true
	}
	return stopColon && ch == ':'
}

// dmarcURIs parses a `rua=` / `ruf=` list and returns how many `mailto:` addresses it holds.
func dmarcURIs(it *tagIter) (int, error) {
	count := 0
	var uri []byte
	foundURI, foundAt := false, false
	flush := func() {
		if len(uri) > 0 {
			if foundURI && foundAt {
				count++
			}
			foundURI, foundAt = false, false
			uri = uri[:0]
		}
	}
outer:
	for {
		ch, ok := it.next()
		if !ok {
			break
		}
		switch {
		case ch == '%':
			var hex1 byte
			for {
				c, ok := it.next()
				if !ok {
					break
				}
				if isHexDigit(c) {
					if hex1 != 0 {
						decoded := byte(hexValue(hex1)<<4 | hexValue(c))
						if decoded == '@' {
							foundAt = true
							uri = append(uri, decoded)
						} else if !isASCIISpace(decoded) {
							uri = append(uri, decoded)
						}
						break
					}
					hex1 = c
				} else if c == ';' {
					break outer
				} else if !isASCIISpace(c) {
					return 0, maErrParse
				}
			}
		case ch == '!':
			hasDigits, hasUnits := false, false
		size:
			for {
				c, ok := it.next()
				if !ok {
					break
				}
				switch {
				case c >= '0' && c <= '9' && !hasUnits:
					hasDigits = true
				case (c == 'k' || c == 'K' || c == 'm' || c == 'M' || c == 'g' || c == 'G' || c == 't' || c == 'T') && !hasUnits && hasDigits:
					hasUnits = true
				case c == ';':
					break outer
				case c == ',':
					flush()
					break size
				default:
					if !isASCIISpace(c) {
						return 0, maErrParse
					}
				}
			}
		case ch == ',':
			flush()
		case ch == ':' && !foundURI:
			foundURI = equalFoldBytes(uri, []byte("mailto"))
			uri = uri[:0]
		case ch == ';':
			break outer
		case ch == '@':
			foundAt = true
			uri = append(uri, ch)
		default:
			if !isASCIISpace(ch) {
				uri = append(uri, ch)
				end := 0
				for end < len(it.b) && !isURIStop(it.b[end], !foundURI) {
					end++
				}
				uri = append(uri, it.b[:end]...)
				it.b = it.b[end:]
			}
		}
	}
	if len(uri) > 0 && foundURI && foundAt {
		count++
	}
	return count, nil
}

// ---------------------------------------------------------------- verify_dmarc

// dmarcOutput is the part of mail-auth's `DmarcOutput` Orbit reads.
type dmarcOutput struct {
	domain    string
	policy    dmarcPolicy
	spf, dkim dmarcResultKind
	hasRecord bool
}

type dmarcResultKind uint8

const (
	dmarcResNone dmarcResultKind = iota
	dmarcResPass
	dmarcResFail
	dmarcResTempError
	dmarcResPermError
)

// result is `DmarcOutput::result`: the best of the SPF and DKIM results (pass, temperror, permerror, fail), else
// fail when a record applied.
func (o dmarcOutput) result() dmarcResultKind {
	rank := func(r dmarcResultKind) int {
		switch r {
		case dmarcResPass:
			return 0
		case dmarcResTempError:
			return 1
		case dmarcResPermError:
			return 2
		case dmarcResFail:
			return 3
		}
		return 4
	}
	best := o.spf
	if rank(o.dkim) < rank(best) {
		best = o.dkim
	}
	if best != dmarcResNone {
		return best
	}
	if o.hasRecord {
		return dmarcResFail
	}
	return dmarcResNone
}

func dmarcErrResult(err error) dmarcResultKind {
	if errKind(err) == maErrDNSResolver {
		return dmarcResTempError
	}
	return dmarcResPermError
}

// toALabel is mail-auth's `to_a_label`: IDNA for non-ASCII domains, ASCII lowercase otherwise.
func toALabel(domain string) string {
	if !isASCIIString(domain) {
		if ascii, err := idnaDomainToASCII.ToASCII(domain); err == nil {
			return ascii
		}
		return domain
	}
	var b strings.Builder
	for i := 0; i < len(domain); i++ {
		b.WriteByte(lowerASCII(domain[i]))
	}
	return b.String()
}

var idnaDomainToASCII = idna.New(idna.MapForLookup(), idna.StrictDomainName(false), idna.CheckHyphens(false), idna.Transitional(false))

type dmarcWalkEntry struct {
	name   string
	record *dmarcRecord
}

func (a *Authenticator) verifyDmarc(ctx context.Context, m *authMessage, dkim []dkimOutput, mailFromDomain string, spf Verdict) dmarcOutput {
	mailFromDomain = toALabel(mailFromDomain)
	fromDomain := ""
	for _, from := range m.from {
		at := strings.LastIndexByte(from, '@')
		if at < 0 {
			continue
		}
		domain := toALabel(from[at+1:])
		if fromDomain == "" {
			fromDomain = domain
		} else if fromDomain != domain {
			// Several From domains are exempt from DMARC.
			return dmarcOutput{policy: dmarcPolicyNone}
		}
	}
	if fromDomain == "" {
		return dmarcOutput{policy: dmarcPolicyNone}
	}

	walk, err := a.dmarcTreeWalk(ctx, fromDomain)
	if err != nil {
		r := dmarcErrResult(err)
		return dmarcOutput{domain: fromDomain, policy: dmarcPolicyNone, spf: r, dkim: r}
	}
	if len(walk) == 0 {
		return dmarcOutput{domain: fromDomain, policy: dmarcPolicyNone}
	}
	authorOrg := organizationalDomain(walk, fromDomain)

	var record *dmarcRecord
	isAuthorRecord := false
	for _, entry := range walk {
		if entry.name == fromDomain {
			record, isAuthorRecord = entry.record, true
			break
		}
	}
	if record == nil {
		record = walk[len(walk)-1].record
		for _, entry := range walk {
			if entry.name == authorOrg {
				record = entry.record
				break
			}
		}
	}

	var policy dmarcPolicy
	switch {
	case record.p == dmarcPolicyUnspecified:
		if !record.hasRua {
			return dmarcOutput{domain: fromDomain, policy: dmarcPolicyNone}
		}
		policy = dmarcPolicyNone
	case isAuthorRecord:
		policy = record.p
	case record.np != record.sp && a.domainExists(ctx, fromDomain) == existsNo:
		policy = record.np
	default:
		policy = record.sp
	}
	if record.t {
		switch policy {
		case dmarcPolicyReject:
			policy = dmarcPolicyQuarantine
		case dmarcPolicyQuarantine:
			policy = dmarcPolicyNone
		}
	}

	out := dmarcOutput{domain: fromDomain, policy: policy, hasRecord: true}
	memo := map[string]string{fromDomain: authorOrg}

	if spf == VerdictPass || spf == VerdictTempError {
		aligned, err := a.isAligned(ctx, mailFromDomain, fromDomain, authorOrg, record.aspfStrict, memo)
		switch {
		case err != nil:
			out.spf = dmarcResTempError
		case aligned && spf == VerdictPass:
			out.spf = dmarcResPass
		case aligned:
			out.spf = dmarcResTempError
		case spf == VerdictPass:
			out.spf = dmarcResFail
		}
	}

	hasDkimPass, sawTempError := false, false
	for _, output := range dkim {
		if output.sig == nil || output.result != dkimPass && output.result != dkimTempError {
			continue
		}
		tempError := output.result == dkimTempError
		if tempError && sawTempError {
			continue
		}
		hasDkimPass = hasDkimPass || !tempError
		aligned, err := a.isAligned(ctx, toALabel(output.sig.d), fromDomain, authorOrg, record.adkimStrict, memo)
		switch {
		case err != nil:
			sawTempError = true
		case aligned && !tempError:
			out.dkim = dmarcResPass
			return out
		case aligned:
			sawTempError = true
		}
	}
	switch {
	case sawTempError:
		out.dkim = dmarcResTempError
	case hasDkimPass:
		out.dkim = dmarcResFail
	}
	return out
}

// dmarcTreeWalk returns the DMARC records from domain up to its top-level domain (at most eight queries), stopping
// at a record with `psd=y` or `psd=n`.
func (a *Authenticator) dmarcTreeWalk(ctx context.Context, domain string) ([]dmarcWalkEntry, error) {
	total := 0
	for _, label := range strings.Split(domain, ".") {
		if label != "" {
			total++
		}
	}
	var found []dmarcWalkEntry
	if total < 2 {
		return found, nil
	}
	count := total
	for {
		name := dropLeftmostLabels(domain, total-count)
		record, err := a.lookupDmarc(ctx, "_dmarc."+name+".")
		if err == nil {
			found = append(found, dmarcWalkEntry{name: name, record: record})
			if record.psd == dmarcPsdYes || record.psd == dmarcPsdNo {
				break
			}
		} else if kind := errKind(err); !kind.isNotFound() && kind != maErrDNSInvalidRecordType {
			return nil, err
		}
		if count == 1 {
			break
		}
		if count >= 8 {
			count = 7
		} else {
			count--
		}
	}
	return found, nil
}

type existence uint8

const (
	existsUnknown existence = iota
	existsYes
	existsNo
)

// domainExists is RFC 8020: only NXDOMAIN means the name does not exist.
func (a *Authenticator) domainExists(ctx context.Context, domain string) existence {
	_, err := a.lookupIP4(ctx, domain)
	switch {
	case err == nil:
		return existsYes
	case errKind(err) == maErrDNSNXDomain:
		return existsNo
	case errKind(err) == maErrDNSNoData:
		return existsYes
	}
	return existsUnknown
}

func (a *Authenticator) isAligned(ctx context.Context, domain, authorDomain, authorOrg string, strict bool, memo map[string]string) (bool, error) {
	if domain == authorDomain {
		return true, nil
	}
	if strict {
		return false, nil
	}
	prefix, ok := strings.CutSuffix(domain, authorOrg)
	if !ok || prefix != "" && !strings.HasSuffix(prefix, ".") {
		return false, nil
	}
	org, err := a.organizationalDomainOf(ctx, domain, memo)
	if err != nil {
		return false, err
	}
	return org == authorOrg, nil
}

func (a *Authenticator) organizationalDomainOf(ctx context.Context, domain string, memo map[string]string) (string, error) {
	if org, ok := memo[domain]; ok {
		return org, nil
	}
	org := domain
	walk, err := a.dmarcTreeWalk(ctx, domain)
	switch {
	case err == nil:
		org = organizationalDomain(walk, domain)
	case errKind(err) == maErrDNSResolver:
		return "", err
	}
	memo[domain] = org
	return org, nil
}

// organizationalDomain picks the organizational domain from a tree walk (longest name first); start when the walk
// found nothing.
func organizationalDomain(walk []dmarcWalkEntry, start string) string {
	for _, entry := range walk {
		switch {
		case entry.record.psd == dmarcPsdNo:
			return entry.name
		case entry.record.psd == dmarcPsdYes && entry.name != start:
			return oneLabelBelow(entry.name, start)
		}
	}
	if len(walk) > 0 {
		return walk[len(walk)-1].name
	}
	return start
}

func oneLabelBelow(psdName, start string) string {
	depth := 1
	for _, label := range strings.Split(psdName, ".") {
		if label != "" {
			depth++
		}
	}
	startLabels := 0
	for _, label := range strings.Split(start, ".") {
		if label != "" {
			startLabels++
		}
	}
	return dropLeftmostLabels(start, max(startLabels-depth, 0))
}

func dropLeftmostLabels(domain string, n int) string {
	suffix := domain
	for range n {
		_, rest, ok := strings.Cut(suffix, ".")
		if !ok {
			return ""
		}
		suffix = rest
	}
	return suffix
}
