// Package blob stores and reads objects in an S3 compatible object store through the MinIO client.
package blob

import (
	"NimbusDb/configurations"
	"context"
	"errors"
	"fmt"
	"net/http"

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
	// probeObject is the name CheckBucket asks for. No object of NimbusDb can have it:
	// they all lie under a key, so their names contain a slash.
	probeObject = "nimbusdb-startup-check"
)

// Client wraps the MinIO client and provides blob storage operations on the one bucket
// of this server. It is safe for concurrent use.
type Client struct {
	// bucket is the name of the bucket that all operations use.
	bucket string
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

// NewClient creates a client for the bucket in the configuration. It does not contact
// the object store, see CheckBucket.
// It expects a configuration from configurations.Load, which has made sure that
// endpoint, credentials and bucket are set.
//
// params:
//   - cfg: Configuration containing MinIO endpoint, credentials, bucket and worker count
//
// return:
//   - *Client: A new blob client instance
//   - error: An error if the client could not be initialized
func NewClient(cfg *configurations.Config) (*Client, error) {
	// Both clients share one transport, and with it one connection pool.
	transport, transportErr := newTransport(cfg)
	minioClient, err := newMinioCore(cfg, transport, maxRetries)
	writeClient, writeErr := newMinioCore(cfg, transport, noRetries)
	if err := errors.Join(transportErr, err, writeErr); err != nil {
		return nil, fmt.Errorf("failed to create MinIO client: %w", err)
	}
	return &Client{bucket: cfg.Blob.Bucket, minioClient: minioClient, writeClient: writeClient}, nil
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

// CheckBucket asks the object store whether this server can use its bucket.
// It reads an object that does not exist, because that needs exactly the permissions
// that reading needs later; asking for the bucket itself needs one more on MinIO. It has
// to be a GET: the answer to a HEAD has no body, and without one a missing bucket can
// look like a missing object. Nothing is written, so a key that may only read passes.
//
// params:
//   - ctx: Limits the wait. An object store that accepts the connection and never
//     answers must not hold up the start forever.
//
// return:
//   - error: Nil if the bucket can be read, ErrUnavailable if there was no clear answer,
//     and otherwise why not: ErrBucketNotFound, ErrAccessDenied, ErrCredentialsRefused
//     or whatever else the object store reported
func (c *Client) CheckBucket(ctx context.Context) error {
	if _, err := c.Read(ctx, probeObject, 0); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrTooLarge) {
		return err
	}
	return nil
}
