package blob

import (
	"NimbusDb/configurations"
	"NimbusDb/internal/s3fake"
	"context"
	"testing"
)

// testConfig returns a configuration that points at the fake S3 server.
func testConfig(fake *s3fake.Server) *configurations.Config {
	cfg := &configurations.Config{}
	cfg.Blob.Endpoint = fake.Endpoint()
	cfg.Blob.AccessKeyID = "test-key"
	cfg.Blob.SecretAccessKey = "test-secret"
	cfg.Blob.DeleteMarkerCleanupDelayDays = 3
	cfg.Blob.NonCurrentVersionCleanupDelayDays = 7
	cfg.Db.WorkerCount = 4
	return cfg
}

// newTestClient starts a fake S3 server with the bucket "bucket" and a client connected to it.
func newTestClient(t *testing.T) (*Client, *s3fake.Server) {
	t.Helper()
	fake := s3fake.New()
	t.Cleanup(fake.Close)
	fake.CreateBucket("bucket")

	client, err := NewClient(context.Background(), testConfig(fake))
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	return client, fake
}
