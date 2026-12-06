package mail

import (
	"encoding/json"
	"fmt"
)

// Verdict is the result of one SPF or DKIM check (RFC 8601 result names). It is stored as JSON
// ("pass", "softfail", …), so the string values are part of the row format.
type Verdict string

const (
	VerdictPass      Verdict = "pass"
	VerdictFail      Verdict = "fail"
	VerdictSoftFail  Verdict = "softfail"
	VerdictNeutral   Verdict = "neutral"
	VerdictNone      Verdict = "none"
	VerdictTempError Verdict = "temperror"
	VerdictPermError Verdict = "permerror"
)

// DmarcPolicy is the policy of a DMARC record that failed. `t=y` (test mode) is already applied: it
// lowers the policy one step.
type DmarcPolicy string

const (
	DmarcPolicyNone       DmarcPolicy = "none"
	DmarcPolicyQuarantine DmarcPolicy = "quarantine"
	DmarcPolicyReject     DmarcPolicy = "reject"
)

// DmarcResult names the variant of a DmarcVerdict.
type DmarcResult string

const (
	DmarcPass      DmarcResult = "pass"
	DmarcFail      DmarcResult = "fail"
	DmarcNone      DmarcResult = "none"
	DmarcTempError DmarcResult = "temperror"
)

// DmarcVerdict is the DMARC result. A broken record (permerror) counts as no record. Policy is set only
// for DmarcFail. JSON: {"result":"pass"} or {"result":"fail","policy":"reject"}.
type DmarcVerdict struct {
	Result DmarcResult
	Policy DmarcPolicy
}

var (
	DmarcVerdictPass      = DmarcVerdict{Result: DmarcPass}
	DmarcVerdictNone      = DmarcVerdict{Result: DmarcNone}
	DmarcVerdictTempError = DmarcVerdict{Result: DmarcTempError}
)

// DmarcVerdictFail is the DmarcFail variant with its policy.
func DmarcVerdictFail(policy DmarcPolicy) DmarcVerdict {
	return DmarcVerdict{Result: DmarcFail, Policy: policy}
}

func (v DmarcVerdict) MarshalJSON() ([]byte, error) {
	if v.Result == DmarcFail {
		return json.Marshal(struct {
			Result DmarcResult `json:"result"`
			Policy DmarcPolicy `json:"policy"`
		}{v.Result, v.Policy})
	}
	return json.Marshal(struct {
		Result DmarcResult `json:"result"`
	}{v.Result})
}

func (v *DmarcVerdict) UnmarshalJSON(data []byte) error {
	var raw struct {
		Result DmarcResult  `json:"result"`
		Policy *DmarcPolicy `json:"policy"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	switch raw.Result {
	case DmarcPass, DmarcNone, DmarcTempError:
		*v = DmarcVerdict{Result: raw.Result}
	case DmarcFail:
		if raw.Policy == nil {
			return fmt.Errorf("dmarc verdict: missing field `policy`")
		}
		switch *raw.Policy {
		case DmarcPolicyNone, DmarcPolicyQuarantine, DmarcPolicyReject:
		default:
			return fmt.Errorf("dmarc verdict: unknown policy %q", *raw.Policy)
		}
		*v = DmarcVerdictFail(*raw.Policy)
	default:
		return fmt.Errorf("dmarc verdict: unknown result %q", raw.Result)
	}
	return nil
}

// AuthOutcome is what the checks found for one message; the server stores it as the receipt's `auth`
// JSON (field names and null values of the stored JSON).
type AuthOutcome struct {
	Spf   Verdict      `json:"spf"`
	Dkim  Verdict      `json:"dkim"`
	Dmarc DmarcVerdict `json:"dmarc"`
	// AlignedDomain is the From domain when DMARC passed (the only case in which the author domain is proven).
	AlignedDomain *string `json:"aligned_domain"`
	// TempError: a DNS temporary error that could change the decision; the listener answers 451 4.4.3.
	TempError bool `json:"temp_error"`
	// SpfDomain is the domain SPF checked (MAIL FROM, or HELO for the null sender).
	SpfDomain *string `json:"spf_domain"`
	// DkimDomain is the d= domain of the DKIM signature behind Dkim.
	DkimDomain *string `json:"dkim_domain"`
	// FromDomain is the RFC 5322 From domain DMARC looked at.
	FromDomain *string `json:"from_domain"`
}

// NewAuthOutcome derives TempError and AlignedDomain as the stored outcomes were made.
func NewAuthOutcome(spf, dkim Verdict, dmarc DmarcVerdict, spfDomain, dkimDomain, fromDomain *string) AuthOutcome {
	// A DNS error only matters while DMARC is undecided; once DMARC passes, a retry cannot change anything.
	tempError := dmarc == DmarcVerdictTempError ||
		(dmarc != DmarcVerdictPass && (spf == VerdictTempError || dkim == VerdictTempError))
	var aligned *string
	if dmarc == DmarcVerdictPass && fromDomain != nil {
		d := *fromDomain
		aligned = &d
	}
	return AuthOutcome{
		Spf: spf, Dkim: dkim, Dmarc: dmarc, AlignedDomain: aligned, TempError: tempError,
		SpfDomain: spfDomain, DkimDomain: dkimDomain, FromDomain: fromDomain,
	}
}

// ProviderSpf is the SPF result of a mail provider, which saw the sending server.
type ProviderSpf struct {
	Verdict Verdict
	// Domain SPF checked (MAIL FROM, else HELO). Empty: the envelope sender's domain is used.
	Domain string
}

// SpfHeader says where a provider writes its SPF result in the message. The zero value is
// Received-SPF (RFC 7208 §9.1); SpfHeaderAuthResults names Authentication-Results with the
// provider's authserv-id.
type SpfHeader struct {
	AuthResults bool
	AuthservID  string
}

// SpfHeaderReceivedSpf is the Received-SPF variant.
var SpfHeaderReceivedSpf = SpfHeader{}

// SpfHeaderAuthResults is the Authentication-Results variant for one authserv-id.
func SpfHeaderAuthResults(authservID string) SpfHeader {
	return SpfHeader{AuthResults: true, AuthservID: authservID}
}
