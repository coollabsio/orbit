package workspacestorage

import "github.com/coollabsio/orbit/server/internal/platform/objectstorage"

// S3Body is the S3Body of the bucket routes, which Admin → Storage also takes (PUT /api/v1/admin/settings/s3).
type S3Body = s3Body

// ValidatedS3 is validated_s3: the checked fields of body, without the secret key; a 422
// invalid_storage_settings for a bad field.
func ValidatedS3(body *S3Body) (objectstorage.S3Settings, error) { return validatedS3(body) }
