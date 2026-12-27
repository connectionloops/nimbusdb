package harness

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// storageTimeout bounds every direct storage call of a test.
const storageTimeout = 30 * time.Second

// bucketPrefix starts every test bucket. The key NimbusDb gets in compose.yaml may only touch buckets named nimbus-*.
const bucketPrefix = "nimbus-e2e-"

// Storage talks S3 to the bucket of a NimbusDb.
type Storage struct {
	// Client is the raw S3 client, for load tests that need full control.
	Client *minio.Client
	// Bucket is the bucket of the server.
	Bucket string

	// prefix starts every key, see DB.NewRange.
	prefix string
	// t is the test that owns the client.
	t testing.TB
}

// newStorage builds the client. It does not connect yet.
func newStorage(t testing.TB, endpoints Endpoints) *Storage {
	t.Helper()
	client, err := minio.New(endpoints.S3Endpoint, &minio.Options{
		Creds: storageLogin(endpoints),
	})
	if err != nil {
		t.Fatalf("create S3 client for %s: %v", endpoints.S3Endpoint, err)
	}
	return &Storage{Client: client, Bucket: endpoints.Bucket, t: t}
}

// storageLogin returns the S3 login of a stack.
func storageLogin(endpoints Endpoints) *credentials.Credentials {
	return credentials.NewStaticV4(endpoints.S3AccessKey, endpoints.S3SecretKey, "")
}

// forTest returns the same client bound to another test.
func (s *Storage) forTest(t testing.TB) *Storage {
	bound := *s
	bound.t = t
	return &bound
}

// newBucket creates an empty bucket that is removed with its content when the test ends.
//
// return:
//   - string: The unique bucket name.
func (s *Storage) newBucket() string {
	s.t.Helper()
	bucket := fmt.Sprintf("%s%016x", bucketPrefix, rand.Uint64())
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := s.Client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
		s.t.Fatalf("create bucket %s: %v", bucket, err)
	}
	s.t.Cleanup(func() { s.removeBucket(bucket) })
	return bucket
}

// newVersionedBucket creates a bucket that keeps every version, so a test can count how often an object was written.
//
// return:
//   - string: The unique bucket name.
func (s *Storage) newVersionedBucket() string {
	s.t.Helper()
	bucket := s.newBucket()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := s.Client.EnableVersioning(ctx, bucket); err != nil {
		s.t.Fatalf("enable versioning on %s: %v", bucket, err)
	}
	return bucket
}

// removeBucket deletes a bucket with everything in it. A leftover bucket is a nuisance, not a test failure.
func (s *Storage) removeBucket(bucket string) {
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := s.Client.RemoveBucketWithOptions(ctx, bucket, minio.RemoveBucketOptions{ForceDelete: true}); err != nil {
		s.t.Logf("bucket %s was left behind: %v", bucket, err)
	}
}

// removeRange deletes all objects whose keys start with the prefix. What is left behind does not disturb anybody.
func (s *Storage) removeRange() {
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	// With this option, MinIO removes everything below a key.
	if err := s.Client.RemoveObject(ctx, s.Bucket, s.prefix, minio.RemoveObjectOptions{ForceDelete: true}); err != nil {
		s.t.Logf("the objects under %s were left behind: %v", s.prefix, err)
	}
}

// Put stores an object directly.
//
// params:
//   - key: The object key.
//   - body: The bytes to store.
func (s *Storage) Put(key string, body []byte) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	_, err := s.Client.PutObject(ctx, s.Bucket, s.prefix+key, bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{})
	if err != nil {
		s.t.Fatalf("put %q directly: %v", key, err)
	}
}

// Get fetches an object directly.
//
// params:
//   - key: The object key.
//
// return:
//   - []byte: The stored bytes.
//   - error: Why the object could not be read, for example because it does not exist.
func (s *Storage) Get(key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	object, err := s.Client.GetObject(ctx, s.Bucket, s.prefix+key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = object.Close() }()
	return io.ReadAll(object)
}

// Find fetches an object directly and tells a missing object from a failure.
//
// params:
//   - key: The object key.
//
// return:
//   - content: The stored bytes.
//   - exists: False when there is no such object.
//   - err: Why nobody knows, for example because the storage does not answer.
func (s *Storage) Find(key string) (content []byte, exists bool, err error) {
	content, err = s.Get(key)
	if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
		return nil, false, nil
	}
	return content, err == nil, err
}

// IsMissing asserts that the storage has no such object.
//
// params:
//   - key: The object key.
func (s *Storage) IsMissing(key string) {
	s.t.Helper()
	if content, exists, err := s.Find(key); exists || err != nil {
		s.t.Errorf("%q must not exist in the storage, but it holds %s, error %v", key, Preview(content), err)
	}
}

// Holds asserts that the storage has exactly these bytes under this key.
//
// params:
//   - key: The object key.
//   - want: The expected bytes.
func (s *Storage) Holds(key string, want []byte) {
	s.t.Helper()
	got, err := s.Get(key)
	if err != nil {
		s.t.Errorf("read %q directly: %v", key, err)
	} else if !bytes.Equal(got, want) {
		s.t.Errorf("storage holds %s under %q, want %s", Preview(got), key, Preview(want))
	}
}

// Remove deletes an object directly.
//
// params:
//   - key: The object key.
func (s *Storage) Remove(key string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := s.Client.RemoveObject(ctx, s.Bucket, s.prefix+key, minio.RemoveObjectOptions{}); err != nil {
		s.t.Fatalf("remove %q directly: %v", key, err)
	}
}

// Versions counts the stored versions of every object. In a bucket without versions that is one for each.
//
// params:
//
// return:
//   - map[string]int: The number of versions by object key.
func (s *Storage) Versions() map[string]int {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	versions := map[string]int{}
	for object := range s.Client.ListObjects(ctx, s.Bucket, minio.ListObjectsOptions{Prefix: s.prefix, WithVersions: true, Recursive: true}) {
		if object.Err != nil {
			s.t.Fatalf("list the bucket %s: %v", s.Bucket, object.Err)
		}
		versions[strings.TrimPrefix(object.Key, s.prefix)]++
	}
	return versions
}
