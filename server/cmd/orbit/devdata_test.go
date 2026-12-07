package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/testdb"
)

// A reset deletes the attachment folder, so a layout where that folder holds the database, the backups or the
// working directory must be refused before anything is deleted.
func TestResetRefusesAnAttachmentFolderThatHoldsOtherData(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	t.Chdir(dir)
	layout := func(database, attachments, backups string) config.Config {
		var cfg config.Config
		cfg.Data.Database, cfg.Data.Attachments, cfg.Data.Backups = database, attachments, backups
		return cfg
	}
	for name, cfg := range map[string]config.Config{
		"database inside":    layout(filepath.Join(dir, "files/orbit.sqlite"), filepath.Join(dir, "files"), filepath.Join(dir, "backups")),
		"working directory":  layout(filepath.Join(elsewhere, "orbit.sqlite"), ".", filepath.Join(elsewhere, "backups")),
		"backups inside":     layout(filepath.Join(dir, "orbit.sqlite"), "files", "files/backups"),
		"same as backups":    layout(filepath.Join(dir, "orbit.sqlite"), "data", "data"),
		"inside the backups": layout(filepath.Join(dir, "orbit.sqlite"), "backups/files", "backups"),
		"above the root":     layout(filepath.Join(dir, "orbit.sqlite"), "/../../files", "backups"),
		"the root":           layout(filepath.Join(dir, "orbit.sqlite"), "/", "backups"),
	} {
		if err := validateResetPaths(cfg); err == nil || !strings.HasPrefix(err.Error(), "unsafe attachment path for reset") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := os.Symlink(dir, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := validateResetPaths(layout(filepath.Join(elsewhere, "orbit.sqlite"), "link", filepath.Join(elsewhere, "backups"))); err == nil {
		t.Error("a symlink to the working directory was accepted")
	}
	if err := validateResetPaths(layout("data/orbit.sqlite", "data/files", "data/backups")); err != nil {
		t.Errorf("the default layout: %v", err)
	}
}

// The dev seed runs on every start of the dev server, so a second run must add nothing.
func TestSeedRunsAgainWithoutAddingData(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		var cfg config.Config
		key := config.AppKey{1}
		cfg.AppKey = &key
		cfg.Data.Attachments = t.TempDir()
		ctx := context.Background()
		counts := func() string {
			var out []string
			for _, table := range []string{"users", "workspaces", "memberships", "projects", "tasks", "chat_messages",
				"mail_messages", "task_fields"} {
				var n int64
				if err := database.Pool().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
					t.Fatal(err)
				}
				out = append(out, table+"="+strings.Repeat("|", int(n)))
			}
			return strings.Join(out, " ")
		}
		if _, err := installSeedData(ctx, database, cfg); err != nil {
			t.Fatal(err)
		}
		first := counts()
		if !strings.Contains(first, "tasks=| ") || !strings.Contains(first, "users=|| ") {
			t.Fatalf("first run: %s", first)
		}
		output, err := installSeedData(ctx, database, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if second := counts(); second != first {
			t.Errorf("second run changed the data:\n%s\n%s", first, second)
		}
		if !strings.HasPrefix(output, "development seed data installed\n") {
			t.Errorf("output: %q", output)
		}
	})
}
