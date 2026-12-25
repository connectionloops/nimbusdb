package manifest

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/dgraph-io/ristretto/v2"
)

// ManifestFileName is the name of the manifest stored at partition root.
const ManifestFileName = "manifest.json"

// This function creates a new Ristretto-backed manifest cache.
func NewManifestCache(Config *configurations.Config) *ristretto.Cache[string, *Manifest] {
	cache, err := ristretto.NewCache(&ristretto.Config[string, *Manifest]{
		NumCounters: 1e7,                                                     // number of keys to track frequency of (10M).
		MaxCost:     int64(Config.Db.ManifestCacheMaxMemoryMb * 1024 * 1024), // maximum cost of cache (in bytes).
		BufferItems: 64,                                                      // number of keys per Get buffer.
	})
	if err != nil {
		panic(err)
	}
	return cache
}

// LoadManifest returns the manifest for a partition.
// It first checks the cache; if not present it loads from blob storage and caches the result.
// If the manifest file does not exist yet (new partition), an empty manifest is returned and cached.
func LoadManifest(
	ctx context.Context,
	cache *ristretto.Cache[string, *Manifest],
	blobClient *blob.Client,
	partitionKey string,
	bucketName string,
) (*Manifest, error) {
	if cache == nil || blobClient == nil {
		return nil, errors.New("manifest cache and blob client must be initialized")
	}

	if m, found := cache.Get(partitionKey); found {
		return m, nil
	}

	manifestPath := fmt.Sprintf("%s/%s", partitionKey, ManifestFileName)
	data, err := blobClient.ReadFile(ctx, bucketName, manifestPath, "")
	if err != nil {
		if blob.IsMinIOBlobNotFoundError(err) {
			empty := &Manifest{
				Files: []File{},
			}
			empty.WriteVersion.Store(0)
			empty.FlushVersion.Store(0)
			cache.Set(partitionKey, empty, int64(len(partitionKey)))
			return empty, nil
		}
		return nil, fmt.Errorf("failed to load manifest %s: %w", manifestPath, err)
	}

	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("failed to deserialize manifest: %w", err)
	}

	cache.Set(partitionKey, &m, int64(len(partitionKey)+len(data)))
	return &m, nil
}

// UpdateManifestForLineWrite appends a new file entry to the manifest, bumps WriteVersion,
// and updates the cache for the partition.
func UpdateManifestForLineWrite(
	cache *ristretto.Cache[string, *Manifest],
	partitionKey string,
	manifest *Manifest,
	fileName string,
	versionID string,
) error {
	if cache == nil {
		return errors.New("manifest cache must be initialized")
	}
	if manifest == nil {
		return errors.New("manifest cannot be nil")
	}

	manifest.mu.Lock()
	defer manifest.mu.Unlock()

	manifest.Files = append(manifest.Files, File{
		Path:      fileName,
		VersionId: versionID,
	})

	manifest.WriteVersion.Add(1)
	cache.Set(partitionKey, manifest, 1)
	return nil
}

// AppendFileToManifest loads the manifest (from cache/blob) and appends the new file entry.
// Primary helper for line writes so callers don't have to orchestrate multi-step logic.
func AppendFileToManifest(
	ctx context.Context,
	cache *ristretto.Cache[string, *Manifest],
	blobClient *blob.Client,
	partitionKey string,
	bucketName string,
	fileName string,
	versionID string,
) (*Manifest, error) {
	manifestData, err := LoadManifest(ctx, cache, blobClient, partitionKey, bucketName)
	if err != nil {
		return nil, err
	}

	if err := UpdateManifestForLineWrite(cache, partitionKey, manifestData, fileName, versionID); err != nil {
		return nil, err
	}

	return manifestData, nil
}
