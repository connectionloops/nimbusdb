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
		{"missing bucket", s3Error("NoSuchBucket", http.StatusNotFound), ErrNotFound},
		{"failed precondition", s3Error("PreconditionFailed", http.StatusPreconditionFailed), ErrAlreadyExists},
		{"server error", s3Error("InternalError", http.StatusInternalServerError), ErrUnavailable},
		{"slow down", s3Error("SlowDown", http.StatusServiceUnavailable), ErrUnavailable},
		{"wrapped s3 error", fmt.Errorf("wrapped: %w", s3Error("NoSuchKey", http.StatusNotFound)), ErrNotFound},
		{"deadline", context.DeadlineExceeded, ErrUnavailable},
		{"cancelled", fmt.Errorf("wrapped: %w", context.Canceled), ErrUnavailable},
		{"network", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, ErrUnavailable},
		{"cut-off body", io.ErrUnexpectedEOF, ErrUnavailable},
		{"access denied", s3Error("AccessDenied", http.StatusForbidden), nil},
		{"something else", errors.New("something else"), nil},
	}
	typed := []error{ErrNotFound, ErrAlreadyExists, ErrTooLarge, ErrUnavailable}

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
