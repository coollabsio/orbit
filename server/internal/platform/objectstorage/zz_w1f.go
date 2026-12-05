package objectstorage

import (
	"context"
	"errors"
	"fmt"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/db"
	"github.com/coollabsio/orbit/server/internal/platform/files"
)

// CheckEnvironmentBucket is EnvironmentSettings::check_bucket, run at startup before the settings are applied. It
// refuses a bucket that would lose files: an ORBIT_S3_* bucket that a workspace uses, or another bucket than the
// one that may still hold the attachment files. When the recorded bucket is the one saved in Admin, Orbit looks
// into it, and forgets it when it is empty.
func CheckEnvironmentBucket(ctx context.Context, database *db.Database, environment *config.InstanceConfig,
	appKey *config.AppKey) error {
	unavailable := func(err error) error { return fmt.Errorf("the saved storage settings cannot be read: %w", err) }
	saved, err := readStorageSettings(ctx, database, nil)
	if err != nil {
		return unavailable(err)
	}
	var fromEnvironment *S3Settings
	if environment != nil && environment.S3 != nil {
		overridden, err := readStorageSettings(ctx, database, environment)
		if err != nil {
			return unavailable(err)
		}
		fromEnvironment = overridden.S3
		workspaces, err := readWorkspaceStorage(ctx, database)
		if err != nil {
			return unavailable(err)
		}
		for _, workspace := range workspaces {
			if Overlap(&workspace.S3, fromEnvironment) {
				return fmt.Errorf("workspace %s keeps its files in the ORBIT_S3_* bucket under this prefix, or a "+
					"prefix inside or around it: use another bucket or ORBIT_S3_PREFIX", workspace.WorkspaceID)
			}
		}
	}
	recorded, err := readFilesBucket(ctx, database)
	if err != nil {
		return unavailable(err)
	}
	if recorded == nil {
		return nil
	}
	used := fromEnvironment
	if used == nil {
		used = saved.S3
	}
	if used != nil && locationOf(used) == *recorded {
		return nil
	}
	usedText := "no bucket"
	if used != nil {
		usedText = locationOf(used).String()
	}
	refuse := func(reason string) error {
		return fmt.Errorf("the attachment files may still be in the %s, and Orbit would use %s now (%s). Start "+
			"Orbit with that bucket and ORBIT_S3_ATTACHMENTS=false (or S3 for attachments turned off in Admin → "+
			"Storage), and wait until Admin → Storage shows no files left to move. If the files in that bucket are "+
			"no longer needed, stop Orbit and run `orbit attachments forget-bucket --yes`", recorded, usedText, reason)
	}
	if saved.S3 == nil || locationOf(saved.S3) != *recorded {
		return refuse("Orbit has no credentials to check that bucket")
	}
	bucket, err := SavedBucket(saved.S3, appKey, OwnerInstallation)
	if err != nil {
		return err
	}
	hasFiles, err := bucket.Any(ctx, "blobs/")
	if err != nil {
		summary := err.Error()
		var s3Error *files.S3Error
		if errors.As(err, &s3Error) {
			summary = s3Error.Summary()
		}
		return refuse("the bucket could not be checked: " + summary)
	}
	if hasFiles {
		return refuse("files are still in it")
	}
	if _, err := filesBucketEmptied(ctx, database, *recorded, false); err != nil {
		return unavailable(err)
	}
	return nil
}

func locationOf(s3 *S3Settings) BucketLocation {
	return BucketLocation{Endpoint: s3.Endpoint, Bucket: s3.Bucket, Prefix: s3.Prefix}
}

// KeepFilesBucket records s3 as the bucket that holds the attachment files (App::build calls keep_files_bucket
// when attachments go to the installation's bucket), so the bucket cannot change while files are in it.
func KeepFilesBucket(ctx context.Context, database *db.Database, s3 *S3Settings) error {
	return keepFilesBucket(ctx, database, locationOf(s3))
}
