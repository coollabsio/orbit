package objectstorage

// A minimal private copy of the storage reads and writes of the instance settings, the workspace storage and the
// ORBIT_* environment overrides.

import (
	"context"
	"database/sql"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/id"
)

// readStorageSettings is InstanceSettingsRepository::storage: the saved settings, replaced by the ones the
// environment sets.
func readStorageSettings(ctx context.Context, database *db.Database, environment *config.InstanceConfig) (StorageSettings, error) {
	var endpoint, region, bucket, accessKeyID sql.NullString
	var prefix, schedule string
	var secret []byte
	var pathStyle, attachments, backups, keepDays int64
	err := database.Pool().QueryRowContext(ctx,
		"SELECT s3_endpoint, s3_region, s3_bucket, s3_prefix, s3_access_key_id, s3_secret_access_key, "+
			"s3_path_style, attachments_in_s3, backups_in_s3, backup_schedule, s3_keep_deleted_days FROM instance_settings "+
			"WHERE id = 1").
		Scan(&endpoint, &region, &bucket, &prefix, &accessKeyID, &secret, &pathStyle, &attachments, &backups, &schedule, &keepDays)
	if err != nil {
		return StorageSettings{}, err
	}
	var s3 *S3Settings
	if endpoint.Valid && bucket.Valid && accessKeyID.Valid && secret != nil {
		s3 = &S3Settings{Endpoint: endpoint.String, Region: region.String, Bucket: bucket.String, Prefix: prefix,
			AccessKeyID: accessKeyID.String, SecretAccessKey: secret, PathStyle: pathStyle == 1}
	}
	if environment == nil {
		environment = &config.InstanceConfig{}
	}
	if fromEnvironment := environment.S3; fromEnvironment != nil {
		s3 = &S3Settings{Endpoint: fromEnvironment.Endpoint, Region: fromEnvironment.Region,
			Bucket: fromEnvironment.Bucket, Prefix: fromEnvironment.Prefix, AccessKeyID: fromEnvironment.AccessKeyID,
			PathStyle: fromEnvironment.PathStyle, environmentSecret: fromEnvironment.SecretAccessKey}
	}
	settings := StorageSettings{
		S3:              s3,
		AttachmentsInS3: s3 != nil && overridden(environment.AttachmentsInS3, attachments == 1),
		BackupsInS3:     s3 != nil && overridden(environment.BackupsInS3, backups == 1),
		BackupSchedule:  config.BackupOff,
	}
	switch config.BackupSchedule(schedule) {
	case config.BackupOff, config.BackupHourly, config.BackupDaily:
		settings.BackupSchedule = config.BackupSchedule(schedule)
	}
	if environment.BackupSchedule != nil {
		settings.BackupSchedule = *environment.BackupSchedule
	}
	settings.S3KeepDeletedDays = 40
	if keepDays >= 0 && keepDays <= int64(^uint32(0)) {
		settings.S3KeepDeletedDays = uint32(keepDays)
	}
	if environment.S3KeepDeletedDays != nil {
		settings.S3KeepDeletedDays = *environment.S3KeepDeletedDays
	}
	return settings, nil
}

func overridden(environment *bool, saved bool) bool {
	if environment != nil {
		return *environment
	}
	return saved
}

// readWorkspaceStorage is WorkspaceStorageRepository::all.
func readWorkspaceStorage(ctx context.Context, database *db.Database) ([]WorkspaceStorage, error) {
	rows, err := database.Pool().QueryContext(ctx,
		"SELECT workspace_id, endpoint, region, bucket, prefix, access_key_id, secret_access_key, path_style, "+
			"active FROM workspace_storage ORDER BY workspace_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []WorkspaceStorage
	for rows.Next() {
		var workspaceID string
		var pathStyle, active int64
		var storage WorkspaceStorage
		s3 := &storage.S3
		if err := rows.Scan(&workspaceID, &s3.Endpoint, &s3.Region, &s3.Bucket, &s3.Prefix, &s3.AccessKeyID,
			&s3.SecretAccessKey, &pathStyle, &active); err != nil {
			return nil, err
		}
		if storage.WorkspaceID, err = id.Parse(workspaceID); err != nil {
			return nil, err
		}
		s3.PathStyle, storage.Active = pathStyle == 1, active == 1
		all = append(all, storage)
	}
	return all, rows.Err()
}

// readFilesBucket is InstanceSettingsRepository::files_bucket: the bucket that may hold the installation's
// attachment files (migration `20261111122359_files_bucket`).
func readFilesBucket(ctx context.Context, database *db.Database) (*BucketLocation, error) {
	var endpoint, bucket, prefix sql.NullString
	err := database.Pool().QueryRowContext(ctx,
		"SELECT files_s3_endpoint, files_s3_bucket, files_s3_prefix FROM instance_settings WHERE id = 1").
		Scan(&endpoint, &bucket, &prefix)
	if err != nil {
		return nil, err
	}
	if !endpoint.Valid || !bucket.Valid {
		return nil, nil
	}
	return &BucketLocation{Endpoint: endpoint.String, Bucket: bucket.String, Prefix: prefix.String}, nil
}

// keepFilesBucket is InstanceSettingsRepository::keep_files_bucket: attachments use the bucket at location, Orbit
// keeps it until the mover empties it.
func keepFilesBucket(ctx context.Context, database *db.Database, location BucketLocation) error {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx,
		"UPDATE instance_settings SET files_s3_endpoint = $1, files_s3_bucket = $2, files_s3_prefix = $3 WHERE id = 1",
		location.Endpoint, location.Bucket, location.Prefix); err != nil {
		return err
	}
	return tx.Commit()
}

// filesBucketEmptied is InstanceSettingsRepository::files_bucket_emptied: no attachment files are left in the
// bucket at location. False when another bucket is recorded, or when unlessAttachmentsSavedOn and the saved
// setting sends attachments to S3 again.
func filesBucketEmptied(ctx context.Context, database *db.Database, location BucketLocation, unlessAttachmentsSavedOn bool) (bool, error) {
	unless := int64(0)
	if unlessAttachmentsSavedOn {
		unless = 1
	}
	result, err := database.Pool().ExecContext(ctx,
		"UPDATE instance_settings SET files_s3_endpoint = NULL, files_s3_bucket = NULL, files_s3_prefix = NULL "+
			"WHERE id = 1 AND files_s3_endpoint = $1 AND files_s3_bucket = $2 AND files_s3_prefix = $3 "+
			"AND ($4 = 0 OR attachments_in_s3 = 0)",
		location.Endpoint, location.Bucket, location.Prefix, unless)
	if err != nil {
		return false, err
	}
	cleared, err := result.RowsAffected()
	return cleared > 0, err
}

// forgetDrained is WorkspaceStorageRepository::forget_drained: drops a removed bucket whose files all moved back.
func forgetDrained(ctx context.Context, database *db.Database, workspaceID string) (bool, error) {
	tx, err := database.ImmediateTransaction(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "DELETE FROM workspace_storage WHERE workspace_id = $1 AND active = 0", workspaceID)
	if err != nil {
		return false, err
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return deleted > 0, tx.Commit()
}
