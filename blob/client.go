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
	// maxRetries is how often the MinIO client tries a GET or a HEAD that failed in a
	// retryable way. The library default of 10 keeps a worker busy long after its
	// request has timed out. Writes are not tried again at all, see writeClient.
	maxRetries = 3
	// noRetries is the value of the MinIO client for "try once".
	noRetries = 1
	// startupCheckTimeout limits the connection test in NewClient.
	startupCheckTimeout = 10 * time.Second
)

// Client wraps the MinIO client and provides blob storage operations.
// It is safe for concurrent use.
type Client struct {
	// minioClient is the low-level MinIO client for everything that changes nothing:
	// reading and asking. It tries again by itself. Core is used instead of
	// minio.Client because its GetObject needs one round trip where minio.Client needs two.
	minioClient *minio.Core
	// writeClient is a second MinIO client that never retries, used for every write.
	// A write that got no answer may have been stored, or may still be stored later.
	// The caller has to know that, and it cannot when the library quietly sends the
	// write again and reports only the answer of the last try:
	//   - a create-only write would find the object it has just created and report
	//     "already exists" for a create that succeeded;
	//   - a plain write would look finished, while its first try can still arrive at
	//     the object store after a newer write and put the older content back.
	// Without retries the lost answer is reported as what it is: unknown. NimbusDb
	// passes that on to its client and never sends a write a second time itself.
	// Go's HTTP transport does not either: it only repeats a request by itself that
	// it takes for repeatable, and a PUT without an Idempotency-Key header is not,
	// unless not one byte of it was written to the connection.
	writeClient *minio.Core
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
	writeClient, writeErr := newMinioCore(cfg, transport, noRetries)
	if err := errors.Join(transportErr, err, writeErr); err != nil {
		return nil, fmt.Errorf("failed to create MinIO client: %w", err)
	}

	client := &Client{minioClient: minioClient, writeClient: writeClient}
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
// that fits the server. Every worker can have one storage request in flight, and every
// line reader as many as it fetches objects at the same time; with the default of the
// library most requests would pay for a new connection once there are more requests in
// flight than idle connections. The limit for all hosts together is raised with it
// where needed, because the lower of the two limits counts.
func newTransport(cfg *configurations.Config) (*http.Transport, error) {
	transport, err := minio.DefaultTransport(cfg.Blob.UseSSL)
	if transport != nil {
		connections := cfg.Db.WorkerCount + cfg.Db.LineReaders*cfg.Db.MaxConcurrentReads
		transport.MaxIdleConnsPerHost = connections
		transport.MaxIdleConns = max(transport.MaxIdleConns, connections)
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
