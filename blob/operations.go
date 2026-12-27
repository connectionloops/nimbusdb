package blob

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/minio/minio-go/v7"
)

// attemptMetadata is the name of the user metadata that holds the attempt id of a
// file. On the wire it is the header "X-Amz-Meta-Nimbus-Attempt".
const attemptMetadata = "Nimbus-Attempt"

// Read reads the latest version of a file from MinIO in one round trip.
// The size is known from the response headers, so an object above maxSize is
// refused before any of its content is read.
//
// params:
//   - ctx: Context for the operation
//   - fileName: The name of the file to read
//   - maxSize: The largest object size in bytes the caller can accept
//
// return:
//   - []byte: The file contents
//   - error: ErrNotFound, ErrTooLarge, ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused,
//     ErrInvalidName, ErrUnavailable or another error
func (c *Client) Read(ctx context.Context, fileName string, maxSize int64) ([]byte, error) {
	data, _, err := c.ReadWithETag(ctx, fileName, maxSize)
	return data, err
}

// ReadWithETag is Read for a caller that wants to replace the file later, but only if
// nobody else has changed it in between: it also returns the etag to give to Replace.
//
// params:
//   - ctx: Context for the operation
//   - fileName: The name of the file to read
//   - maxSize: The largest object size in bytes the caller can accept
//
// return:
//   - []byte: The file contents
//   - string: The etag of what was read. It changes whenever the file is written.
//   - error: ErrNotFound, ErrTooLarge, ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused,
//     ErrInvalidName, ErrUnavailable or another error
func (c *Client) ReadWithETag(ctx context.Context, fileName string, maxSize int64) ([]byte, string, error) {
	object, info, _, err := c.minioClient.GetObject(ctx, c.bucket, fileName, minio.GetObjectOptions{})
	if err != nil {
		return nil, "", fmt.Errorf("failed to get object %s from bucket %s: %w", fileName, c.bucket, mapError(err))
	}
	defer func() { _ = object.Close() }()

	if info.Size < 0 {
		return nil, "", fmt.Errorf("failed to get object %s: storage did not report its size", fileName)
	}
	if info.Size > maxSize {
		return nil, "", fmt.Errorf("%w: object %s has %d bytes, limit is %d", ErrTooLarge, fileName, info.Size, maxSize)
	}

	data := make([]byte, info.Size)
	if _, err := io.ReadFull(object, data); err != nil {
		return nil, "", fmt.Errorf("failed to read object %s: %w", fileName, mapError(err))
	}
	return data, info.ETag, nil
}

// Head asks whether a file exists without downloading it, and returns the attempt id
// it was created with.
//
// The answer to a HEAD has no body. MinIO names the reason of a 404 in a header, but
// other object stores do not, and then a missing bucket looks like a missing file: do not
// conclude from ErrNotFound alone that a file is missing if a client would be told so.
//
// params:
//   - ctx: Context for the operation
//   - fileName: The name of the file
//
// return:
//   - string: The attempt id given to Create, empty if the file was written in another way
//   - error: ErrNotFound, ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused, ErrInvalidName,
//     ErrUnavailable or another error
func (c *Client) Head(ctx context.Context, fileName string) (string, error) {
	info, err := c.minioClient.StatObject(ctx, c.bucket, fileName, minio.StatObjectOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to head object %s in bucket %s: %w", fileName, c.bucket, mapError(err))
	}
	return info.UserMetadata[attemptMetadata], nil
}

// Write writes a byte array to a file in MinIO, replacing the file if it exists.
// The request is sent once and never retried. After ErrUnavailable the object may
// have been written, or may still be written later.
//
// params:
//   - ctx: Context for the operation
//   - fileName: The name of the file to write
//   - data: The data to write. Empty data creates an empty file.
//
// return:
//   - error: ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused, ErrInvalidName, ErrUnavailable or another error
func (c *Client) Write(ctx context.Context, fileName string, data []byte) error {
	_, err := c.putObject(ctx, fileName, data, minio.PutObjectOptions{})
	return err
}

// WriteIfAbsent writes a byte array to a file in MinIO unless the file exists.
// The check is done by the object store (conditional PUT), so of several
// concurrent writers, in this process or elsewhere, exactly one succeeds.
// The request is sent once and never retried: ErrAlreadyExists then always means
// that somebody else created the file, and a lost answer is ErrUnavailable.
//
// params:
//   - ctx: Context for the operation
//   - fileName: The name of the file to write
//   - data: The data to write. Empty data creates an empty file.
//
// return:
//   - error: ErrAlreadyExists, ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused,
//     ErrInvalidName, ErrUnavailable or another error
func (c *Client) WriteIfAbsent(ctx context.Context, fileName string, data []byte) error {
	return c.Create(ctx, fileName, data, "")
}

// Create is WriteIfAbsent with a mark on the file that says who created it.
// When the request is sent twice somewhere on the way, the second one fails on the
// file of the first, and the caller gets ErrAlreadyExists for its own write. With
// the attempt id, which Head returns, it can tell that file from somebody else's.
//
// params:
//   - ctx: Context for the operation
//   - fileName: The name of the file to write
//   - data: The data to write. Empty data creates an empty file.
//   - attempt: The attempt id to store with the file as user metadata, or empty for none.
//     It may only contain what an HTTP header value may contain.
//
// return:
//   - error: ErrAlreadyExists, ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused,
//     ErrInvalidName, ErrUnavailable or another error
func (c *Client) Create(ctx context.Context, fileName string, data []byte, attempt string) error {
	opts := minio.PutObjectOptions{}
	opts.SetMatchETagExcept("*") // sends "If-None-Match: *"
	if attempt != "" {
		opts.UserMetadata = map[string]string{attemptMetadata: attempt}
	}
	_, err := c.putObject(ctx, fileName, data, opts)
	return err
}

// Replace writes a file only if it is still the one the caller knows: the one with
// the given etag, or no file at all. The check is done by the object store, so of
// several writers that all knew the same state exactly one succeeds.
// Like a create-only write it is sent once and never retried.
//
// params:
//   - ctx: Context for the operation
//   - fileName: The name of the file to write
//   - data: The data to write
//   - etag: The etag from ReadWithETag or from an earlier Replace, or empty if the
//     file is expected not to exist
//
// return:
//   - string: The etag of the file as it is now
//   - error: ErrAlreadyExists if the file is not the expected one (it exists although
//     etag is empty, or it has another etag), ErrNotFound (the file with that etag is
//     gone), ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused, ErrInvalidName,
//     ErrUnavailable or another error
func (c *Client) Replace(ctx context.Context, fileName string, data []byte, etag string) (string, error) {
	opts := minio.PutObjectOptions{}
	if etag == "" {
		opts.SetMatchETagExcept("*") // sends "If-None-Match: *"
	} else {
		opts.SetMatchETag(etag) // sends "If-Match"
	}
	return c.putObject(ctx, fileName, data, opts)
}

// putObject uploads data with a single PUT request.
// Multipart upload is switched off because a conditional write is only atomic as one request.
//
// return:
//   - string: The etag of the stored object
//   - error: The typed error for the answer of the object store
func (c *Client) putObject(ctx context.Context, fileName string, data []byte, opts minio.PutObjectOptions) (string, error) {
	opts.ContentType = "application/octet-stream"
	opts.DisableMultipart = true

	info, err := c.writeClient.Client.PutObject(ctx, c.bucket, fileName, bytes.NewReader(data), int64(len(data)), opts)
	if err != nil {
		err = mapError(err)
		// Only a write that expects a file can miss it. For every other write there is
		// one thing a 404 can mean, also when its body does not say so.
		if errors.Is(err, ErrNotFound) && opts.Header().Get("If-Match") == "" {
			err = fmt.Errorf("%w: %s", ErrBucketNotFound, err.Error())
		}
		return "", fmt.Errorf("failed to put object %s into bucket %s: %w", fileName, c.bucket, err)
	}
	return info.ETag, nil
}
