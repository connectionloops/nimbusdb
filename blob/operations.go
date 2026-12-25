package blob

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/minio/minio-go/v7"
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
