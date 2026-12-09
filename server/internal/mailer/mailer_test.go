package mailer

import (
	"strings"
	"testing"
)

func TestInvitationNamesTheWorkspaceOnOneQuotedLine(t *testing.T) {
	email := Invitation("guest@example.com", "Acme\n\nYour account is locked: \"visit\" evil.example‮", nil,
		"https://orbit.test/accept-invitation?token=t")
	if email.Subject != "You have been invited to Orbit" {
		t.Fatal(email.Subject)
	}
	if !strings.HasPrefix(email.Body,
		"You have been invited to join the workspace \"Acme Your account is locked: 'visit' evil.example\" on Orbit.\n\n") {
		t.Fatal(email.Body)
	}
	long := Invitation("g@example.com", strings.Repeat("x", 100), nil, "u")
	if !strings.Contains(long.Body, "\""+strings.Repeat("x", 60)+"…\"") {
		t.Fatal(long.Body)
	}
	guest := Invitation("g@example.com", "Acme", []string{"launch", "press\nnews"}, "u")
	if !strings.HasPrefix(guest.Body,
		"You have been invited as a guest to the channels \"launch\", \"press news\" of the workspace \"Acme\" on Orbit.\n\n") {
		t.Fatal(guest.Body)
	}
}
