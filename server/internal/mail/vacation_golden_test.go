package mail

// Golden check of vacation.go against golden files made by Orbit 0.5.1; see the top of parse_golden_test.go.

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func readParseCases(t *testing.T, name string, out any) {
	t.Helper()
	data, err := readParseTestdata(filepath.Join(parseTestdata, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatal(err)
	}
}

func TestVacationGolden(t *testing.T) {
	var cases []struct {
		Name                     string      `json:"name"`
		MailFrom                 *string     `json:"mail_from"`
		Headers                  [][2]string `json:"headers"`
		MailboxAddresses         []string    `json:"mailbox_addresses"`
		SenderIsWorkspaceMailbox bool        `json:"sender_is_workspace_mailbox"`
		InInbox                  bool        `json:"in_inbox"`
		DmarcFailed              bool        `json:"dmarc_failed"`
		SenderAuthenticated      bool        `json:"sender_authenticated"`
		RepliedWithin7Days       bool        `json:"replied_within_7_days"`
	}
	readParseCases(t, "vacation_cases.json", &cases)
	var want []struct {
		Name    string `json:"name"`
		Allowed bool   `json:"allowed"`
	}
	readParseCases(t, "vacation_cases.golden.json", &want)
	if len(want) != len(cases) {
		t.Fatalf("%d cases, %d goldens", len(cases), len(want))
	}
	for i, c := range cases {
		got := VacationAllowed(VacationInput{
			MailFrom: c.MailFrom, Headers: c.Headers, MailboxAddresses: c.MailboxAddresses,
			SenderIsWorkspaceMailbox: c.SenderIsWorkspaceMailbox, InInbox: c.InInbox, DmarcFailed: c.DmarcFailed,
			SenderAuthenticated: c.SenderAuthenticated, RepliedWithin7Days: c.RepliedWithin7Days,
		})
		if got != want[i].Allowed {
			t.Errorf("%s: allowed = %v, want %v", c.Name, got, want[i].Allowed)
		}
	}
	t.Logf("%d vacation cases", len(cases))
}

func TestEnvelopeAuthenticatedGolden(t *testing.T) {
	var cases []struct {
		Name           string      `json:"name"`
		Auth           AuthOutcome `json:"auth"`
		EnvelopeDomain string      `json:"envelope_domain"`
	}
	readParseCases(t, "envelope_cases.json", &cases)
	var want []struct {
		Name          string `json:"name"`
		Authenticated bool   `json:"authenticated"`
	}
	readParseCases(t, "envelope_cases.golden.json", &want)
	if len(want) != len(cases) {
		t.Fatalf("%d cases, %d goldens", len(cases), len(want))
	}
	for i, c := range cases {
		if got := EnvelopeAuthenticated(c.Auth, c.EnvelopeDomain); got != want[i].Authenticated {
			t.Errorf("%s: authenticated = %v, want %v", c.Name, got, want[i].Authenticated)
		}
	}
	t.Logf("%d envelope cases", len(cases))
}
