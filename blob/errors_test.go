package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/minio/minio-go/v7"
)

func TestMapError(t *testing.T) {
	s3Error := func(code string, status int) error {
		return minio.ErrorResponse{Code: code, StatusCode: status}
	}
	tests := []struct {
		name string
		err  error
		want error // nil means: returned unchanged, matching none of the typed errors
	}{
		{"missing object", s3Error("NoSuchKey", http.StatusNotFound), ErrNotFound},
		{"missing bucket", s3Error("NoSuchBucket", http.StatusNotFound), ErrBucketNotFound},
		{"failed precondition", s3Error("PreconditionFailed", http.StatusPreconditionFailed), ErrAlreadyExists},
		{"server error", s3Error("InternalError", http.StatusInternalServerError), ErrUnavailable},
		{"slow down", s3Error("SlowDown", http.StatusServiceUnavailable), ErrUnavailable},
		{"wrapped s3 error", fmt.Errorf("wrapped: %w", s3Error("NoSuchKey", http.StatusNotFound)), ErrNotFound},
		{"deadline", context.DeadlineExceeded, ErrUnavailable},
		{"cancelled", fmt.Errorf("wrapped: %w", context.Canceled), ErrUnavailable},
		{"network", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, ErrUnavailable},
		{"cut-off body", io.ErrUnexpectedEOF, ErrUnavailable},
		{"access denied", s3Error("AccessDenied", http.StatusForbidden), ErrAccessDenied},
		{"segment too long on MinIO", s3Error("XMinioInvalidObjectName", http.StatusBadRequest), ErrInvalidName},
		{"bad name component on MinIO", s3Error("XMinioInvalidResourceName", http.StatusBadRequest), ErrInvalidName},
		{"key too long on S3", s3Error("KeyTooLongError", http.StatusBadRequest), ErrInvalidName},
		{"request timeout with status 400", s3Error("RequestTimeout", http.StatusBadRequest), ErrUnavailable},
		{"slow down with status 400", s3Error("SlowDown", http.StatusBadRequest), ErrUnavailable},
		{"slow down read", s3Error("SlowDownRead", http.StatusServiceUnavailable), ErrUnavailable},
		{"slow down write", s3Error("SlowDownWrite", http.StatusServiceUnavailable), ErrUnavailable},
		{"service unavailable code", s3Error("ServiceUnavailable", 0), ErrUnavailable},
		{"throttling", s3Error("Throttling", http.StatusBadRequest), ErrUnavailable},
		{"throttling exception", s3Error("ThrottlingException", http.StatusBadRequest), ErrUnavailable},
		{"request throttled", s3Error("RequestThrottled", http.StatusBadRequest), ErrUnavailable},
		{"request limit exceeded", s3Error("RequestLimitExceeded", http.StatusBadRequest), ErrUnavailable},
		{"too many requests code", s3Error("TooManyRequests", http.StatusBadRequest), ErrUnavailable},
		{"overlapping conditional writes on S3", s3Error("ConditionalRequestConflict", http.StatusConflict), ErrUnavailable},
		{"status 408 without a known code", s3Error("", http.StatusRequestTimeout), ErrUnavailable},
		{"status 429 without a known code", s3Error("", http.StatusTooManyRequests), ErrUnavailable},
		{"status 502 without a known code", s3Error("", http.StatusBadGateway), ErrUnavailable},
		{"status 499 of a MinIO that shuts down", s3Error("ClientDisconnected", 499), ErrUnavailable},
		{"status 499 without a known code", s3Error("", 499), ErrUnavailable},
		{"status 520 of a proxy", s3Error("", 520), ErrUnavailable},
		{"status 504 without a known code", s3Error("", http.StatusGatewayTimeout), ErrUnavailable},
		{"request error with status 400", s3Error("RequestError", http.StatusBadRequest), ErrUnavailable},
		{"internal error with status 400", s3Error("InternalError", http.StatusBadRequest), ErrUnavailable},
		{"expired token", s3Error("ExpiredToken", http.StatusBadRequest), ErrUnavailable},
		{"expired token exception", s3Error("ExpiredTokenException", http.StatusBadRequest), ErrUnavailable},
		{"status 498 is not 499", s3Error("", 498), nil},
		{"wrong signature", s3Error("SignatureDoesNotMatch", http.StatusForbidden), ErrCredentialsRefused},
		{"unknown access key", s3Error("InvalidAccessKeyId", http.StatusForbidden), ErrCredentialsRefused},
		{"other bad request", s3Error("InvalidArgument", http.StatusBadRequest), nil},
		{"something else", errors.New("something else"), nil},
	}
	typed := []error{ErrNotFound, ErrBucketNotFound, ErrAlreadyExists, ErrTooLarge, ErrAccessDenied, ErrCredentialsRefused, ErrInvalidName, ErrUnavailable}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mapError(tt.err)
			if !errors.Is(got, tt.err) {
				t.Errorf("mapError lost the original error: %v", got)
			}
			for _, candidate := range typed {
				expected := errors.Is(candidate, tt.want)
				if errors.Is(got, candidate) != expected {
					t.Errorf("errors.Is(%v, %v) = %t, want %t", got, candidate, !expected, expected)
				}
			}
		})
	}

	if mapError(nil) != nil {
		t.Error("mapError(nil) is not nil")
	}
}
