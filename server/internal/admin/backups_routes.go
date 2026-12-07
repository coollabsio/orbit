package admin

import (
	"archive/zip"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

func (h *routes) registerBackups(r *httpx.Router) {
	r.Handle("GET /api/v1/admin/backups", h.listBackups)
	r.Handle("POST /api/v1/admin/backups", h.createBackup)
	r.Handle("GET /api/v1/admin/backups/{backup_id}/download", h.downloadBackup)
	r.Handle("DELETE /api/v1/admin/backups/{backup_id}", h.deleteBackup)
}

// backups is the backup service (503 backup_unavailable without one).
func (h *routes) backups() (*backup.Service, error) {
	if h.Backups == nil {
		return nil, httpx.NewError(http.StatusServiceUnavailable, "backup_unavailable", "Backup unavailable",
			"The backup service is not available.")
	}
	return h.Backups, nil
}

type backupCreated struct {
	ID string `json:"id"`
}

func (h *routes) createBackup(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	backups, err := h.backups()
	if err != nil {
		return err
	}
	snapshot, err := backups.Create(c.Context(), h.db)
	if err != nil {
		slog.Error("backup failed", "error", err.Error())
		code, detail := "backup_failed", "Orbit could not create a verified backup. The server log has the cause."
		var storage *files.S3Error
		if backup.IsKind(err, backup.KindObjectStorage) && errors.As(err, &storage) {
			code = "backup_upload_failed"
			detail = "The backup was saved on this server, but the upload to S3 failed: " + storage.Summary()
		}
		return httpx.NewError(http.StatusInternalServerError, code, "Backup failed", detail).WithCause(err)
	}
	return c.Created(backupCreated{ID: snapshot.ID})
}

type backupSummary struct {
	ID string `json:"id"`
	// snapshot or pre_migration.
	Kind backup.BackupKind `json:"kind"`
	// local or s3.
	Location string `json:"location"`
	// Unix milliseconds.
	CreatedAt int64 `json:"created_at"`
	// Total size of the database and attachment files in the snapshot.
	ByteSize           uint64 `json:"byte_size"`
	FileCount          int    `json:"file_count"`
	SchemaVersion      int64  `json:"schema_version"`
	ApplicationVersion string `json:"application_version"`
}

type backupList struct {
	Items []backupSummary `json:"items"`
}

// listBackups is the snapshots and pre-migration backups, newest first.
func (h *routes) listBackups(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	backups, err := h.backups()
	if err != nil {
		return err
	}
	fail := func(err error) error {
		return httpx.NewError(http.StatusInternalServerError, "backup_list_failed", "Backup list failed",
			"Orbit could not read the stored backups.").WithCause(err)
	}
	items, err := backups.List(c.Context())
	if err != nil {
		return fail(err)
	}
	pre, err := backups.ListPreMigration()
	if err != nil {
		return fail(err)
	}
	items = append(items, pre...)
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Manifest.CreatedAt != items[j].Manifest.CreatedAt {
			return items[i].Manifest.CreatedAt > items[j].Manifest.CreatedAt
		}
		return items[i].ID > items[j].ID
	})
	list := backupList{Items: []backupSummary{}}
	for _, snapshot := range items {
		manifest := snapshot.Manifest
		summary := backupSummary{ID: snapshot.ID, Kind: backup.Snapshot, Location: "local",
			CreatedAt: manifest.CreatedAt, FileCount: len(manifest.Files), SchemaVersion: manifest.SchemaVersion,
			ApplicationVersion: manifest.ApplicationVersion}
		if manifest.Kind == backup.PreMigration {
			summary.Kind = backup.PreMigration
		}
		if snapshot.InObjectStorage {
			summary.Location = "s3"
		}
		for _, file := range manifest.Files {
			summary.ByteSize += file.ByteSize
		}
		list.Items = append(list.Items, summary)
	}
	return c.OK(list)
}

func backupNotFound() *httpx.Error {
	return httpx.NewError(http.StatusNotFound, "backup_not_found", "Backup not found", "The backup does not exist.")
}

// downloadBackup verifies the snapshot's checksums, then streams it as a ZIP archive.
func (h *routes) downloadBackup(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	backups, err := h.backups()
	if err != nil {
		return err
	}
	failed := func(err error) error {
		return httpx.NewError(http.StatusInternalServerError, "backup_download_failed", "Backup download failed",
			"Orbit could not verify or package this backup.").WithCause(err)
	}
	snapshot, err := backups.Verify(c.Context(), c.Path("backup_id"))
	if backup.IsKind(err, backup.KindNotFound) {
		return backupNotFound()
	}
	if err != nil {
		return failed(err)
	}
	archive, err := writeBackupArchive(snapshot)
	if err != nil {
		return failed(err)
	}
	defer archive.Close()
	header := c.W.Header()
	header.Set("Content-Type", "application/zip")
	header.Set("Content-Disposition", `attachment; filename="orbit-backup-`+snapshot.ID+`.zip"`)
	if info, err := archive.Stat(); err == nil {
		header.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	}
	header.Set("Cache-Control", "no-store")
	c.W.WriteHeader(http.StatusOK)
	if _, err := io.Copy(c.W, archive); err != nil {
		slog.Warn("backup download stopped", "error", err.Error())
	}
	return nil
}

// writeBackupArchive writes the snapshot to an unlinked temporary file, rewound for reading. Entries sit under a
// {id}/ folder, so extracting the archive into the backup snapshots directory makes it restorable.
func writeBackupArchive(snapshot backup.BackupSnapshot) (*os.File, error) {
	file, err := os.CreateTemp("", "orbit-backup-*.zip")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(file.Name())
	archive := zip.NewWriter(file)
	paths := []string{"manifest.json"}
	for _, entry := range snapshot.Manifest.Files {
		paths = append(paths, entry.Path)
	}
	for _, path := range paths {
		if err := addArchiveEntry(archive, snapshot, path); err != nil {
			file.Close()
			return nil, err
		}
	}
	if err := archive.Close(); err != nil {
		file.Close()
		return nil, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func addArchiveEntry(archive *zip.Writer, snapshot backup.BackupSnapshot, path string) error {
	source, err := os.Open(filepath.Join(snapshot.Path, filepath.FromSlash(path)))
	if err != nil {
		return err
	}
	defer source.Close()
	// Attachments are mostly compressed media already; the database and manifest compress well.
	method := zip.Deflate
	if strings.HasPrefix(path, "attachments/") {
		method = zip.Store
	}
	header := &zip.FileHeader{Name: snapshot.ID + "/" + path, Method: method}
	header.SetMode(0o600)
	writer, err := archive.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = io.Copy(writer, source)
	return err
}

// deleteBackup deletes a snapshot or pre-migration backup, from this server or the S3 bucket.
func (h *routes) deleteBackup(c *httpx.Ctx) error {
	if _, err := h.requireRoot(c); err != nil {
		return err
	}
	backups, err := h.backups()
	if err != nil {
		return err
	}
	err = backups.Delete(c.Context(), c.Path("backup_id"))
	if backup.IsKind(err, backup.KindNotFound) {
		return backupNotFound()
	}
	if err != nil {
		return httpx.NewError(http.StatusInternalServerError, "backup_delete_failed", "Backup delete failed",
			"Orbit could not delete this backup.").WithCause(err)
	}
	return c.NoContent()
}
