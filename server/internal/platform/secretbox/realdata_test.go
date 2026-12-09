package secretbox

// A proof on a copy of a real database that Orbit 0.5.1 wrote: every sealed value that the app key opens
// directly, and the raw mail messages under the workspace data keys that it seals. Set ORBIT_PROOF_DB (an SQLite
// copy), ORBIT_PROOF_ATTACHMENTS (its attachment directory) and ORBIT_APP_KEY; the test skips without them and
// prints only counts.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

func TestOpensSecretsThatRustSealed(t *testing.T) {
	path, attachments := os.Getenv("ORBIT_PROOF_DB"), os.Getenv("ORBIT_PROOF_ATTACHMENTS")
	appKey, ok := config.ParseAppKey(os.Getenv("ORBIT_APP_KEY"))
	if path == "" || !ok {
		t.Skip("set ORBIT_PROOF_DB and ORBIT_APP_KEY")
	}
	key := (*[32]byte)(&appKey)
	database, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	type sealed struct {
		what string
		aad  string
		raw  []byte
	}
	var values []sealed
	collect := func(what, query string) {
		rows, err := database.Query(query)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		defer rows.Close()
		for rows.Next() {
			var v sealed
			if err := rows.Scan(&v.aad, &v.raw); err != nil {
				t.Fatal(err)
			}
			v.what = what
			values = append(values, v)
		}
	}
	collect("mail key", "SELECT 'mail-key:' || workspace_id, key_sealed FROM mail_keys")
	collect("DKIM key", "SELECT 'dkim:' || domain_id || ':' || selector, private_sealed FROM mail_dkim_keys")
	collect("send route", "SELECT 'mail-route:' || id, secrets FROM mail_send_routes WHERE secrets IS NOT NULL")
	collect("mail provider", "SELECT 'mail-provider:' || id, secrets FROM mail_providers WHERE secrets IS NOT NULL")
	collect("ACME account", "SELECT 'mail-acme-account', account_sealed FROM mail_certificate WHERE account_sealed IS NOT NULL")
	collect("certificate key", "SELECT 'mail-cert', key_sealed FROM mail_certificate WHERE key_sealed IS NOT NULL")
	collect("DNS token", "SELECT 'mail-dns-provider', dns_token_sealed FROM mail_certificate WHERE dns_token_sealed IS NOT NULL")
	collect("SMTP password", "SELECT '', smtp_password FROM instance_settings WHERE smtp_password IS NOT NULL")
	collect("S3 secret", "SELECT '', s3_secret_access_key FROM instance_settings WHERE s3_secret_access_key IS NOT NULL")
	opened := map[string]int{}
	for _, v := range values {
		if _, err := Open(key, []byte(v.aad), v.raw); err != nil {
			t.Errorf("%s: %v", v.what, err)
			continue
		}
		opened[v.what]++
	}
	total := 0
	for _, n := range opened {
		total += n
	}
	t.Logf("opened %d of %d sealed values: %v", total, len(values), opened)

	// Raw mail: the receipt's blob, sealed with its workspace's data key (itself sealed with the app key).
	if attachments == "" {
		return
	}
	rows, err := database.Query("SELECT r.id, r.raw_sha256, b.storage_key, k.workspace_id, k.key_sealed " +
		"FROM mail_receipts r JOIN attachment_blobs b ON b.id = r.blob_id " +
		"JOIN mail_keys k ON k.workspace_id = r.workspace_id AND k.version = r.key_version")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	messages := 0
	for rows.Next() {
		var receipt, rawSHA, storageKey, workspace string
		var keySealed []byte
		if err := rows.Scan(&receipt, &rawSHA, &storageKey, &workspace, &keySealed); err != nil {
			t.Fatal(err)
		}
		dataKey, err := Open(key, []byte("mail-key:"+workspace), keySealed)
		if err != nil || len(dataKey) != 32 {
			t.Fatalf("data key of %s: %v", workspace, err)
		}
		blob, err := os.ReadFile(filepath.Join(attachments, storageKey))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := Open((*[32]byte)(dataKey), []byte("mail-raw:"+receipt), blob)
		if err != nil {
			t.Errorf("raw message %s: %v", receipt, err)
			continue
		}
		digest := sha256.Sum256(raw)
		if hex.EncodeToString(digest[:]) != rawSHA {
			t.Errorf("raw message %s: sha256 differs from raw_sha256", receipt)
			continue
		}
		messages++
	}
	t.Logf("opened %d raw mail messages, each matching its raw_sha256", messages)
}
