package main

// The backup commands: backup create, list [--pre-migration], verify <id>, restore <id>
// [--no-safety-backup].

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/coollabsio/orbit/server/internal/platform/backup"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
	"github.com/coollabsio/orbit/server/internal/platform/objectstorage"
)

// backupFlags are the flags each backup command takes.
var backupFlags = map[string]string{"backup list": "--pre-migration", "backup restore": "--no-safety-backup"}

// backupTakesID is the backup commands with an <ID> argument.
func backupTakesID(path string) bool { return path == "backup verify" || path == "backup restore" }

func runBackupCommand(path string, c *cli) int {
	if c.listen != nil || c.origin != nil || c.output != nil {
		fmt.Fprintln(os.Stderr, "error: unexpected argument found")
		return 2
	}
	for flag := range c.flags {
		if flag != backupFlags[path] {
			fmt.Fprintf(os.Stderr, "error: unexpected argument '%s' found\n", flag)
			return 2
		}
	}
	var id string
	if backupTakesID(path) {
		if len(c.words) < 3 {
			fmt.Fprintln(os.Stderr, "error: the following required arguments were not provided:\n  <ID>")
			return 2
		}
		id = c.words[2]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	output, err := runBackup(ctx, c, path, id)
	if err != nil {
		fmt.Fprintln(os.Stderr, failureMessage(err.Error()))
		return 1
	}
	if output != "" {
		fmt.Println(output)
	}
	return 0
}

func runBackup(ctx context.Context, c *cli, path, id string) (string, error) {
	cfg, err := effectiveConfig(c)
	if err != nil {
		return "", err
	}
	// New backups are encrypted with the app key (effectiveConfig requires it); restoring one needs the same key.
	service := func(storage *files.ObjectStorage, err error) (*backup.Service, error) {
		if err != nil {
			return nil, err
		}
		s, err := backup.NewService(cfg.Data.Backups, cfg.Data.Attachments, version)
		if err != nil {
			return nil, err
		}
		return s.WithObjectStorage(storage).WithAppKey(cfg.AppKey), nil
	}
	switch path {
	case "backup create":
		database, err := openDatabase(ctx, cfg.Data, db.Shared)
		if err != nil {
			return "", err
		}
		defer database.Close()
		s, err := service(backupStorage(ctx, cfg, database))
		if err != nil {
			return "", err
		}
		snapshot, err := s.Create(ctx, database)
		return snapshot.ID, err
	case "backup list":
		s, err := service(savedBackupStorage(ctx, cfg))
		if err != nil {
			return "", err
		}
		var snapshots []backup.BackupSnapshot
		if c.flags["--pre-migration"] {
			snapshots, err = s.ListPreMigration()
		} else {
			snapshots, err = s.List(ctx)
		}
		if err != nil {
			return "", err
		}
		lines := make([]string, len(snapshots))
		for i, snapshot := range snapshots {
			lines[i] = backup.ListLine(snapshot)
		}
		return strings.Join(lines, "\n"), nil
	case "backup verify":
		s, err := service(savedBackupStorage(ctx, cfg))
		if err != nil {
			return "", err
		}
		if _, err := s.Verify(ctx, id); err != nil {
			return "", err
		}
		return fmt.Sprintf("backup %s verified", id), nil
	default:
		return restoreBackup(ctx, cfg, service, id, c.flags["--no-safety-backup"])
	}
}

func restoreBackup(ctx context.Context, cfg config.Config, service func(*files.ObjectStorage, error) (*backup.Service, error),
	id string, noSafetyBackup bool) (string, error) {
	var safety string
	switch {
	case cfg.Data.DatabaseURL != "":
		// Opening takes the exclusive ownership lock, so a serving Orbit blocks the restore.
		database, err := openDatabase(ctx, cfg.Data, db.Exclusive)
		if err != nil {
			return "", err
		}
		defer database.Close()
		s, err := service(backupStorage(ctx, cfg, database))
		if err != nil {
			return "", err
		}
		if !noSafetyBackup {
			if safety, err = safetyBackup(ctx, s, database, nil); err != nil {
				return "", err
			}
		}
		if err := s.RestorePostgres(ctx, id, database); err != nil {
			return "", err
		}
	case noSafetyBackup || !exists(cfg.Data.Database):
		s, err := service(savedBackupStorage(ctx, cfg))
		if err != nil {
			return "", err
		}
		if err := s.Restore(ctx, id, cfg.Data.Database); err != nil {
			return "", err
		}
	default:
		database, openErr := openDatabase(ctx, cfg.Data, db.Shared)
		if openErr != nil {
			database = nil
		}
		s, err := service(backupStorage(ctx, cfg, database))
		if err != nil {
			if database != nil {
				database.Close()
			}
			return "", err
		}
		safety, err = safetyBackup(ctx, s, database, openErr)
		if database != nil {
			database.Close()
		}
		if err != nil {
			return "", err
		}
		if err := s.Restore(ctx, id, cfg.Data.Database); err != nil {
			return "", err
		}
	}
	if safety == "" {
		return fmt.Sprintf("backup %s restored", id), nil
	}
	return fmt.Sprintf("backup %s restored; backup %s holds the data from before the restore", id, safety), nil
}

// safetyBackup backs up the data that a restore is about to replace, and returns the backup's id.
func safetyBackup(ctx context.Context, s *backup.Service, database *db.Database, openErr error) (string, error) {
	err := openErr
	var snapshot backup.BackupSnapshot
	if err == nil {
		snapshot, err = s.CreateBeforeRestore(ctx, database)
	}
	if err != nil {
		return "", fmt.Errorf("the current data cannot be backed up before the restore (%v); nothing was restored. "+
			"To restore without this backup, add --no-safety-backup", err)
	}
	return snapshot.ID, nil
}

func openDatabase(ctx context.Context, data config.DataConfig, access db.Access) (*db.Database, error) {
	c := db.ForData(data)
	c.Access = access
	return db.Open(ctx, c)
}

// backupStorage is the bucket for backups: the one in ORBIT_BACKUP_S3_* when it is set (for a lost database),
// else the one in ORBIT_S3_* or saved in Admin → Storage. When the database cannot give its saved bucket, only
// local backups are used.
func backupStorage(ctx context.Context, cfg config.Config, database *db.Database) (*files.ObjectStorage, error) {
	storage, err := objectstorage.FromEnv()
	if err != nil || database == nil || storage.Current().Bucket != nil {
		return storage, err
	}
	saved, err := objectstorage.LoadStorage(ctx, database, &cfg.Instance, cfg.AppKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: the S3 bucket saved in Admin → Storage cannot be used (%v); "+
			"set ORBIT_BACKUP_S3_* to use the backups in S3\n", err)
		return storage, nil
	}
	return saved, nil
}

// savedBackupStorage is backupStorage for commands that do not keep the database open. A missing SQLite file (a
// lost server) is not created.
func savedBackupStorage(ctx context.Context, cfg config.Config) (*files.ObjectStorage, error) {
	if cfg.Data.DatabaseURL == "" && !exists(cfg.Data.Database) {
		return backupStorage(ctx, cfg, nil)
	}
	database, err := openDatabase(ctx, cfg.Data, db.Shared)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: the saved S3 bucket cannot be read (%v)\n", err)
		return backupStorage(ctx, cfg, nil)
	}
	defer database.Close()
	return backupStorage(ctx, cfg, database)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
