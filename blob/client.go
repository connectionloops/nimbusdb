// Package blob stores and reads objects in an S3 compatible object store through the MinIO client.
package blob

import (
	"NimbusDb/configurations"
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	// maxRetries is how often the MinIO client tries a request that failed in a retryable way.
	// The library default of 10 keeps a worker busy long after its request has timed out.
	maxRetries = 3
	// noRetries is the value of the MinIO client for "try once".
	noRetries = 1
	// startupCheckTimeout limits the connection test in NewClient.
	startupCheckTimeout = 10 * time.Second
	// lifecycleTimeout limits setting the lifecycle rules in CreateBucket.
	lifecycleTimeout = 30 * time.Second
)

// Client wraps the MinIO client and provides blob storage operations.
// It is safe for concurrent use.
type Client struct {
	// minioClient is the low-level MinIO client. Core is used instead of minio.Client
	// because its GetObject needs one round trip where minio.Client needs two.
	minioClient *minio.Core
	// createOnlyClient is a second MinIO client that never retries, used for create-only
	// writes. If such a write is stored but its answer gets lost, a retry would find
	// the object it has just created and report "already exists" for a create that
	// succeeded. Without retries the lost answer is reported as what it is: unknown.
	createOnlyClient *minio.Core
	// config is the application configuration, read for the lifecycle settings.
	config *configurations.Config
}

// NewClient creates a new MinIO client with the provided configuration and checks
// that the object store is reachable and accepts the credentials.
// It expects a configuration from configurations.Load, which has made sure that
// endpoint and credentials are set.
//
// params:
//   - ctx: Context for the connection check
//   - cfg: Configuration containing MinIO endpoint, credentials and worker count
//
// return:
//   - *Client: A new blob client instance
//   - error: An error if the client could not be initialized or the check failed
func NewClient(ctx context.Context, cfg *configurations.Config) (*Client, error) {
	// Both clients share one transport, and with it one connection pool.
	transport, transportErr := newTransport(cfg)
	minioClient, err := newMinioCore(cfg, transport, maxRetries)
	createOnlyClient, createOnlyErr := newMinioCore(cfg, transport, noRetries)
	if err := errors.Join(transportErr, err, createOnlyErr); err != nil {
		return nil, fmt.Errorf("failed to create MinIO client: %w", err)
	}

	client := &Client{minioClient: minioClient, createOnlyClient: createOnlyClient, config: cfg}
	if err := client.checkConnection(ctx, startupCheckTimeout); err != nil {
		return nil, fmt.Errorf("failed to connect to MinIO: %w", err)
	}
	return client, nil
}

// newMinioCore creates the MinIO client. It does not contact the object store.
func newMinioCore(cfg *configurations.Config, transport *http.Transport, retries int) (*minio.Core, error) {
	return minio.NewCore(cfg.Blob.Endpoint, &minio.Options{
		Creds:      credentials.NewStaticV4(cfg.Blob.AccessKeyID, cfg.Blob.SecretAccessKey, ""),
		Secure:     cfg.Blob.UseSSL,
		Transport:  transport,
		MaxRetries: retries,
	})
}

// newTransport returns the HTTP transport of the MinIO library with a connection pool
// that fits the workers. Every worker can have one storage request in flight; with the
// default of the library most requests would pay for a new connection once there are
// more workers than idle connections. The limit for all hosts together is raised with
// it where needed, because the lower of the two limits counts.
func newTransport(cfg *configurations.Config) (*http.Transport, error) {
	transport, err := minio.DefaultTransport(cfg.Blob.UseSSL)
	if transport != nil {
		transport.MaxIdleConnsPerHost = cfg.Db.WorkerCount
		transport.MaxIdleConns = max(transport.MaxIdleConns, cfg.Db.WorkerCount)
	}
	return transport, err
}

// checkConnection verifies that the object store answers and knows the credentials.
// AccessDenied counts as success: a least-privilege key may read and write objects
// without being allowed to list buckets, and the answer still proves that the
// endpoint is reachable and the key is valid.
//
// params:
//   - ctx: Context of the caller
//   - limit: How long to wait for the answer. An object store that accepts the
//     connection and never answers must not hold up the start forever.
//
// return:
//   - error: ErrUnavailable if there was no answer in time, or what the object store reported
func (c *Client) checkConnection(ctx context.Context, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	_, err := c.minioClient.ListBuckets(ctx)
	if err = mapError(err); errors.Is(err, ErrAccessDenied) {
		return nil
	}
	return err
}
