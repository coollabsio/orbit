package orbitimport

// Drive in the workspace export archive and in the Orbit import (drive_export.rs): who sees what in an export, and
// a tree that survives the trip into another workspace. Each test has a source and a target workspace, each in its
// own database (two SQLite files, or two Postgres databases).

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/coollabsio/orbit/server/internal/drive"
	"github.com/coollabsio/orbit/server/internal/obsidian"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/taskimport"
	"github.com/coollabsio/orbit/server/internal/testdb"
	"github.com/coollabsio/orbit/server/internal/workspaceexport"
)

// driveWorld is a workspace "Orbit" of owner@example.com ("Owner") with its blob store (the drive_fixture of the
// Rust tests).
type driveWorld struct {
	t       *testing.T
	db      *db.Database
	blobs   *files.LocalBlobStore
	uploads *files.UploadService
	ws      id.ID
	owner   id.ID
}

func newDriveWorld(t *testing.T, database *db.Database) *driveWorld {
	t.Helper()
	limits, err := files.NewUploadLimits(1024*1024, 4*1024*1024)
	if err != nil {
		t.Fatal(err)
	}
	blobs := files.NewLocalBlobStore(t.TempDir())
	w := &driveWorld{t: t, db: database, blobs: blobs,
		uploads: files.NewUploadService(database, blobs, files.NewAttachmentMutationCoordinator(), limits)}
	w.owner = testdb.User(t, database, "owner@example.com")
	w.exec("UPDATE users SET display_name = 'Owner' WHERE id = $1", w.owner)
	w.ws = testdb.Workspace(t, database, w.owner, "Orbit")
	return w
}

// eachDriveBackend runs test with a source and a target world, on SQLite and on Postgres.
func eachDriveBackend(t *testing.T, test func(t *testing.T, source, target *driveWorld)) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		second := testdb.Sqlite(t)
		if database.Backend() == db.Postgres {
			second = testdb.Postgres(t, os.Getenv("ORBIT_TEST_POSTGRES_URL"))
		}
		test(t, newDriveWorld(t, database), newDriveWorld(t, second))
	})
}

func (w *driveWorld) exec(query string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Pool().ExecContext(context.Background(), query, args...); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
}

func (w *driveWorld) count(query string, args ...any) int64 {
	w.t.Helper()
	var n int64
	if err := w.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
	return n
}

func (w *driveWorld) text(query string, args ...any) string {
	w.t.Helper()
	var value string
	if err := w.db.Pool().QueryRowContext(context.Background(), query, args...).Scan(&value); err != nil {
		w.t.Fatalf("%s: %v", query, err)
	}
	return value
}

func email(name string) string { return strings.ToLower(name) + "@example.com" }

// member adds name@example.com with role (member or guest).
func (w *driveWorld) member(name, role string) id.ID {
	w.t.Helper()
	userID := testdb.User(w.t, w.db, email(name))
	w.exec("UPDATE users SET display_name = $1 WHERE id = $2", name, userID)
	testdb.Member(w.t, w.db, w.ws, userID, role)
	return userID
}

func (w *driveWorld) insertDrive(kind string, owner *id.ID, name *string) id.ID {
	w.t.Helper()
	driveID := id.New()
	w.exec("INSERT INTO drives (id, workspace_id, kind, owner_user_id, name, created_by, created_at, updated_at, "+
		"version) VALUES ($1, $2, $3, $4, $5, $6, $7, $7, 0)", driveID, w.ws, kind, owner, name, w.owner,
		timestamp.Now())
	return driveID
}

func (w *driveWorld) personalDrive(owner id.ID) id.ID { return w.insertDrive("personal", &owner, nil) }

func (w *driveWorld) sharedDrive(name string) id.ID { return w.insertDrive("shared", nil, &name) }

func (w *driveWorld) driveMember(driveID, userID id.ID, role string) {
	w.t.Helper()
	w.exec("INSERT INTO drive_members (drive_id, user_id, role, added_by, created_at) VALUES ($1, $2, $3, $4, $5)",
		driveID, userID, role, w.owner, timestamp.Now())
}

// item inserts a folder (a file without bytes when folder is false) and returns its id.
func (w *driveWorld) item(driveID id.ID, parent *id.ID, name string, folder bool) id.ID {
	w.t.Helper()
	itemID := id.New()
	kind := "file"
	if folder {
		kind = "folder"
	}
	w.exec("INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, name_key, created_by, "+
		"updated_by, created_at, updated_at, version) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9, $9, 0)",
		itemID, w.ws, driveID, parent, kind, name, drive.NameKey(name), w.owner, timestamp.Now())
	return itemID
}

// storeBlob stores data as a blob of the workspace and returns its id.
func (w *driveWorld) storeBlob(data []byte) id.ID {
	w.t.Helper()
	ctx := context.Background()
	finalization, err := w.uploads.BeginFinalization(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	defer finalization.Close()
	prepared, err := finalization.PrepareBytes(ctx, w.ws, data)
	if err != nil {
		w.t.Fatal(err)
	}
	tx, err := w.db.ImmediateTransaction(ctx)
	if err != nil {
		w.t.Fatal(err)
	}
	defer tx.Rollback()
	blob, err := finalization.FinalizeBytesInTransaction(ctx, tx, prepared)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		w.t.Fatal(err)
	}
	return blob.ID
}

// file is a file with data in parent of driveID.
func (w *driveWorld) file(driveID id.ID, parent *id.ID, name string, data []byte) id.ID {
	w.t.Helper()
	itemID := w.item(driveID, parent, name, false)
	w.exec("UPDATE drive_items SET blob_id = $1, media_type = 'text/plain', byte_size = $2 WHERE id = $3",
		w.storeBlob(data), int64(len(data)), itemID)
	return itemID
}

func (w *driveWorld) share(itemID, userID id.ID, role string) {
	w.t.Helper()
	w.exec("INSERT INTO drive_shares (item_id, user_id, role, shared_by, created_at) VALUES ($1, $2, $3, $4, $5)",
		itemID, userID, role, w.owner, timestamp.Now())
}

type entries map[string][]byte

// export runs an export as actor and returns the archive's path and entries.
func (w *driveWorld) export(actor id.ID, mode workspaceexport.ExportMode) (string, entries) {
	w.t.Helper()
	ctx := context.Background()
	root := w.t.TempDir()
	service := workspaceexport.NewService(w.db, w.blobs, files.NewObjectStorage(), root, "https://orbit.test",
		"test")
	created, err := service.Start(ctx, w.ws, actor, mode, "test")
	if err != nil {
		w.t.Fatal(err)
	}
	if err := service.Run(ctx, created.ID); err != nil {
		w.t.Fatal(err)
	}
	path := filepath.Join(root, "exports", w.ws.String(), created.ID.String()+".zip")
	reader, err := zip.OpenReader(path)
	if err != nil {
		w.t.Fatal(err)
	}
	defer reader.Close()
	all := entries{}
	for _, file := range reader.File {
		opened, err := file.Open()
		if err != nil {
			w.t.Fatal(err)
		}
		all[file.Name], err = io.ReadAll(opened)
		opened.Close()
		if err != nil {
			w.t.Fatal(err)
		}
	}
	return path, all
}

func (e entries) json(t *testing.T, path string, dst any) {
	t.Helper()
	data, ok := e[path]
	if !ok {
		t.Fatalf("%s is not in the archive", path)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// driveNames is "kind/name" of the exported drives, sorted.
func (e entries) driveNames(t *testing.T) []string {
	t.Helper()
	names := []string{}
	if _, ok := e["drive/drives.json"]; !ok {
		return names
	}
	var index struct {
		Drives []struct {
			Kind string  `json:"kind"`
			Name *string `json:"name"`
		} `json:"drives"`
	}
	e.json(t, "drive/drives.json", &index)
	for _, d := range index.Drives {
		name := ""
		if d.Name != nil {
			name = *d.Name
		}
		names = append(names, d.Kind+"/"+name)
	}
	sort.Strings(names)
	return names
}

// itemNames is the names of every exported item, sorted.
func (e entries) itemNames(t *testing.T) []string {
	t.Helper()
	names := []string{}
	for path := range e {
		if strings.HasPrefix(path, "drive/") && strings.Contains(path, "/items-") {
			var items []struct {
				Name string `json:"name"`
			}
			e.json(t, path, &items)
			for _, item := range items {
				names = append(names, item.Name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func (e entries) anyContains(text string) bool {
	for _, data := range e {
		if bytes.Contains(data, []byte(text)) {
			return true
		}
	}
	return false
}

func sameList(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s: got %q, want %q", what, got, want)
	}
}

func TestFullExportExcludesOtherMembersMyDrive(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, w, _ *driveWorld) {
		bob := w.member("Bob", "member")
		mine := w.personalDrive(w.owner)
		w.file(mine, nil, "mine.txt", []byte("mine"))
		bobs := w.personalDrive(bob)
		w.file(bobs, nil, "bob-secret.txt", []byte("secret"))
		team := w.sharedDrive("Team")
		w.driveMember(team, w.owner, "manager")
		w.file(team, nil, "plan.txt", []byte("plan"))
		// The workspace owner is no member of this one, so it is not in the owner's export.
		other := w.sharedDrive("Other")
		w.driveMember(other, bob, "manager")
		w.file(other, nil, "other.txt", []byte("other"))

		_, archive := w.export(w.owner, workspaceexport.ModeFull)

		sameList(t, "drives", archive.driveNames(t), []string{"personal/", "shared/Team"})
		sameList(t, "items", archive.itemNames(t), []string{"mine.txt", "plan.txt"})
		for path := range archive {
			if strings.Contains(path, bobs.String()) {
				t.Fatalf("%s is in the archive", path)
			}
		}
		if archive.anyContains("bob-secret") {
			t.Fatal("Bob's My Drive is in the archive")
		}
		// The files are in the archive once, under files/.
		found := false
		for path := range archive {
			found = found || strings.HasPrefix(path, "files/") && strings.HasSuffix(path, "/plan.txt")
		}
		if !found {
			t.Fatal("no files/<blob>/plan.txt")
		}
		if !bytes.Contains(archive["README.txt"], []byte("drive/drives.json")) {
			t.Fatal("the README does not describe drive/drives.json")
		}
		// The format of the entries, as the Rust server wrote it.
		var index struct {
			Drives []map[string]any `json:"drives"`
		}
		archive.json(t, "drive/drives.json", &index)
		for _, d := range index.Drives {
			for _, field := range []string{"id", "kind", "name", "icon", "project_id", "owner", "created_by",
				"created_at", "members"} {
				if _, ok := d[field]; !ok {
					t.Fatalf("drive without %s: %v", field, d)
				}
			}
			if d["kind"] == "shared" {
				members := d["members"].([]any)
				member := members[0].(map[string]any)
				if len(members) != 1 || member["role"] != "manager" || member["user"].(map[string]any)["name"] != "Owner" {
					t.Fatalf("members: %v", members)
				}
				var items []map[string]any
				archive.json(t, "drive/"+d["id"].(string)+"/items-00001.json", &items)
				item := items[0]
				for _, field := range []string{"id", "parent_id", "kind", "name", "media_type", "size_bytes", "depth",
					"created_by", "updated_by", "created_at", "updated_at", "blob_id", "path", "shares"} {
					if _, ok := item[field]; !ok {
						t.Fatalf("item without %s: %v", field, item)
					}
				}
				if item["depth"] != float64(1) || item["size_bytes"] != float64(4) || item["kind"] != "file" ||
					!strings.HasPrefix(item["path"].(string), "files/") {
					t.Fatalf("item: %v", item)
				}
			}
		}
	})
}

func TestPersonalExportHasOnlyMyDrive(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, w, _ *driveWorld) {
		bob := w.member("Bob", "member")
		mine := w.personalDrive(bob)
		w.file(mine, nil, "bob.txt", []byte("bob"))
		owners := w.personalDrive(w.owner)
		w.file(owners, nil, "owner-secret.txt", []byte("secret"))
		team := w.sharedDrive("Team")
		w.driveMember(team, bob, "editor")
		w.file(team, nil, "plan.txt", []byte("plan"))

		_, archive := w.export(bob, workspaceexport.ModePersonal)

		sameList(t, "drives", archive.driveNames(t), []string{"personal/"})
		sameList(t, "items", archive.itemNames(t), []string{"bob.txt"})
		if archive.anyContains("owner-secret") {
			t.Fatal("the owner's My Drive is in the archive")
		}
	})
}

func TestExportSkipsProcessingItems(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, w, _ *driveWorld) {
		mine := w.personalDrive(w.owner)
		keep := w.item(mine, nil, "keep", true)
		w.file(mine, &keep, "ok.txt", []byte("ok"))
		processing := w.item(mine, nil, "processing.bin", false)
		w.exec("UPDATE drive_items SET status = 'processing' WHERE id = $1", processing)
		failed := w.item(mine, nil, "failed.bin", false)
		w.exec("UPDATE drive_items SET status = 'failed' WHERE id = $1", failed)
		trashed := w.item(mine, nil, "trashed", true)
		w.file(mine, &trashed, "inside.txt", []byte("inside"))
		w.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", trashed)
		gone := w.file(mine, nil, "gone.txt", []byte("gone"))
		w.exec("UPDATE drive_items SET trashed_at = 1 WHERE id = $1", gone)

		_, archive := w.export(w.owner, workspaceexport.ModeFull)

		sameList(t, "items", archive.itemNames(t), []string{"keep", "ok.txt"})
		var stored []string
		for path := range archive {
			if strings.HasPrefix(path, "files/") {
				stored = append(stored, path)
			}
		}
		if len(stored) != 1 {
			t.Fatalf("files: %v", stored)
		}
	})
}

func TestExportWritesItemsInPagesParentsFirst(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, w, _ *driveWorld) {
		team := w.sharedDrive("Big")
		w.driveMember(team, w.owner, "manager")
		folder := w.item(team, nil, "folder", true)
		ctx := context.Background()
		tx, err := w.db.ImmediateTransaction(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// 600 items in one folder: two pages, the folder first.
		for start := 0; start < 600; start += 200 {
			query := db.NewSqlBuilder("INSERT INTO drive_items (id, workspace_id, drive_id, parent_id, kind, name, " +
				"name_key, created_by, updated_by, created_at, updated_at, version) VALUES ")
			for index := start; index < start+200; index++ {
				if index > start {
					query.Push(", ")
				}
				name := fmt.Sprintf("f%04d", index)
				query.Push("(").PushBind(id.New().String()).Push(", ").PushBind(w.ws.String()).Push(", ").
					PushBind(team.String()).Push(", ").PushBind(folder.String()).Push(", 'folder', ").PushBind(name).
					Push(", ").PushBind(name).Push(", ").PushBind(w.owner.String()).Push(", ").
					PushBind(w.owner.String()).Push(", 1, 1, 0)")
			}
			if _, err := tx.ExecContext(ctx, query.SQL(), query.Args()...); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		_, archive := w.export(w.owner, workspaceexport.ModeFull)

		var first, second []map[string]any
		archive.json(t, "drive/"+team.String()+"/items-00001.json", &first)
		archive.json(t, "drive/"+team.String()+"/items-00002.json", &second)
		if len(first) != 500 || len(second) != 101 || first[0]["name"] != "folder" || first[0]["depth"] != float64(1) {
			t.Fatalf("pages of %d and %d, first %v", len(first), len(second), first[0])
		}
		if _, ok := archive["drive/"+team.String()+"/items-00003.json"]; ok {
			t.Fatal("a third page")
		}
	})
}

// importer runs Orbit imports into the target world as its owner.
type importer struct {
	w       *driveWorld
	service *Service
}

func (w *driveWorld) importer() *importer {
	return &importer{w: w, service: NewService(w.db, w.uploads,
		obsidian.NewArchiveStore(files.NewObjectStorage(), w.t.TempDir()),
		Settings{AppKey: &testAppKey, MaxFileBytes: 1024 * 1024, MaxArchiveBytes: 64 * 1024 * 1024,
			Version: "test"})}
}

// scan uploads the archive at path and reads it: the import's id and the drives of its tree.
func (i *importer) scan(path string) (id.ID, []TreeDrive) {
	t := i.w.t
	t.Helper()
	ctx := context.Background()
	upload, err := i.service.PrepareUpload(ctx, i.w.ws, i.w.owner)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upload.Path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	created, err := i.service.CreateUpload(ctx, i.w.ws, i.w.owner, upload, uint64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if err := i.service.RunFetch(ctx, created.ID, taskimport.JobRun{}); err != nil {
		t.Fatal(err)
	}
	ready, err := i.service.Get(ctx, i.w.ws, i.w.owner, created.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if ready.Status != StatusReady {
		t.Fatalf("status %s: %v", ready.Status, ready.Error)
	}
	return created.ID, ready.Tree.Drives
}

func (i *importer) runSelected(importID id.ID, driveIDs []string) OrbitImport {
	t := i.w.t
	t.Helper()
	ctx := context.Background()
	if _, err := i.service.Start(ctx, i.w.ws, i.w.owner, importID, Selection{DriveIDs: driveIDs}); err != nil {
		t.Fatal(err)
	}
	if err := i.service.RunImport(ctx, importID, taskimport.JobRun{}); err != nil {
		t.Fatal(err)
	}
	done, err := i.service.Get(ctx, i.w.ws, i.w.owner, importID, false)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != StatusCompleted {
		t.Fatalf("status %s: %v", done.Status, done.Error)
	}
	return done
}

// importAll imports the archive at path with every drive of the archive selected.
func (w *driveWorld) importAll(path string) OrbitImport {
	w.t.Helper()
	i := w.importer()
	importID, drives := i.scan(path)
	var ids []string
	for _, d := range drives {
		ids = append(ids, d.ID)
	}
	return i.runSelected(importID, ids)
}

// asPersonal is a copy of the archive whose manifest says it is a personal export, as a crafted upload would.
func asPersonal(t *testing.T, path string) string {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	out := strings.TrimSuffix(path, ".zip") + ".personal.zip"
	file, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	writer := zip.NewWriter(file)
	for _, entry := range reader.File {
		opened, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(opened)
		opened.Close()
		if err != nil {
			t.Fatal(err)
		}
		if entry.Name == "manifest.json" {
			var manifest map[string]any
			if err := json.Unmarshal(data, &manifest); err != nil {
				t.Fatal(err)
			}
			manifest["mode"] = "personal"
			if data, err = json.Marshal(manifest); err != nil {
				t.Fatal(err)
			}
		}
		created, err := writer.Create(entry.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := created.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

type placed struct {
	id     string
	parent *string
}

// itemsOf is name → (id, parent id) of the live items of the drive named driveName ("My Drive" for a personal
// one).
func (w *driveWorld) itemsOf(driveName string) map[string]placed {
	w.t.Helper()
	rows, err := w.db.Pool().QueryContext(context.Background(), "SELECT drive_items.name, drive_items.id, "+
		"drive_items.parent_id FROM drive_items JOIN drives ON drives.id = drive_items.drive_id "+
		"WHERE drives.workspace_id = $1 AND drives.deleted_at IS NULL AND drive_items.trashed_at IS NULL "+
		"AND COALESCE(drives.name, 'My Drive') = $2", w.ws, driveName)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	items := map[string]placed{}
	for rows.Next() {
		var name string
		var item placed
		if err := rows.Scan(&name, &item.id, &item.parent); err != nil {
			w.t.Fatal(err)
		}
		items[name] = item
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
	return items
}

func names(items map[string]placed) []string {
	list := []string{}
	for name := range items {
		list = append(list, name)
	}
	sort.Strings(list)
	return list
}

func (w *driveWorld) blobBytes(itemID string) string {
	w.t.Helper()
	key := w.text("SELECT attachment_blobs.storage_key FROM drive_items JOIN attachment_blobs "+
		"ON attachment_blobs.id = drive_items.blob_id WHERE drive_items.id = $1", itemID)
	reader, err := w.blobs.Open(context.Background(), key)
	if err != nil {
		w.t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		w.t.Fatal(err)
	}
	return string(data)
}

// pairs is "email role" of each row of query, sorted.
func (w *driveWorld) pairs(query string, args ...any) []string {
	w.t.Helper()
	rows, err := w.db.Pool().QueryContext(context.Background(), query, args...)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	list := []string{}
	for rows.Next() {
		var userEmail, role string
		if err := rows.Scan(&userEmail, &role); err != nil {
			w.t.Fatal(err)
		}
		list = append(list, userEmail+" "+role)
	}
	sort.Strings(list)
	return list
}

func (w *driveWorld) membersOf(driveName string) []string {
	return w.pairs("SELECT users.email, drive_members.role FROM drive_members "+
		"JOIN drives ON drives.id = drive_members.drive_id JOIN users ON users.id = drive_members.user_id "+
		"WHERE drives.workspace_id = $1 AND drives.name = $2", w.ws, driveName)
}

func (w *driveWorld) sharesOf(itemID string) []string {
	return w.pairs("SELECT users.email, drive_shares.role FROM drive_shares "+
		"JOIN users ON users.id = drive_shares.user_id WHERE drive_shares.item_id = $1", itemID)
}

func pair(name, role string) string { return email(name) + " " + role }

func parentIs(t *testing.T, items map[string]placed, name string, parent *string) {
	t.Helper()
	got := items[name].parent
	if (got == nil) != (parent == nil) || got != nil && *got != *parent {
		t.Fatalf("parent of %s: got %v, want %v", name, got, parent)
	}
}

func TestExportImportRoundtripKeepsTreeAndShares(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		bob := source.member("Bob", "member")
		carol := source.member("Carol", "member")
		mine := source.personalDrive(source.owner)
		source.file(mine, nil, "mine.txt", []byte("mine bytes"))
		bobs := source.personalDrive(bob)
		source.file(bobs, nil, "bob-secret.txt", []byte("secret"))
		team := source.sharedDrive("Team")
		source.driveMember(team, source.owner, "manager")
		source.driveMember(team, bob, "editor")
		docs := source.item(team, nil, "docs", true)
		sub := source.item(team, &docs, "sub", true)
		source.file(team, &sub, "report.pdf", []byte("PDF-BYTES"))
		source.file(team, nil, "notes.txt", []byte("notes bytes"))
		source.share(docs, carol, "viewer")
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		target.member("Bob", "member")
		target.member("Carol", "member")
		done := target.importAll(path)

		teamItems := target.itemsOf("Team")
		sameList(t, "Team", names(teamItems), []string{"docs", "notes.txt", "report.pdf", "sub"})
		idOf := func(name string) *string { value := teamItems[name].id; return &value }
		parentIs(t, teamItems, "docs", nil)
		parentIs(t, teamItems, "sub", idOf("docs"))
		parentIs(t, teamItems, "report.pdf", idOf("sub"))
		parentIs(t, teamItems, "notes.txt", nil)
		// New ids, and the bytes of the files.
		if *idOf("docs") == docs.String() {
			t.Fatal("the folder kept its id")
		}
		if got := target.blobBytes(*idOf("report.pdf")); got != "PDF-BYTES" {
			t.Fatalf("report.pdf: %q", got)
		}
		if got := target.blobBytes(*idOf("notes.txt")); got != "notes bytes" {
			t.Fatalf("notes.txt: %q", got)
		}
		sameList(t, "members", target.membersOf("Team"), []string{pair("Bob", "editor"), pair("Owner", "manager")})
		sameList(t, "shares", target.sharesOf(*idOf("docs")), []string{pair("Carol", "viewer")})
		// The owner's My Drive; nobody else's.
		personal := target.itemsOf("My Drive")
		sameList(t, "My Drive", names(personal), []string{"mine.txt"})
		parentIs(t, personal, "mine.txt", nil)
		if got := target.blobBytes(personal["mine.txt"].id); got != "mine bytes" {
			t.Fatalf("mine.txt: %q", got)
		}
		if drives := target.count("SELECT COUNT(*) FROM drives WHERE workspace_id = $1", target.ws); drives != 2 {
			t.Fatalf("%d drives", drives)
		}
		created := done.Report.Created
		if created.Drives != 2 || created.DriveFolders != 2 || created.Files != 3 {
			t.Fatalf("report: %+v", created)
		}
		if done.Progress.Total != 5 || done.Progress.Done != 5 {
			t.Fatalf("progress: %+v", done.Progress)
		}
	})
}

func TestImportIntoExistingMyDriveMergesIntoFolder(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		mine := source.personalDrive(source.owner)
		source.file(mine, nil, "mine.txt", []byte("from the archive"))
		pics := source.item(mine, nil, "pics", true)
		source.file(mine, &pics, "cat.txt", []byte("cat"))
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		existing := target.personalDrive(target.owner)
		kept := target.file(existing, nil, "mine.txt", []byte("already here"))
		target.importAll(path)

		if personal := target.count("SELECT COUNT(*) FROM drives WHERE workspace_id = $1 AND kind = 'personal' "+
			"AND deleted_at IS NULL", target.ws); personal != 1 {
			t.Fatalf("%d My Drives", personal)
		}
		var folder string
		for name, item := range target.itemsOf("My Drive") {
			if strings.HasPrefix(name, "Imported from") && item.parent == nil {
				folder = item.id
			}
		}
		if folder == "" {
			t.Fatal("no folder named after the import")
		}
		// The member's own file is untouched; the archive's files are inside the folder.
		if rootFile := target.text("SELECT id FROM drive_items WHERE drive_id = $1 AND parent_id IS NULL "+
			"AND name = 'mine.txt'", existing); rootFile != kept.String() {
			t.Fatalf("root mine.txt is %s", rootFile)
		}
		if got := target.blobBytes(kept.String()); got != "already here" {
			t.Fatalf("kept: %q", got)
		}
		inside := map[string]placed{}
		rows, err := target.db.Pool().Query("SELECT name, id FROM drive_items WHERE parent_id = $1 "+
			"AND trashed_at IS NULL", folder)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var name string
			var item placed
			if err := rows.Scan(&name, &item.id); err != nil {
				t.Fatal(err)
			}
			inside[name] = item
		}
		rows.Close()
		sameList(t, "inside", names(inside), []string{"mine.txt", "pics"})
		if got := target.blobBytes(inside["mine.txt"].id); got != "from the archive" {
			t.Fatalf("imported mine.txt: %q", got)
		}
	})
}

func TestImportSkipsUnknownAndGuestMembers(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		bob := source.member("Bob", "member")
		dave := source.member("Dave", "member")
		eve := source.member("Eve", "member")
		team := source.sharedDrive("Team")
		source.driveMember(team, source.owner, "manager")
		for _, member := range []id.ID{bob, dave, eve} {
			source.driveMember(team, member, "editor")
		}
		docs := source.item(team, nil, "docs", true)
		source.share(docs, bob, "commenter")
		source.share(docs, dave, "viewer")
		source.share(docs, eve, "viewer")
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		target.member("Bob", "member")
		// A guest here: no member row, no share.
		target.member("Dave", "guest")
		target.importAll(path)

		sameList(t, "members", target.membersOf("Team"), []string{pair("Bob", "editor"), pair("Owner", "manager")})
		sameList(t, "shares", target.sharesOf(target.itemsOf("Team")["docs"].id),
			[]string{pair("Bob", "commenter")})
	})
}

func TestImportMovesItemsDeeperThanMaxDepthUp(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		team := source.sharedDrive("Deep")
		source.driveMember(team, source.owner, "manager")
		var parent *id.ID
		for index := 1; index <= 101; index++ {
			folder := source.item(team, parent, "d"+strconv.Itoa(index), true)
			parent = &folder
		}
		source.file(team, parent, "z.txt", []byte("deep"))
		source.file(team, parent, "d101", []byte("same name as the folder"))
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		target.importAll(path)

		items := target.itemsOf("Deep")
		if len(items) != 103 {
			t.Fatalf("%d items: %v", len(items), names(items))
		}
		deepest := target.count("WITH RECURSIVE chain(id, depth) AS ( "+
			"SELECT drive_items.id, 1 FROM drive_items JOIN drives ON drives.id = drive_items.drive_id "+
			"WHERE drives.workspace_id = $1 AND drives.name = 'Deep' AND drive_items.parent_id IS NULL "+
			"UNION ALL SELECT child.id, chain.depth + 1 FROM drive_items AS child "+
			"JOIN chain ON child.parent_id = chain.id) SELECT CAST(MAX(depth) AS BIGINT) FROM chain", target.ws)
		if deepest != drive.MaxDepth {
			t.Fatalf("deepest %d", deepest)
		}
		// What did not fit sits in the folder at depth 99, and a clashing name gets a suffix.
		d99 := items["d99"].id
		parentIs(t, items, "d101", &d99)
		parentIs(t, items, "z.txt", &d99)
		parentIs(t, items, "d101 (1)", &d99)
		if got := target.blobBytes(items["z.txt"].id); got != "deep" {
			t.Fatalf("z.txt: %q", got)
		}
	})
}

func TestImportCanRunAgainAfterAStop(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		mine := source.personalDrive(source.owner)
		docs := source.item(mine, nil, "docs", true)
		source.file(mine, &docs, "a.txt", []byte("a"))
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		target.importAll(path)
		before := target.count("SELECT COUNT(*) FROM drive_items WHERE workspace_id = $1", target.ws)
		// The same archive again, as after a run that stopped: nothing is written twice.
		again := target.importAll(path)
		after := target.count("SELECT COUNT(*) FROM drive_items WHERE workspace_id = $1", target.ws)
		if before != 2 || after != before {
			t.Fatalf("before %d, after %d", before, after)
		}
		if again.Report.Created.Drives != 0 || again.Report.Created.Files != 0 {
			t.Fatalf("the second run created %+v", again.Report.Created)
		}
	})
}

func TestPersonalImportListsAndImportsOnlyMyDrive(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		mine := source.personalDrive(source.owner)
		source.file(mine, nil, "mine.txt", []byte("mine"))
		team := source.sharedDrive("Team")
		source.driveMember(team, source.owner, "manager")
		source.file(team, nil, "plan.txt", []byte("plan"))
		full, _ := source.export(source.owner, workspaceexport.ModeFull)
		// A crafted upload: a personal manifest on an archive that holds a shared drive.
		crafted := asPersonal(t, full)

		i := target.importer()
		importID, drives := i.scan(crafted)
		if len(drives) != 1 || drives[0].Kind != "personal" || drives[0].Name != "My Drive" ||
			drives[0].OwnerName == nil || *drives[0].OwnerName != "Owner" || drives[0].ItemCount != 1 {
			t.Fatalf("drives: %+v", drives)
		}
		_, err := i.service.Start(context.Background(), target.ws, target.owner, importID,
			Selection{DriveIDs: []string{team.String()}})
		var invalid *InvalidError
		if !errors.As(err, &invalid) || invalid.Field != "drive_ids" {
			t.Fatalf("a shared drive in a personal import: %v", err)
		}
		i.runSelected(importID, []string{drives[0].ID})
		if shared := target.count("SELECT COUNT(*) FROM drives WHERE workspace_id = $1 AND kind = 'shared'",
			target.ws); shared != 0 {
			t.Fatalf("%d shared drives", shared)
		}
		sameList(t, "My Drive", names(target.itemsOf("My Drive")), []string{"mine.txt"})
	})
}

func TestPersonalImportGivesTheImporterTheirMyDrive(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		bob := source.member("Bob", "member")
		mine := source.personalDrive(bob)
		docs := source.item(mine, nil, "docs", true)
		source.file(mine, &docs, "a.txt", []byte("bob's bytes"))
		path, _ := source.export(bob, workspaceexport.ModePersonal)

		// The importer is the target's owner, not Bob: the archive is their own upload.
		target.importAll(path)

		items := target.itemsOf("My Drive")
		sameList(t, "My Drive", names(items), []string{"a.txt", "docs"})
		docsID := items["docs"].id
		parentIs(t, items, "a.txt", &docsID)
		if got := target.blobBytes(items["a.txt"].id); got != "bob's bytes" {
			t.Fatalf("a.txt: %q", got)
		}
		owner := target.text("SELECT drives.owner_user_id FROM drive_items JOIN drives "+
			"ON drives.id = drive_items.drive_id WHERE drive_items.id = $1", items["a.txt"].id)
		creator := target.text("SELECT created_by FROM drive_items WHERE id = $1", items["a.txt"].id)
		if owner != target.owner.String() || creator != target.owner.String() {
			t.Fatalf("owner %s, creator %s", owner, creator)
		}
	})
}

func TestImportGivesATakenNameASuffix(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		team := source.sharedDrive("Team")
		source.driveMember(team, source.owner, "manager")
		docs := source.item(team, nil, "docs", true)
		source.file(team, &docs, "a.txt", []byte("a"))
		source.file(team, &docs, "a (1).txt", []byte("a1"))
		source.file(team, nil, "b.txt", []byte("b"))
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		target.importAll(path)
		items := target.itemsOf("Team")
		driveID, err := id.Parse(target.text("SELECT id FROM drives WHERE name = 'Team'"))
		if err != nil {
			t.Fatal(err)
		}
		// The run stopped before the files; somebody uploaded files with their names meanwhile.
		for _, name := range []string{"a.txt", "a (1).txt", "b.txt"} {
			target.exec("DELETE FROM drive_items WHERE id = $1", items[name].id)
		}
		targetDocs, err := id.Parse(items["docs"].id)
		if err != nil {
			t.Fatal(err)
		}
		target.item(driveID, &targetDocs, "A.txt", false)
		target.item(driveID, nil, "b.txt", false)
		target.importAll(path)

		items = target.itemsOf("Team")
		suffixed, ok := items["b (1).txt"]
		if !ok {
			t.Fatalf("no b (1).txt: %v", names(items))
		}
		if got := target.blobBytes(suffixed.id); got != "b" {
			t.Fatalf("b (1).txt: %q", got)
		}
		var inside []string
		for name, item := range items {
			if item.parent != nil && *item.parent == targetDocs.String() && name != "A.txt" {
				inside = append(inside, target.blobBytes(item.id))
			}
		}
		sort.Strings(inside)
		sameList(t, "inside docs", inside, []string{"a", "a1"})
	})
}

func TestImportLeavesAFolderThatMovedToAnotherDriveAlone(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		mine := source.personalDrive(source.owner)
		source.file(mine, nil, "mine.txt", []byte("mine"))
		team := source.sharedDrive("Team")
		source.driveMember(team, source.owner, "manager")
		docs := source.item(team, nil, "docs", true)
		source.file(team, &docs, "a.txt", []byte("a"))
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		target.personalDrive(target.owner)
		target.importAll(path)
		// The files went; the folder and the merge folder moved to another drive.
		other := target.sharedDrive("Other")
		target.exec("DELETE FROM drive_items WHERE kind = 'file'")
		target.exec("UPDATE drive_items SET drive_id = $1", other)
		target.importAll(path)

		if files := target.count("SELECT COUNT(*) FROM drive_items WHERE kind = 'file'"); files != 0 {
			t.Fatalf("%d files", files)
		}
		if items := target.itemsOf("Other"); len(items) != 2 {
			t.Fatalf("Other: %v", names(items))
		}
	})
}

func TestDriveFileTooLargeIsListedInTheReport(t *testing.T) {
	eachDriveBackend(t, func(t *testing.T, source, target *driveWorld) {
		mine := source.personalDrive(source.owner)
		source.file(mine, nil, "small.txt", []byte("ok"))
		source.file(mine, nil, "big.txt", []byte("more than ten bytes"))
		path, _ := source.export(source.owner, workspaceexport.ModeFull)

		target.exec("UPDATE instance_settings SET drive_max_file_bytes = 10 WHERE id = 1")
		done := target.importAll(path)

		sameList(t, "My Drive", names(target.itemsOf("My Drive")), []string{"small.txt"})
		failures := done.Report.Failures
		if len(failures) != 1 || failures[0].Kind != "drive_file" || failures[0].Title != "big.txt" ||
			failures[0].Error != "The file is larger than the Drive file size limit." {
			t.Fatalf("failures: %+v", failures)
		}
	})
}
