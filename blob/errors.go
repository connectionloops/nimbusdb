package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"

	"github.com/minio/minio-go/v7"
)

// The failures callers are expected to tell apart. Match them with errors.Is.
// The returned errors also wrap the original storage error, which is meant for the log only.
var (
	// ErrNotFound means the object or its bucket does not exist.
	ErrNotFound = errors.New("object or bucket not found")
	// ErrAlreadyExists means a create-only write found an existing object.
	ErrAlreadyExists = errors.New("object already exists")
	// ErrTooLarge means the object is larger than the size limit of the read.
	ErrTooLarge = errors.New("object too large")
	// ErrUnavailable means storage could not be reached, timed out or reported a
	// server-side failure. Trying again later can succeed. For a write the outcome is unknown.
	ErrUnavailable = errors.New("storage unavailable")
)

// mapError turns an error of the MinIO client into one of the typed errors above.
// This is the only place that knows S3 error codes. Errors it does not recognise
// (for example AccessDenied) are returned unchanged.
//
// params:
//   - err: The error returned by the MinIO client, or nil.
//
// return:
//   - error: nil, a typed error wrapping err, or err itself.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}

	var response minio.ErrorResponse
	if errors.As(err, &response) {
		switch {
		case response.Code == minio.NoSuchKey || response.Code == minio.NoSuchBucket:
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		case response.Code == minio.PreconditionFailed:
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		case response.StatusCode >= http.StatusInternalServerError:
			return fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		return err
	}

	// Anything from the network layer (refused, reset, DNS, TLS, cut-off body).
	var networkError net.Error
	if errors.As(err, &networkError) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return err
}
