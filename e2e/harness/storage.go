package harness

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// storageTimeout bounds every direct storage call of a test.
const storageTimeout = 30 * time.Second

// bucketPrefix starts every test bucket. The key NimbusDb gets in compose.yaml may only touch buckets named nimbus-*.
const bucketPrefix = "nimbus-e2e-"

// Storage talks S3 to the object storage behind NimbusDb.
type Storage struct {
	// Client is the raw S3 client, for load tests that need full control.
	Client *minio.Client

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
	return &Storage{Client: client, t: t}
}

// storageLogin returns the S3 login of a stack.
func storageLogin(endpoints Endpoints) *credentials.Credentials {
	return credentials.NewStaticV4(endpoints.S3AccessKey, endpoints.S3SecretKey, "")
}

// forTest returns the same client bound to another test.
func (s *Storage) forTest(t testing.TB) *Storage { return &Storage{Client: s.Client, t: t} }

// NewBucket creates an empty bucket that is removed with its content when the test ends.
//
// return:
//   - string: The unique bucket name.
func (s *Storage) NewBucket() string {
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

// NewVersionedBucket creates a bucket that keeps every version, so a test can count how often an object was written.
//
// return:
//   - string: The unique bucket name.
func (s *Storage) NewVersionedBucket() string {
	s.t.Helper()
	bucket := s.NewBucket()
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

// Put stores an object directly.
//
// params:
//   - bucket: The bucket name.
//   - key: The object key.
//   - body: The bytes to store.
func (s *Storage) Put(bucket, key string, body []byte) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	_, err := s.Client.PutObject(ctx, bucket, key, bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{})
	if err != nil {
		s.t.Fatalf("put %s/%q directly: %v", bucket, key, err)
	}
}

// Get fetches an object directly.
//
// params:
//   - bucket: The bucket name.
//   - key: The object key.
//
// return:
//   - []byte: The stored bytes.
//   - error: Why the object could not be read, for example because it does not exist.
func (s *Storage) Get(bucket, key string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	object, err := s.Client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = object.Close() }()
	return io.ReadAll(object)
}

// Find fetches an object directly and tells a missing object from a failure.
//
// params:
//   - bucket: The bucket name.
//   - key: The object key.
//
// return:
//   - content: The stored bytes.
//   - exists: False when there is no such object.
//   - err: Why nobody knows, for example because the storage does not answer.
func (s *Storage) Find(bucket, key string) (content []byte, exists bool, err error) {
	content, err = s.Get(bucket, key)
	if minio.ToErrorResponse(err).Code == minio.NoSuchKey {
		return nil, false, nil
	}
	return content, err == nil, err
}

// IsMissing asserts that the storage has no such object.
//
// params:
//   - bucket: The bucket name.
//   - key: The object key.
func (s *Storage) IsMissing(bucket, key string) {
	s.t.Helper()
	if content, exists, err := s.Find(bucket, key); exists || err != nil {
		s.t.Errorf("%s/%q must not exist in the storage, but it holds %s, error %v", bucket, key, Preview(content), err)
	}
}

// Holds asserts that the storage has exactly these bytes under this key.
//
// params:
//   - bucket: The bucket name.
//   - key: The object key.
//   - want: The expected bytes.
func (s *Storage) Holds(bucket, key string, want []byte) {
	s.t.Helper()
	got, err := s.Get(bucket, key)
	if err != nil {
		s.t.Errorf("read %s/%q directly: %v", bucket, key, err)
	} else if !bytes.Equal(got, want) {
		s.t.Errorf("storage holds %s under %s/%q, want %s", Preview(got), bucket, key, Preview(want))
	}
}

// Remove deletes an object directly.
//
// params:
//   - bucket: The bucket name.
//   - key: The object key.
func (s *Storage) Remove(bucket, key string) {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := s.Client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{}); err != nil {
		s.t.Fatalf("remove %s/%q directly: %v", bucket, key, err)
	}
}

// Versions counts the stored versions of every object in a versioned bucket.
//
// params:
//   - bucket: The bucket name.
//
// return:
//   - map[string]int: The number of versions by object key.
func (s *Storage) Versions(bucket string) map[string]int {
	s.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	versions := map[string]int{}
	for object := range s.Client.ListObjects(ctx, bucket, minio.ListObjectsOptions{WithVersions: true, Recursive: true}) {
		if object.Err != nil {
			s.t.Fatalf("list versions in %s: %v", bucket, object.Err)
		}
		versions[object.Key]++
	}
	return versions
}
