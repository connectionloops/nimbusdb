package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/lifecycle"
	"github.com/minio/minio-go/v7/pkg/s3utils"
)

// Read reads the latest version of a file from MinIO in one round trip.
// The size is known from the response headers, so an object above maxSize is
// refused before any of its content is read.
//
// params:
//   - ctx: Context for the operation
//   - bucketName: The name of the bucket to read from
//   - fileName: The name of the file to read
//   - maxSize: The largest object size in bytes the caller can accept
//
// return:
//   - []byte: The file contents
//   - error: ErrNotFound, ErrTooLarge, ErrAccessDenied, ErrInvalidName, ErrUnavailable or another error
func (c *Client) Read(ctx context.Context, bucketName, fileName string, maxSize int64) ([]byte, error) {
	object, info, _, err := c.minioClient.GetObject(ctx, bucketName, fileName, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get object %s: %w", fileName, mapError(err))
	}
	defer func() { _ = object.Close() }()

	if info.Size < 0 {
		return nil, fmt.Errorf("failed to get object %s: storage did not report its size", fileName)
	}
	if info.Size > maxSize {
		return nil, fmt.Errorf("%w: object %s has %d bytes, limit is %d", ErrTooLarge, fileName, info.Size, maxSize)
	}

	data := make([]byte, info.Size)
	if _, err := io.ReadFull(object, data); err != nil {
		return nil, fmt.Errorf("failed to read object %s: %w", fileName, mapError(err))
	}
	return data, nil
}

// Write writes a byte array to a file in MinIO, replacing the file if it exists.
//
// params:
//   - ctx: Context for the operation
//   - bucketName: The name of the bucket to write to
//   - fileName: The name of the file to write
//   - data: The data to write. Empty data creates an empty file.
//
// return:
//   - error: ErrNotFound (no such bucket), ErrAccessDenied, ErrInvalidName, ErrUnavailable or another error
func (c *Client) Write(ctx context.Context, bucketName, fileName string, data []byte) error {
	return putObject(ctx, c.minioClient, bucketName, fileName, data, minio.PutObjectOptions{})
}

// WriteIfAbsent writes a byte array to a file in MinIO unless the file exists.
// The check is done by the object store (conditional PUT), so of several
// concurrent writers, in this process or elsewhere, exactly one succeeds.
// The request is sent once and never retried: ErrAlreadyExists then always means
// that somebody else created the file, and a lost answer is ErrUnavailable.
//
// params:
//   - ctx: Context for the operation
//   - bucketName: The name of the bucket to write to
//   - fileName: The name of the file to write
//   - data: The data to write. Empty data creates an empty file.
//
// return:
//   - error: ErrAlreadyExists, ErrNotFound (no such bucket), ErrAccessDenied, ErrInvalidName,
//     ErrUnavailable or another error
func (c *Client) WriteIfAbsent(ctx context.Context, bucketName, fileName string, data []byte) error {
	opts := minio.PutObjectOptions{}
	opts.SetMatchETagExcept("*") // sends "If-None-Match: *"
	return putObject(ctx, c.createOnlyClient, bucketName, fileName, data, opts)
}

// putObject uploads data with a single PUT request.
// Multipart upload is switched off because a conditional write is only atomic as one request.
func putObject(ctx context.Context, client *minio.Core, bucketName, fileName string, data []byte, opts minio.PutObjectOptions) error {
	opts.ContentType = "application/octet-stream"
	opts.DisableMultipart = true

	_, err := client.Client.PutObject(ctx, bucketName, fileName, bytes.NewReader(data), int64(len(data)), opts)
	if err != nil {
		return fmt.Errorf("failed to put object %s: %w", fileName, mapError(err))
	}
	return nil
}

// CreateBucket creates a new bucket in MinIO with versioning enabled and the
// lifecycle rules from the configuration. Calling it for an existing bucket
// applies versioning and the rules to that bucket.
//
// params:
//   - ctx: Context for the operation
//   - bucketName: The name of the bucket to create
//
// return:
//   - error: An error if the name is invalid, or the bucket could not be created or configured
func (c *Client) CreateBucket(ctx context.Context, bucketName string) error {
	if err := s3utils.CheckValidBucketNameStrict(bucketName); err != nil {
		return fmt.Errorf("invalid bucket name: %w", err)
	}

	// Check if bucket already exists
	exists, err := c.minioClient.BucketExists(ctx, bucketName)
	if err != nil {
		return fmt.Errorf("failed to check if bucket exists: %w", err)
	}

	if !exists {
		// Create the bucket
		err = c.minioClient.MakeBucket(ctx, bucketName, minio.MakeBucketOptions{})
		if err != nil {
			return fmt.Errorf("failed to create bucket %s: %w", bucketName, err)
		}
	}

	// Enable versioning on the bucket
	err = c.minioClient.EnableVersioning(ctx, bucketName)
	if err != nil {
		return fmt.Errorf("failed to enable versioning on bucket %s: %w", bucketName, err)
	}

	// Use context with timeout for lifecycle operations to prevent hanging
	lifecycleCtx, cancel := context.WithTimeout(ctx, lifecycleTimeout)
	defer cancel()
	err = c.applyLifecycleRules(lifecycleCtx, bucketName)
	if err != nil {
		return fmt.Errorf("failed to apply lifecycle rules to bucket %s: %w", bucketName, err)
	}

	return nil
}

// applyLifecycleRules applies lifecycle management rules to a bucket.
// It configures deletion of delete markers and non-current versions based on config settings.
func (c *Client) applyLifecycleRules(ctx context.Context, bucketName string) error {
	// Get days from config (already in days, no conversion needed)
	deleteMarkerDays := c.config.Blob.DeleteMarkerCleanupDelayDays
	nonCurrentVersionDays := c.config.Blob.NonCurrentVersionCleanupDelayDays

	// Build lifecycle configuration
	lifecycleConfig := &lifecycle.Configuration{
		Rules: []lifecycle.Rule{
			{
				ID:     "CleanDeleteMarkers",
				Status: "Enabled",
				DelMarkerExpiration: lifecycle.DelMarkerExpiration{
					Days: deleteMarkerDays,
				},
			},
			{
				ID:     "CleanOldVersions",
				Status: "Enabled",
				NoncurrentVersionExpiration: lifecycle.NoncurrentVersionExpiration{
					NoncurrentDays: lifecycle.ExpirationDays(nonCurrentVersionDays),
				},
			},
		},
	}

	return c.minioClient.SetBucketLifecycle(ctx, bucketName, lifecycleConfig)
}
