package backup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
)

func seal(t *testing.T, key dataKey, path string, data []byte, piece int) []byte {
	t.Helper()
	s, err := key.sealer(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for len(data) > 0 {
		n := min(piece, len(data))
		if out, err = s.update(data[:n], out); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
	if out, err = s.finish(out); err != nil {
		t.Fatal(err)
	}
	return out
}

func open(key dataKey, path string, data []byte, piece int) ([]byte, error) {
	o := key.opener(path)
	var out []byte
	var err error
	for len(data) > 0 {
		n := min(piece, len(data))
		if out, err = o.update(data[:n], out); err != nil {
			return nil, err
		}
		data = data[n:]
	}
	return o.finish(out)
}

// Sizes at and around the chunk edges: the STREAM layout must stay byte-compatible with existing backups.
func TestStreamRoundTripsAnySizeInAnyPieces(t *testing.T) {
	key, _ := generateDataKey()
	for _, size := range []int{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3 * chunkSize, 3*chunkSize + 5} {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(i % 253)
		}
		for _, piece := range []int{1000, 7, chunkSize, chunkSize + tagSize, 1 << 20} {
			sealed := seal(t, key, "attachments/a", data, piece)
			chunks := (max(len(data), 1) + chunkSize - 1) / chunkSize
			if len(sealed) != noncePrefixSize+len(data)+chunks*tagSize {
				t.Fatalf("size %d: sealed %d bytes", size, len(sealed))
			}
			opened, err := open(key, "attachments/a", sealed, piece)
			if err != nil || !bytes.Equal(opened, data) {
				t.Fatalf("size %d piece %d: %v", size, piece, err)
			}
		}
	}
}

func TestTruncationTamperingAndAnotherPathFail(t *testing.T) {
	key, _ := generateDataKey()
	data := bytes.Repeat([]byte{3}, 2*chunkSize+10)
	sealed := seal(t, key, "database.sqlite", data, 4096)
	other, _ := generateDataKey()
	flipped := append([]byte(nil), sealed...)
	flipped[noncePrefixSize+5] ^= 1
	for name, attempt := range map[string]func() ([]byte, error){
		"truncated": func() ([]byte, error) {
			return open(key, "database.sqlite", sealed[:noncePrefixSize+2*(chunkSize+tagSize)], 4096)
		},
		"flipped":     func() ([]byte, error) { return open(key, "database.sqlite", flipped, 4096) },
		"other path":  func() ([]byte, error) { return open(key, "attachments/database.sqlite", sealed, 4096) },
		"other key":   func() ([]byte, error) { return open(other, "database.sqlite", sealed, 4096) },
		"prefix only": func() ([]byte, error) { return open(key, "database.sqlite", sealed[:3], 4096) },
	} {
		if _, err := attempt(); !IsKind(err, KindCrypto) {
			t.Errorf("%s: %v", name, err)
		}
	}
	appKey := [32]byte{1}
	sealedKey, _ := key.seal(&appKey, "backup-a")
	if opened, ok := openDataKey(sealedKey, &appKey, "backup-a"); !ok || opened != key {
		t.Fatal("the sealed key does not open")
	}
	if _, ok := openDataKey(sealedKey, &appKey, "backup-b"); ok {
		t.Fatal("the sealed key opened for another backup")
	}
}

func TestCopyFieldDecodesPostgresText(t *testing.T) {
	for input, want := range map[string]string{
		``: ``, `\\N`: `\N`, `a\tb\nc\rd\\e\bf\fg\vh`: "a\tb\nc\rd\\e\bf\fg\vh", `\"`: `"`,
		`\101\x42\7`: "AB\a", `\303\251`: "é", `\xc3\xA9`: "é", `\xg`: "xg", `trailing\`: `trailing\`,
	} {
		if got := copyField([]byte(input)); got == nil || *got != want {
			t.Errorf("copyField(%q) = %v, want %q", input, got, want)
		}
	}
	if copyField([]byte(`\N`)) != nil {
		t.Error(`\N is not NULL`)
	}
}

// A backup of an SQLite database with attachments restores to the same rows and files, and a changed file
// fails verify.
func TestSqliteBackupRestoresAndVerifyFindsChanges(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	attachments := filepath.Join(root, "attachments")
	os.MkdirAll(filepath.Join(attachments, "blobs", "w"), 0o755)
	os.WriteFile(filepath.Join(attachments, "blobs", "w", "a-1"), []byte("x"), 0o644)
	database, err := db.Open(ctx, db.NewConfig(filepath.Join(root, "orbit.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	runner := db.NewRunner("test", []db.Migration{{Version: 1, SQL: "CREATE TABLE notes (body TEXT); INSERT INTO notes VALUES ('kept');"}})
	if _, err := db.RunGuarded(ctx, database, runner); err != nil {
		t.Fatal(err)
	}
	appKey := config.AppKey{9}
	service, err := NewService(filepath.Join(root, "backups"), attachments, "test")
	if err != nil {
		t.Fatal(err)
	}
	service.WithAppKey(&appKey)
	snapshot, err := service.Create(ctx, database)
	database.Close()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Manifest.Encryption == nil || len(snapshot.Manifest.Files) != 2 {
		t.Fatalf("manifest %+v", snapshot.Manifest)
	}
	reader, err := service.SnapshotReader(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := reader.Rows(ctx, "notes", []string{"body"}, func(SnapshotRow) bool { return true })
	if body, _ := rows[0].Get("body"); err != nil || len(rows) != 1 || body != "kept" {
		t.Fatalf("reader rows %v, %v", rows, err)
	}
	if blob, found, err := reader.Attachment("blobs/w/a-1"); err != nil || !found || string(blob) != "x" {
		t.Fatalf("reader attachment %q %v %v", blob, found, err)
	}
	reader.Close()

	target := filepath.Join(root, "restored")
	if err := service.RestoreTo(ctx, snapshot.ID, filepath.Join(target, "orbit.sqlite"), filepath.Join(target, "attachments")); err != nil {
		t.Fatal(err)
	}
	if blob, _ := os.ReadFile(filepath.Join(target, "attachments", "blobs", "w", "a-1")); string(blob) != "x" {
		t.Fatalf("restored attachment %q", blob)
	}
	restored, err := db.Open(ctx, db.NewConfig(filepath.Join(target, "orbit.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	var body string
	if err := restored.Pool().QueryRow("SELECT body FROM notes").Scan(&body); err != nil || body != "kept" {
		t.Fatalf("restored row %q, %v", body, err)
	}
	restored.Close()

	os.WriteFile(filepath.Join(snapshot.Path, "attachments", "blobs", "w", "a-1"), []byte("changed"), 0o644)
	if _, err := service.Verify(ctx, snapshot.ID); !IsKind(err, KindChecksumMismatch) {
		t.Fatalf("verify of a changed snapshot: %v", err)
	}
	other := config.AppKey{8}
	service.WithAppKey(&other)
	if err := service.RestoreTo(ctx, snapshot.ID, filepath.Join(root, "x.sqlite"), filepath.Join(root, "x")); err == nil {
		t.Fatal("restored a damaged snapshot")
	}
}

// A destructive migration runs only after the runner's pre-migration backup, also on a fresh database.
func TestADestructiveMigrationIsBackedUpFirst(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Data.Backups, cfg.Data.Attachments = filepath.Join(root, "backups"), filepath.Join(root, "attachments")
	database, err := db.Open(ctx, db.NewConfig(filepath.Join(root, "orbit.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	runner := db.NewRunner("test", []db.Migration{{Version: 1, SQL: "CREATE TABLE a (id INTEGER);", Destructive: true}}).
		WithPreMigrationBackup(PreMigrationBackup(cfg, "test"))
	if _, err := db.RunGuarded(ctx, database, runner); err != nil {
		t.Fatal(err)
	}
	service, _ := NewService(cfg.Data.Backups, cfg.Data.Attachments, "test")
	if list, err := service.ListPreMigration(); err != nil || len(list) != 1 || list[0].Manifest.Kind != PreMigration {
		t.Fatalf("pre-migration backups %v, %v", list, err)
	}
}
