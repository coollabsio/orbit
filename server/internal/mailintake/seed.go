package mailintake

// Development mail. A verified orbit.test domain, a personal mailbox for each seed user, a
// shared Support mailbox, and a few conversations in each, so the mail screens can be tried at once. Safe to run
// again: the domain, the route and the mailboxes are found by name, and mail goes only to an empty mailbox. The
// domain sends through an instance SMTP route to the local Mailpit (AGENTS.md), so sent mail shows in its inbox.
//
// The seed command (D10) calls SeedMail with the server's mail store (its uploads use the server's local file
// directory, where the server reads the raw messages too).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
)

// SeedDomain is the seed's mail domain.
const SeedDomain = "orbit.test"

const (
	seedRequestID       = "development-seed"
	seedMaxMessageBytes = 1024 * 1024
	seedRouteName       = "Mailpit (development)"
	// Mailpit's SMTP port as AGENTS.md starts it.
	mailpitPort = 11025
)

type seedMailbox struct {
	addressID id.ID
	localPart string
}

// SeedMail installs the mail seed in workspaceID for the users developer and member.
func SeedMail(ctx context.Context, database *db.Database, store *mailstore.Store, workspaceID, developer,
	member id.ID) error {
	now := timestamp.Now()
	if err := setMailEnabled(ctx, database, developer, now); err != nil {
		return err
	}
	domainID, err := idOf(ctx, database, "SELECT id FROM mail_domains WHERE workspace_id = $1 AND name = $2",
		workspaceID.String(), SeedDomain)
	if err != nil {
		return err
	}
	if domainID == nil {
		domain, err := store.CreateDomain(ctx, workspaceID, developer, SeedDomain, seedRequestID)
		if err != nil {
			return err
		}
		domainID = &domain.ID
	}
	// .test has no DNS: the domain, its records and its DKIM key count as checked. Every run sets it again,
	// because the daily DNS check marks it failing.
	report := mailstore.UnknownDnsReport()
	report.Verify, report.Mx, report.Dkim, report.Spf, report.Dmarc = mailstore.RecordOk, mailstore.RecordOk,
		mailstore.RecordOk, mailstore.RecordOk, mailstore.RecordOk
	reportJSON, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if _, err := database.Pool().ExecContext(ctx, "UPDATE mail_domains SET status = 'verified', dns_report = $1, "+
		"verified_at = COALESCE(verified_at, $2), last_verified_at = $2, checked_at = $2, "+
		"suspended_at = NULL, updated_at = $2 WHERE id = $3", string(reportJSON), now.Int64(),
		domainID.String()); err != nil {
		return err
	}
	if _, err := database.Pool().ExecContext(ctx, "UPDATE mail_dkim_keys SET status = 'active', updated_at = $1 "+
		"WHERE domain_id = $2 AND status = 'pending'", now.Int64(), domainID.String()); err != nil {
		return err
	}

	routeID, err := idOf(ctx, database, "SELECT id FROM mail_send_routes WHERE workspace_id IS NULL AND name = $1",
		seedRouteName)
	if err != nil {
		return err
	}
	if routeID == nil {
		host, port := "127.0.0.1", uint16(mailpitPort)
		route, err := store.CreateRoute(ctx, mailstore.ProviderScopeInstance, developer, mailstore.NewRoute{
			Kind:     mailstore.SendRouteKindSmtp,
			Name:     seedRouteName,
			Secrets:  mailstore.RouteSecrets{Kind: "none"},
			Settings: mailstore.RouteSettings{Host: &host, Port: &port, Security: mailstore.SmtpSecurityNone},
		}, nil, seedRequestID)
		if err != nil {
			return err
		}
		routeID = &route.ID
	}
	ownRoute, err := idOf(ctx, database,
		"SELECT send_route_id FROM mail_domains WHERE id = $1 AND send_route_id IS NOT NULL", domainID.String())
	if err != nil {
		return err
	}
	if ownRoute == nil || *ownRoute != *routeID {
		if err := store.SetDomainSendRoute(ctx, workspaceID, developer, *domainID, routeID,
			seedRequestID); err != nil {
			return err
		}
	}

	developerMembership, err := membershipOf(ctx, database, workspaceID, developer)
	if err != nil {
		return err
	}
	memberMembership, err := membershipOf(ctx, database, workspaceID, member)
	if err != nil {
		return err
	}
	mailbox := func(kind mailstore.MailboxKind, name, localPart string, owner *id.ID,
		members []id.ID) (seedMailbox, error) {
		addressID, err := idOf(ctx, database, "SELECT id FROM mail_addresses WHERE domain_id = $1 AND local_part = $2",
			domainID.String(), localPart)
		if err != nil {
			return seedMailbox{}, err
		}
		if addressID == nil {
			created, err := store.CreateMailbox(ctx, workspaceID, developer, mailstore.NewMailbox{Kind: kind,
				Name: name, DomainID: *domainID, LocalPart: localPart, OwnerMembershipID: owner,
				MemberIDs: members}, seedRequestID)
			if err != nil {
				return seedMailbox{}, err
			}
			addressID = &created.Addresses[0].ID
		}
		return seedMailbox{addressID: *addressID, localPart: localPart}, nil
	}
	dev, err := mailbox(mailstore.MailboxKindPersonal, "Orbit Developer", "dev", &developerMembership, nil)
	if err != nil {
		return err
	}
	memberBox, err := mailbox(mailstore.MailboxKindPersonal, "Orbit Member", "member", &memberMembership, nil)
	if err != nil {
		return err
	}
	support, err := mailbox(mailstore.MailboxKindShared, "Support", "support", nil,
		[]id.ID{developerMembership, memberMembership})
	if err != nil {
		return err
	}

	intake := New(store, seedMaxMessageBytes)
	for _, seed := range []struct {
		target   seedMailbox
		messages []seedMessage
	}{{dev, developerMessages}, {memberBox, memberMessages}, {support, supportMessages}} {
		var count int64
		if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM mail_threads WHERE mailbox_id = "+
			"(SELECT mailbox_id FROM mail_addresses WHERE id = $1)", seed.target.addressID.String()).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			continue
		}
		for _, message := range seed.messages {
			if err := seedDeliver(ctx, intake, store, workspaceID, seed.target, message); err != nil {
				return err
			}
		}
	}
	return nil
}

// setMailEnabled is InstanceSettingsRepository::set_mail_enabled(actor, true).
func setMailEnabled(ctx context.Context, database *db.Database, actor id.ID, now timestamp.Millis) error {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE instance_settings SET mail_enabled = $1, updated_at = $2 WHERE id = 1",
		int64(1), now.Int64()); err != nil {
		return err
	}
	if err := audit.RecordGlobal(ctx, tx, audit.Entry{ActorID: &actor, Action: "instance.mail_updated",
		Outcome: audit.Success, ResourceType: "installation", RequestID: seedRequestID,
		Metadata: map[string]any{"mail_enabled": true}, Now: now}); err != nil {
		return err
	}
	return tx.Commit()
}

func idOf(ctx context.Context, database *db.Database, query string, args ...any) (*id.ID, error) {
	var text string
	err := database.Pool().QueryRowContext(ctx, query, args...).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	parsed, err := id.Parse(text)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func membershipOf(ctx context.Context, database *db.Database, workspaceID, userID id.ID) (id.ID, error) {
	found, err := idOf(ctx, database, "SELECT id FROM memberships WHERE workspace_id = $1 AND user_id = $2",
		workspaceID.String(), userID.String())
	if err != nil {
		return id.ID{}, err
	}
	if found == nil {
		return id.ID{}, errors.New("the seed user is not in the workspace")
	}
	return *found, nil
}

// seedDeliver stores the message as the SMTP listener does (it passed SPF, DKIM and DMARC) and files it.
func seedDeliver(ctx context.Context, intake *MailIntake, store *mailstore.Store, workspaceID id.ID,
	target seedMailbox, message seedMessage) error {
	senderDomain := message.from[strings.LastIndexByte(message.from, '@')+1:]
	rcpt := target.localPart + "@" + SeedDomain
	raw := strings.ReplaceAll(strings.ReplaceAll(message.raw, "{rcpt}", rcpt), "\n", "\r\n")
	from := message.from
	helo := "mx." + senderDomain
	receipts, err := intake.Accept(ctx, InboundMessage{
		Source:     Source{Kind: SourceSmtp},
		Raw:        []byte(raw),
		MailFrom:   &from,
		Recipients: []Recipient{{Kind: RecipientMailbox, WorkspaceID: workspaceID, AddressID: target.addressID, Rcpt: rcpt}},
		PeerIP:     netip.AddrFrom4([4]byte{192, 0, 2, 1}),
		Helo:       helo,
		Auth: mail.AuthOutcome{Spf: mail.VerdictPass, Dkim: mail.VerdictPass, Dmarc: mail.DmarcVerdictPass,
			AlignedDomain: &senderDomain, SpfDomain: &senderDomain, DkimDomain: &senderDomain,
			FromDomain: &senderDomain},
	})
	if err != nil {
		return err
	}
	for _, receipt := range receipts {
		if _, err := store.Ingest(ctx, receipt, timestamp.Now()); err != nil {
			return err
		}
	}
	return nil
}

// seedMessage is (envelope sender, raw message): {rcpt} is the mailbox's address.
type seedMessage struct{ from, raw string }

// Oldest first.
var developerMessages = []seedMessage{
	{"news@updates.example", `From: Orbit Weekly <news@updates.example>
To: {rcpt}
Subject: This week: keyboard shortcuts everywhere
Date: Mon, 16 Nov 2026 08:00:00 +0000
Message-ID: <weekly-46@updates.example>
MIME-Version: 1.0
Content-Type: text/html; charset=utf-8

<h1>Keyboard shortcuts everywhere</h1>
<p>Press <b>?</b> on any page to see what you can do without the mouse.</p>
<p><a href="https://updates.example/46">Read the full issue</a></p>
`},
	{"billing@vendor.example", `From: Vendor Billing <billing@vendor.example>
To: {rcpt}
Subject: Invoice 2041
Date: Tue, 17 Nov 2026 10:15:00 +0000
Message-ID: <invoice-2041@vendor.example>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary="seed"

--seed
Content-Type: text/plain; charset=utf-8

Hello,

the invoice for November is attached. Payment is due in 30 days.

Vendor Billing
--seed
Content-Type: application/pdf; name="invoice-2041.pdf"
Content-Disposition: attachment; filename="invoice-2041.pdf"
Content-Transfer-Encoding: base64

JVBERi0xLjQKJcTl8uXrp/Og0MTGCjEgMCBvYmoKPDwgL1R5cGUgL0NhdGFsb2cgPj4KZW5kb2JqCnRyYWlsZXIKPDwgL1Jvb3QgMSAwIFIgPj4KJSVFT0YK
--seed--
`},
	{"dana@acme.example", `From: Dana Whitfield <dana@acme.example>
To: {rcpt}
Cc: Lee Park <lee@acme.example>, Orbit Member <member@orbit.test>
Subject: Quarterly report draft
Date: Thu, 19 Nov 2026 09:30:00 +0000
Message-ID: <report-1@acme.example>

Hi,

the draft of the quarterly report is ready. Can you check the numbers in
section 3 before Friday? Lee has the source data if you need it.

Thanks,
Dana
`},
	{"lee@acme.example", `From: Lee Park <lee@acme.example>
To: Dana Whitfield <dana@acme.example>, {rcpt}
Cc: Orbit Member <member@orbit.test>
Subject: Re: Quarterly report draft
Date: Thu, 19 Nov 2026 11:05:00 +0000
Message-ID: <report-2@acme.example>
In-Reply-To: <report-1@acme.example>
References: <report-1@acme.example>

The source data is in the shared folder, file q3-final.xlsx.
One note: the March revenue line still has the old exchange rate.

Lee

On Thu, 19 Nov 2026, Dana Whitfield wrote:
> the draft of the quarterly report is ready. Can you check the numbers in
> section 3 before Friday?
`},
	{"sam@customer.example", `From: Sam Rivera <sam@customer.example>
To: {rcpt}
Subject: Demo next week?
Date: Fri, 20 Nov 2026 14:20:00 +0000
Message-ID: <demo-1@customer.example>

Hello,

could we do a 30 minute demo next Tuesday or Wednesday afternoon?

Best,
Sam
`},
}

var memberMessages = []seedMessage{{"dana@acme.example", `From: Dana Whitfield <dana@acme.example>
To: {rcpt}
Subject: Welcome aboard
Date: Fri, 20 Nov 2026 09:00:00 +0000
Message-ID: <welcome-1@acme.example>

Welcome to the project! Your access to the shared folder is ready.
`}}

var supportMessages = []seedMessage{{"sam@customer.example", `From: Sam Rivera <sam@customer.example>
To: {rcpt}
Subject: Cannot sign in after the update
Date: Sat, 21 Nov 2026 07:45:00 +0000
Message-ID: <support-1@customer.example>

Hi,

since this morning's update the sign-in page says my password is wrong.
I reset it twice. Can you help?

Sam
`}}
