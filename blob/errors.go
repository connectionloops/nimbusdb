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
	// ErrAccessDenied means the storage key is not allowed to use this bucket or object.
	ErrAccessDenied = errors.New("access denied")
	// ErrInvalidName means storage does not accept the object name, for example
	// because one path segment is longer than 255 bytes.
	ErrInvalidName = errors.New("invalid object name")
	// ErrUnavailable means storage could not be reached, timed out, was too busy or reported
	// a server-side failure. Trying again later can succeed. For a write the outcome is unknown.
	ErrUnavailable = errors.New("storage unavailable")
)

// typedError returns the typed error for an answer of the object store, or nil if
// the answer is none of the failures callers tell apart.
// "Try again later" has many spellings in S3: every 5xx status, 408 and 429, and
// codes such as RequestTimeout, which comes with status 400. ConditionalRequestConflict
// is one of them too: AWS answers 409 with it when conditional writes to one object
// overlap, and says that the request should be sent again.
func typedError(response minio.ErrorResponse) error {
	switch response.Code {
	case minio.NoSuchKey, minio.NoSuchBucket:
		return ErrNotFound
	case minio.PreconditionFailed:
		return ErrAlreadyExists
	case minio.AccessDenied:
		return ErrAccessDenied
	case minio.XMinioInvalidObjectName, "XMinioInvalidResourceName", "KeyTooLongError":
		return ErrInvalidName
	case "RequestTimeout", "SlowDown", "SlowDownRead", "SlowDownWrite", "ServiceUnavailable",
		"Throttling", "ThrottlingException", "RequestThrottled", "RequestLimitExceeded", "TooManyRequests",
		"ConditionalRequestConflict":
		return ErrUnavailable
	}
	switch {
	case response.StatusCode >= http.StatusInternalServerError,
		response.StatusCode == http.StatusRequestTimeout,
		response.StatusCode == http.StatusTooManyRequests:
		return ErrUnavailable
	}
	return nil
}

// mapError turns an error of the MinIO client into one of the typed errors above.
// Together with typedError this is the only place that knows S3 error codes. Errors it does not recognise
// (for example a wrong signature) are returned unchanged.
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
		if typed := typedError(response); typed != nil {
			return fmt.Errorf("%w: %w", typed, err)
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
