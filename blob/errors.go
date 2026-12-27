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
	// ErrNotFound means the object does not exist.
	ErrNotFound = errors.New("object not found")
	// ErrBucketNotFound means the bucket of this server does not exist. It is not an
	// ErrNotFound on purpose: nothing can be said about any object then, and nobody
	// may take it for "there is no such object".
	ErrBucketNotFound = errors.New("bucket not found")
	// ErrAlreadyExists means a create-only write found an existing object.
	ErrAlreadyExists = errors.New("object already exists")
	// ErrTooLarge means the object is larger than the size limit of the read.
	ErrTooLarge = errors.New("object too large")
	// ErrAccessDenied means the storage key is not allowed to use the bucket or the object.
	ErrAccessDenied = errors.New("access denied")
	// ErrCredentialsRefused means the object store does not know the access key, or the
	// secret key does not belong to it.
	ErrCredentialsRefused = errors.New("credentials refused")
	// ErrInvalidName means storage does not accept the object name, for example
	// because one path segment is longer than 255 bytes.
	ErrInvalidName = errors.New("invalid object name")
	// ErrUnavailable means storage could not be reached, timed out, was too busy or reported
	// a server-side failure. Trying again later can succeed. For a write the outcome is unknown.
	ErrUnavailable = errors.New("storage unavailable")
)

// statusClientClosedRequest is the HTTP status 499.
const statusClientClosedRequest = 499

// typedError returns the typed error for an answer of the object store, or nil if
// the answer is none of the failures callers tell apart.
// "Try again later" has many spellings in S3: every 5xx status, 408, 429 and 499, and
// codes such as RequestTimeout, which comes with status 400. ConditionalRequestConflict
// is one of them too: AWS answers 409 with it when conditional writes to one object
// overlap, and says that the request should be sent again.
//
// The list has to hold at least what the MinIO client takes for worth another try
// (retryableS3Codes and retryableHTTPStatusCodes in its retry.go). Writes are sent
// once here, so the client does not hide these answers any more, and one that is
// missing from this list reaches the caller as an unexpected error: a 500 where a
// 503 is due.
func typedError(response minio.ErrorResponse) error {
	switch response.Code {
	case minio.NoSuchKey:
		return ErrNotFound
	case minio.NoSuchBucket:
		return ErrBucketNotFound
	case minio.PreconditionFailed:
		return ErrAlreadyExists
	case minio.AccessDenied:
		return ErrAccessDenied
	case "InvalidAccessKeyId", "SignatureDoesNotMatch":
		return ErrCredentialsRefused
	case minio.XMinioInvalidObjectName, "XMinioInvalidResourceName", "KeyTooLongError":
		return ErrInvalidName
	case "RequestTimeout", "SlowDown", "SlowDownRead", "SlowDownWrite", "ServiceUnavailable",
		"Throttling", "ThrottlingException", "RequestThrottled", "RequestLimitExceeded", "TooManyRequests",
		"ConditionalRequestConflict", "RequestError", "InternalError",
		// The credentials have run out. Whoever renews them makes the next request work.
		"ExpiredToken", "ExpiredTokenException":
		return ErrUnavailable
	}
	switch {
	case response.StatusCode >= http.StatusInternalServerError,
		response.StatusCode == http.StatusRequestTimeout,
		response.StatusCode == http.StatusTooManyRequests,
		// MinIO answers the requests that are open when it shuts down with 499,
		// "client disconnected before response was ready". The status is not a
		// standard one (it comes from nginx) and has no name in net/http.
		response.StatusCode == statusClientClosedRequest:
		return ErrUnavailable
	}
	return nil
}

// mapError turns an error of the MinIO client into one of the typed errors above.
// Together with typedError this is the only place that knows S3 error codes. Errors it does not recognise
// (for example a request the object store takes for malformed) are returned unchanged.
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
