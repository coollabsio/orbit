package mailintake

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/mail"
	"github.com/coollabsio/orbit/server/internal/mailstore"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// TestParityDumpReceipt prints the opened raw of receipt ORBIT_D7B_RECEIPT in the SQLite database
// ORBIT_D7B_PARITY_DB (attachments in ORBIT_D7B_PARITY_FILES, key in ORBIT_APP_KEY), for a comparison of what
// two listeners stored. Skipped without those variables.
func TestParityDumpReceipt(t *testing.T) {
	path, dir, receipt, key := os.Getenv("ORBIT_D7B_PARITY_DB"), os.Getenv("ORBIT_D7B_PARITY_FILES"),
		os.Getenv("ORBIT_D7B_RECEIPT"), os.Getenv("ORBIT_APP_KEY")
	if path == "" || dir == "" || receipt == "" || key == "" {
		t.Skip("parity variables not set")
	}
	ctx := context.Background()
	database, err := db.Open(ctx, db.NewConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	appKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(appKey) != 32 {
		t.Fatal("bad app key")
	}
	limits, _ := files.NewUploadLimits(1<<30, 1<<30)
	mutations := files.NewAttachmentMutationCoordinator()
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(dir), mutations, limits)
	store := mailstore.NewStore(database, uploads, [32]byte(appKey))
	receiptID, err := id.Parse(receipt)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := store.ReadSentRaw(ctx, receiptID)
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout.Write(raw)
}

// TestParitySendDraft creates and sends, as test@example.com, the draft in the JSON file ORBIT_D7B_DRAFT (the
// API's create body) in the database ORBIT_D7B_PARITY_DB, for the Go server's job worker to release and deliver.
func TestParitySendDraft(t *testing.T) {
	path, dir, draftFile, key := os.Getenv("ORBIT_D7B_PARITY_DB"), os.Getenv("ORBIT_D7B_PARITY_FILES"),
		os.Getenv("ORBIT_D7B_DRAFT"), os.Getenv("ORBIT_APP_KEY")
	if path == "" || dir == "" || draftFile == "" || key == "" {
		t.Skip("parity variables not set")
	}
	ctx := context.Background()
	database, err := db.Open(ctx, db.NewConfig(path))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	appKey, _ := base64.StdEncoding.DecodeString(key)
	limits, _ := files.NewUploadLimits(1<<30, 1<<30)
	uploads := files.NewUploadService(database, files.NewLocalBlobStore(dir), files.NewAttachmentMutationCoordinator(),
		limits)
	store := mailstore.NewStore(database, uploads, [32]byte(appKey))
	var body struct {
		FromAddressID string   `json:"from_address_id"`
		To            []string `json:"to"`
		Cc            []string `json:"cc"`
		Subject       string   `json:"subject"`
		BodyHTML      string   `json:"body_html"`
	}
	raw, err := os.ReadFile(draftFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	var membership, workspace string
	if err := database.Pool().QueryRowContext(ctx, "SELECT m.id, m.workspace_id FROM memberships m "+
		"JOIN users u ON u.id = m.user_id JOIN mail_addresses a ON a.id = $1 "+
		"JOIN mailboxes b ON b.id = a.mailbox_id WHERE u.email = 'test@example.com' "+
		"AND m.workspace_id = b.workspace_id", body.FromAddressID).Scan(&membership, &workspace); err != nil {
		t.Fatal(err)
	}
	membershipID, _ := id.Parse(membership)
	workspaceID, _ := id.Parse(workspace)
	from, _ := id.Parse(body.FromAddressID)
	draft, _, err := store.CreateDraft(ctx, membershipID, workspaceID, mailstore.NewDraft{Mode: mailstore.DraftModeNew,
		FromAddressID: &from, To: &body.To, Cc: &body.Cc, Subject: &body.Subject, BodyHTML: &body.BodyHTML})
	if err != nil {
		t.Fatal(err)
	}
	now, err := store.DatabaseNow(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sent, err := store.SendDraft(ctx, membershipID, draft.ID, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("outbound %s", sent.ID)
}

// TestParityDkim checks the DKIM signature of each message file in ORBIT_D7B_EML (space-separated) against the
// public key ORBIT_D7B_DKIM_KEY for selector ORBIT_D7B_DKIM_SELECTOR of domain ORBIT_D7B_DKIM_DOMAIN.
func TestParityDkim(t *testing.T) {
	files, key, selector, domain := os.Getenv("ORBIT_D7B_EML"), os.Getenv("ORBIT_D7B_DKIM_KEY"),
		os.Getenv("ORBIT_D7B_DKIM_SELECTOR"), os.Getenv("ORBIT_D7B_DKIM_DOMAIN")
	if files == "" || key == "" {
		t.Skip("parity variables not set")
	}
	dns := mail.NewStaticDns().Txt(selector+"._domainkey."+domain, "v=DKIM1; k=rsa; p="+key)
	auth, err := mail.AuthenticatorWithStaticDns(dns)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range strings.Fields(files) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		outcome := auth.Check(context.Background(), raw, netip.MustParseAddr("192.0.2.1"), "mx."+domain,
			"bounce@"+domain)
		t.Logf("%s: dkim=%s dkim_domain=%v", file, outcome.Dkim, *outcome.DkimDomain)
		if outcome.Dkim != mail.VerdictPass {
			t.Errorf("%s: DKIM %s", file, outcome.Dkim)
		}
	}
}
