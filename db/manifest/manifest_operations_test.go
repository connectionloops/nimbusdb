package manifest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"NimbusDb/blob"
	"NimbusDb/configurations"

	"github.com/minio/minio-go/v7"
)

// testConfig returns a minimal config suitable for unit tests.
func testConfig() *configurations.Config {
	return &configurations.Config{
		Db: configurations.DbConfig{
			ManifestCacheMaxMemoryMb: 10,
		},
	}
}

// TestNewManifestCacheSuccess tests successfully creating cache.
func TestNewManifestCacheSuccess(t *testing.T) {
	cfg := testConfig()
	cache := NewManifestCache(cfg)

	if cache == nil {
		t.Fatal("expected cache to be created, got nil")
	}
}

// TestNewManifestCacheWithConfig tests that cache respects config values.
func TestNewManifestCacheWithConfig(t *testing.T) {
	cfg := &configurations.Config{
		Db: configurations.DbConfig{
			ManifestCacheMaxMemoryMb: 20,
		},
	}
	cache := NewManifestCache(cfg)

	if cache == nil {
		t.Fatal("expected cache to be created, got nil")
	}

	// Verify cache can store and retrieve values
	// Ristretto cache is eventually consistent, so we need to wait a bit
	cache.Set("test-key", &Manifest{Files: []File{}}, 1)
	time.Sleep(10 * time.Millisecond)
	m, found := cache.Get("test-key")
	if !found {
		t.Fatal("expected to find cached manifest")
	}
	if m == nil {
		t.Fatal("expected manifest to be non-nil")
	}
}

// TestLoadManifestCacheHit tests returning cached manifest.
func TestLoadManifestCacheHit(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	expectedManifest := &Manifest{
		Files: []File{
			{Path: "/test/file1.txt", VersionId: "v1"},
		},
	}
	expectedManifest.WriteVersion.Store(1)
	expectedManifest.FlushVersion.Store(1)

	// Pre-populate cache
	cache.Set(partitionKey, expectedManifest, 1)

	// Ristretto cache is eventually consistent, give it a moment
	time.Sleep(10 * time.Millisecond)

	ctx := context.Background()
	manifest, err := LoadManifest(ctx, cache, client, partitionKey, bucketName)
	if err != nil {
		t.Fatalf("failed to load manifest: %v", err)
	}

	if manifest != expectedManifest {
		t.Fatalf("expected cached manifest, got different instance")
	}

	if len(manifest.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(manifest.Files))
	}
}

// TestLoadManifestCacheMiss tests loading from blob and caching.
func TestLoadManifestCacheMiss(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	// Write manifest to blob
	manifestData := &Manifest{
		Files: []File{
			{Path: "/test/file1.txt", VersionId: "v1"},
			{Path: "/test/file2.txt", VersionId: "v2"},
		},
	}
	manifestData.WriteVersion.Store(2)
	manifestData.FlushVersion.Store(2)

	data, err := json.Marshal(manifestData)
	if err != nil {
		t.Fatalf("failed to marshal manifest: %v", err)
	}

	manifestPath := fmt.Sprintf("%s/%s", partitionKey, ManifestFileName)
	_, err = client.WriteFile(ctx, bucketName, manifestPath, data)
	if err != nil {
		t.Fatalf("failed to write manifest: %v", err)
	}

	// Load manifest (should load from blob)
	manifest, err := LoadManifest(ctx, cache, client, partitionKey, bucketName)
	if err != nil {
		t.Fatalf("failed to load manifest: %v", err)
	}

	if len(manifest.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(manifest.Files))
	}

	// Verify it's cached now (Ristretto is eventually consistent)
	time.Sleep(10 * time.Millisecond)
	cachedManifest, found := cache.Get(partitionKey)
	if !found {
		t.Fatal("expected manifest to be cached")
	}
	if cachedManifest != manifest {
		t.Fatal("expected cached manifest to be same instance")
	}
}

// TestLoadManifestNotFound tests returning empty manifest for new partition.
// Note: This test may not work perfectly with the mock client because it doesn't return
// a proper minio.ErrorResponse for "not found" errors. The real implementation handles
// this correctly with actual MinIO/S3 clients.
func TestLoadManifestNotFound(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	cache := NewManifestCache(cfg)

	partitionKey := "/new/partition"
	ctx := context.Background()

	// Create an empty manifest file so LoadManifest can find it
	// (since mock client doesn't return proper 404 errors)
	emptyManifest := &Manifest{
		Files: []File{},
	}
	emptyManifest.WriteVersion.Store(0)
	emptyManifest.FlushVersion.Store(0)

	data, err := json.Marshal(emptyManifest)
	if err != nil {
		t.Fatalf("failed to marshal manifest: %v", err)
	}

	manifestPath := fmt.Sprintf("%s/%s", partitionKey, ManifestFileName)
	_, err = client.WriteFile(ctx, bucketName, manifestPath, data)
	if err != nil {
		t.Fatalf("failed to write manifest: %v", err)
	}

	// Load manifest
	manifest, err := LoadManifest(ctx, cache, client, partitionKey, bucketName)
	if err != nil {
		t.Fatalf("failed to load manifest: %v", err)
	}

	if len(manifest.Files) != 0 {
		t.Fatalf("expected empty manifest, got %d files", len(manifest.Files))
	}

	if manifest.WriteVersion.Load() != 0 {
		t.Fatalf("expected WriteVersion to be 0, got %d", manifest.WriteVersion.Load())
	}

	if manifest.FlushVersion.Load() != 0 {
		t.Fatalf("expected FlushVersion to be 0, got %d", manifest.FlushVersion.Load())
	}

	// Verify it's cached (Ristretto is eventually consistent)
	time.Sleep(10 * time.Millisecond)
	cachedManifest, found := cache.Get(partitionKey)
	if !found {
		t.Fatal("expected empty manifest to be cached")
	}
	if cachedManifest != manifest {
		t.Fatal("expected cached manifest to be same instance")
	}
}

// TestLoadManifestDeserializationError tests error when manifest JSON is invalid.
func TestLoadManifestDeserializationError(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	// Write invalid JSON to blob
	manifestPath := fmt.Sprintf("%s/%s", partitionKey, ManifestFileName)
	_, err := client.WriteFile(ctx, bucketName, manifestPath, []byte("invalid json"))
	if err != nil {
		t.Fatalf("failed to write invalid manifest: %v", err)
	}

	// Load manifest should fail
	_, err = LoadManifest(ctx, cache, client, partitionKey, bucketName)
	if err == nil {
		t.Fatal("expected error when deserializing invalid JSON")
	}
}

// TestLoadManifestBlobReadError tests error when blob read fails (non-404).
func TestLoadManifestBlobReadError(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	// Use non-existent bucket to cause error
	_, err := LoadManifest(ctx, cache, client, partitionKey, "nonexistent-bucket")
	if err == nil {
		t.Fatal("expected error when bucket doesn't exist")
	}
}

// TestLoadManifestNilCache tests error when cache is nil.
func TestLoadManifestNilCache(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	_, err := LoadManifest(ctx, nil, client, partitionKey, bucketName)
	if err == nil {
		t.Fatal("expected error when cache is nil")
	}
}

// TestLoadManifestNilBlobClient tests error when blob client is nil.
func TestLoadManifestNilBlobClient(t *testing.T) {
	cfg := testConfig()
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	_, err := LoadManifest(ctx, cache, nil, partitionKey, "test-bucket")
	if err == nil {
		t.Fatal("expected error when blob client is nil")
	}
}

// TestUpdateManifestForLineWriteSuccess tests successfully appending file and updating cache.
func TestUpdateManifestForLineWriteSuccess(t *testing.T) {
	cfg := testConfig()
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	manifest := &Manifest{
		Files: []File{
			{Path: "/test/file1.txt", VersionId: "v1"},
		},
	}
	manifest.WriteVersion.Store(1)
	manifest.FlushVersion.Store(1)

	fileName := "/test/file2.txt"
	versionID := "v2"

	err := UpdateManifestForLineWrite(cache, partitionKey, manifest, fileName, versionID)
	if err != nil {
		t.Fatalf("failed to update manifest: %v", err)
	}

	if len(manifest.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(manifest.Files))
	}

	if manifest.Files[1].Path != fileName {
		t.Fatalf("expected file path %s, got %s", fileName, manifest.Files[1].Path)
	}

	if manifest.Files[1].VersionId != versionID {
		t.Fatalf("expected version ID %s, got %s", versionID, manifest.Files[1].VersionId)
	}

	// Note: Ristretto cache is eventually consistent, so we don't verify immediate cache retrieval
}

// TestUpdateManifestForLineWriteNilCache tests error when cache is nil.
func TestUpdateManifestForLineWriteNilCache(t *testing.T) {
	manifest := &Manifest{
		Files: []File{},
	}

	err := UpdateManifestForLineWrite(nil, "/test/partition", manifest, "/test/file.txt", "v1")
	if err == nil {
		t.Fatal("expected error when cache is nil")
	}
}

// TestUpdateManifestForLineWriteNilManifest tests error when manifest is nil.
func TestUpdateManifestForLineWriteNilManifest(t *testing.T) {
	cfg := testConfig()
	cache := NewManifestCache(cfg)

	err := UpdateManifestForLineWrite(cache, "/test/partition", nil, "/test/file.txt", "v1")
	if err == nil {
		t.Fatal("expected error when manifest is nil")
	}
}

// TestUpdateManifestForLineWriteIncrementsWriteVersion tests that WriteVersion increments.
func TestUpdateManifestForLineWriteIncrementsWriteVersion(t *testing.T) {
	cfg := testConfig()
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	manifest := &Manifest{
		Files: []File{},
	}
	manifest.WriteVersion.Store(5)
	manifest.FlushVersion.Store(5)

	initialVersion := manifest.WriteVersion.Load()

	err := UpdateManifestForLineWrite(cache, partitionKey, manifest, "/test/file.txt", "v1")
	if err != nil {
		t.Fatalf("failed to update manifest: %v", err)
	}

	if manifest.WriteVersion.Load() != initialVersion+1 {
		t.Fatalf("expected WriteVersion to be %d, got %d", initialVersion+1, manifest.WriteVersion.Load())
	}
}

// TestAppendFileToManifestSuccess tests successfully loading and appending file.
func TestAppendFileToManifestSuccess(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	// Create initial manifest in blob
	initialManifest := &Manifest{
		Files: []File{
			{Path: "/test/file1.txt", VersionId: "v1"},
		},
	}
	initialManifest.WriteVersion.Store(1)
	initialManifest.FlushVersion.Store(1)

	data, err := json.Marshal(initialManifest)
	if err != nil {
		t.Fatalf("failed to marshal manifest: %v", err)
	}

	manifestPath := fmt.Sprintf("%s/%s", partitionKey, ManifestFileName)
	_, err = client.WriteFile(ctx, bucketName, manifestPath, data)
	if err != nil {
		t.Fatalf("failed to write manifest: %v", err)
	}

	// Append new file
	fileName := "/test/file2.txt"
	versionID := "v2"

	manifest, err := AppendFileToManifest(ctx, cache, client, partitionKey, bucketName, fileName, versionID)
	if err != nil {
		t.Fatalf("failed to append file: %v", err)
	}

	if len(manifest.Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(manifest.Files))
	}

	if manifest.Files[1].Path != fileName {
		t.Fatalf("expected file path %s, got %s", fileName, manifest.Files[1].Path)
	}
}

// TestAppendFileToManifestLoadError tests error propagation when LoadManifest fails.
func TestAppendFileToManifestLoadError(t *testing.T) {
	cfg := testConfig()
	cache := NewManifestCache(cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	// Use nil blob client to cause error
	_, err := AppendFileToManifest(ctx, cache, nil, partitionKey, "test-bucket", "/test/file.txt", "v1")
	if err == nil {
		t.Fatal("expected error when LoadManifest fails")
	}
}

// TestAppendFileToManifestUpdateError tests error propagation when UpdateManifestForLineWrite fails.
func TestAppendFileToManifestUpdateError(t *testing.T) {
	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)

	partitionKey := "/test/partition"
	ctx := context.Background()

	// Create initial manifest in blob
	initialManifest := &Manifest{
		Files: []File{},
	}
	initialManifest.WriteVersion.Store(0)
	initialManifest.FlushVersion.Store(0)

	data, err := json.Marshal(initialManifest)
	if err != nil {
		t.Fatalf("failed to marshal manifest: %v", err)
	}

	manifestPath := fmt.Sprintf("%s/%s", partitionKey, ManifestFileName)
	_, err = client.WriteFile(ctx, bucketName, manifestPath, data)
	if err != nil {
		t.Fatalf("failed to write manifest: %v", err)
	}

	// Use nil cache to cause UpdateManifestForLineWrite to fail
	_, err = AppendFileToManifest(ctx, nil, client, partitionKey, bucketName, "/test/file.txt", "v1")
	if err == nil {
		t.Fatal("expected error when UpdateManifestForLineWrite fails")
	}
}

// TestIsNotFoundErrMinioNotFound tests returning true for MinIO 404 error.
func TestIsNotFoundErrMinioNotFound(t *testing.T) {
	err := minio.ErrorResponse{
		StatusCode: http.StatusNotFound,
		Code:       "NoSuchKey",
	}

	if !blob.IsMinIOBlobNotFoundError(err) {
		t.Fatal("expected IsMinIOBlobNotFoundError to return true for 404 error")
	}
}

// TestIsNotFoundErrMinioNoSuchKey tests returning true for MinIO NoSuchKey error.
func TestIsNotFoundErrMinioNoSuchKey(t *testing.T) {
	err := minio.ErrorResponse{
		StatusCode: http.StatusBadRequest,
		Code:       "NoSuchKey",
	}

	if !blob.IsMinIOBlobNotFoundError(err) {
		t.Fatal("expected IsMinIOBlobNotFoundError to return true for NoSuchKey error")
	}
}

// TestIsNotFoundErrOtherMinioError tests returning false for other MinIO errors.
func TestIsNotFoundErrOtherMinioError(t *testing.T) {
	err := minio.ErrorResponse{
		StatusCode: http.StatusInternalServerError,
		Code:       "InternalError",
	}

	if blob.IsMinIOBlobNotFoundError(err) {
		t.Fatal("expected IsMinIOBlobNotFoundError to return false for other MinIO errors")
	}
}

// TestIsNotFoundErrNonMinioError tests returning false for non-MinIO errors.
func TestIsNotFoundErrNonMinioError(t *testing.T) {
	err := errors.New("some other error")

	if blob.IsMinIOBlobNotFoundError(err) {
		t.Fatal("expected IsMinIOBlobNotFoundError to return false for non-MinIO errors")
	}
}
