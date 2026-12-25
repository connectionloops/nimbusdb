package db

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	"NimbusDb/blob"
	"NimbusDb/db/manifest"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog/log"
)

const (
	// PointWrite represents a write operation.
	// See devdocs/api.md (Operation Types) for details.
	PointWrite = 0
	// PointRead represents a read operation.
	// See devdocs/api.md (Operation Types) for details.
	PointRead = 1
	// LineWrite represents a write operation.
	// See devdocs/api.md (Operation Types) for details.
	LineWrite = 2
	// LineRead represents a read operation.
	// See devdocs/api.md (Operation Types) for details.
	LineRead = 3
)

// ShardHandlerInfo holds subscription and channel information for a shard handler.
type ShardHandlerInfo struct {
	Subscription *nats.Subscription
	Channel      chan *nats.Msg
}

// LineReadFile represents a single file returned as part of a line partition read.
type LineReadFile struct {
	// Path is the absolute blob path for the entry.
	Path string `json:"path"`
	// VersionID is the blob version identifier to guarantee consistent reads.
	VersionID string `json:"versionId"`
	// Data holds the opaque payload that was originally written (base64 encoded in JSON responses).
	Data []byte `json:"data"`
}

// LineReadResponse captures the payload returned back to clients for a line read.
type LineReadResponse struct {
	// Status mirrors the DbResponse semantics for easier client handling.
	Status int `json:"status"`
	// Error is populated only when Status != 200.
	Error string `json:"error"`
	// Files contains the manifest-ordered collection of objects stored under the partition.
	Files []LineReadFile `json:"files"`
}

// StartShardHandlers initializes and starts all NATS shard operation handlers.
// It subscribes to shard operation subjects for the shards this node owns.
// Currently subscribes to all shards (0 to shardCount-1) as a placeholder
// until shard ownership is implemented via raft manifest cluster.
// Panics if InitializeGlobals has not been called first.
//
// return:
//   - []*ShardHandlerInfo: All handler info created for shard handlers (includes channels for cleanup)
func StartShardHandlers() []*ShardHandlerInfo {
	if globalConfig == nil || globalNATSConn == nil || globalBlobClient == nil {
		log.Fatal().Msg("InitializeGlobals must be called before StartShardHandlers")
	}

	state := GetGlobalState()
	if state == nil {
		log.Fatal().Msg("Global state must be initialized before StartShardHandlers")
	}

	shardIDs := state.GetShardIDs()
	if len(shardIDs) == 0 {
		log.Warn().Msg("No shards assigned to this node")
		return nil
	}

	handlers := make([]*ShardHandlerInfo, 0, len(shardIDs))

	// Subscribe to each shard operation subject
	for _, shardID := range shardIDs {
		subject := fmt.Sprintf("%s.shards.%d.op", globalConfig.NATS.SubjectPrefix, shardID)
		ch := make(chan *nats.Msg, globalConfig.Db.ChannelBufferSize)
		sub, err := globalNATSConn.ChanSubscribe(subject, ch)
		if err != nil {
			log.Fatal().Err(err).Uint16("shardID", shardID).Msg("Failed to subscribe to shard operation subject")
		}

		// Start handler goroutine for this shard's channel to handle the messages
		go handleShardOperation(shardID, ch)

		handlers = append(handlers, &ShardHandlerInfo{
			Subscription: sub,
			Channel:      ch,
		})

		log.Info().Uint16("shardID", shardID).Str("subject", subject).Msg("Subscribed to shard operation subject")
	}
	return handlers
}

// handleShardOperation handles requests for shard operations (write/read).
// It processes the operation based on the type header and responds accordingly.
// params:
//   - shardID: The shard ID for this operation
//   - ch: The channel to receive the messages from
func handleShardOperation(shardID uint16, ch chan *nats.Msg) {
	for msg := range ch {
		// Extract headers
		headers, err := ExtractShardOperationHeaders(msg)
		if err != nil {
			RespondWithNatsError(msg, ErrorCodeBadRequest, err.Error())
			continue
		}

		// Route to appropriate handler based on operation type
		switch headers.OperationType {
		case PointWrite:
			handlePointWriteOperation(msg, shardID, headers.FileName, headers.BucketName, headers.Overwrite)
		case PointRead:
			handlePointReadOperation(msg, shardID, headers.FileName, headers.BucketName)
		case LineWrite:
			// For line operations, FileName header contains the partitionKey
			handleLineWriteOperation(msg, shardID, headers.FileName, headers.BucketName)
		case LineRead:
			handleLineReadOperation(msg, shardID, headers.FileName, headers.BucketName, headers.ResponseOn)
		default:
			RespondWithNatsError(msg, ErrorCodeBadRequest, fmt.Sprintf("unknown operation type: %d", headers.OperationType))
		}

	}
}

// handlePointWriteOperation handles write requests for shard operations.
// It writes the message data directly to blob storage without parsing.
// If overwrite is false and the file already exists, it returns an error.
// params:
//   - msg: The NATS message which contains pure byte[] data to be written to blob storage
//   - shardID: The shard ID for this operation
//   - fileName: The file path where the data should be stored. This is the full actual file path. i.e. paritionKey + fileName
//   - bucketName: The bucket name where the data should be stored
//   - overwrite: If false, returns an error if the file already exists
func handlePointWriteOperation(msg *nats.Msg, shardID uint16, fileName string, bucketName string, overwrite bool) {
	// todo: metrics for write latency and count
	// Create context with timeout for blob operation using config value
	ctx, cancel := context.WithTimeout(context.Background(), globalConfig.Blob.BlobOperationTimeout)
	defer cancel()

	// Check if file exists when overwrite is false
	if !overwrite {
		exists, err := globalBlobClient.FileExists(ctx, bucketName, fileName)
		if err != nil {
			RespondWithNatsError(msg, ErrorCodeInternalServerError, fmt.Sprintf("failed to check if file exists: %v", err))
			return
		}
		if exists {
			RespondWithNatsError(msg, ErrorCodeBadRequest, fmt.Sprintf("file already exists: %s", fileName))
			return
		}
	}

	// Write data directly to blob without parsing (as per API spec)
	_, err := globalBlobClient.WriteFile(ctx, bucketName, fileName, msg.Data)
	if err != nil {
		log.Error().Err(err).Str("fileName", fileName).Str("bucketName", bucketName).Uint16("shardID", shardID).Msg("Failed to write file to blob storage")
		RespondWithNatsError(msg, ErrorCodeInternalServerError, fmt.Sprintf("failed to write file: %v", err))
		return
	}

	// Respond with success
	RespondWithNatsSuccess(msg)
}

// handlePointReadOperation handles read requests for shard operations.
// It reads the file data directly from blob storage and returns it as byte[].
// The data is returned directly without parsing, as per API specification.
// params:
//   - msg: The NATS message to respond to
//   - shardID: The shard ID for this operation
//   - fileName: The file path to read from. This is the full actual file path. i.e. paritionKey + fileName
//   - bucketName: The bucket name where the file is stored
func handlePointReadOperation(msg *nats.Msg, shardID uint16, fileName string, bucketName string) {
	// todo: metrics for read latency and count
	// Create context with timeout for blob operation using config value
	ctx, cancel := context.WithTimeout(context.Background(), globalConfig.Blob.BlobOperationTimeout)
	defer cancel()

	// Read data directly from blob without parsing (as per API spec)
	data, err := globalBlobClient.ReadFile(ctx, bucketName, fileName, "")
	if err != nil {
		if blob.IsMinIOBlobNotFoundError(err) {
			RespondWithNatsError(msg, ErrorCodeNotFound, fmt.Sprintf("file not found: %s", fileName))
			return
		}
		log.Error().Err(err).Str("fileName", fileName).Str("bucketName", bucketName).Uint16("shardID", shardID).Msg("Failed to read file from blob storage")
		RespondWithNatsError(msg, ErrorCodeInternalServerError, fmt.Sprintf("failed to read file: %v", err))
		return
	}

	// Respond with raw byte[] data directly (as per API spec: shard owner never parses data)
	if err := respondToNats(msg, data); err != nil {
		log.Error().Err(err).Str("fileName", fileName).Str("bucketName", bucketName).Uint16("shardID", shardID).Msg("Failed to send NATS response in handleReadOperation")
	}
}

// handleLineWriteOperation handles write requests for line/collection operations.
// It generates a unique, chronologically sortable filename using ULID, writes the data to blob storage,
// and updates the partition manifest to track the new file.
// params:
//   - msg: The NATS message which contains pure byte[] data to be written to blob storage
//   - shardID: The shard ID for this operation
//   - partitionKey: The partition key to prefix the filename
//   - bucketName: The bucket name where the data should be stored
func handleLineWriteOperation(msg *nats.Msg, shardID uint16, partitionKey string, bucketName string) {
	id, err := GenerateULID()
	if err != nil {
		log.Error().Err(err).Uint16("shardID", shardID).Msg("Failed to generate ULID for filename")
		RespondWithNatsError(msg, ErrorCodeInternalServerError, fmt.Sprintf("failed to generate unique filename: %v", err))
		return
	}
	fileName := fmt.Sprintf("%s/%s", partitionKey, id)

	// Create context with timeout for blob operation using config value
	ctx, cancel := context.WithTimeout(context.Background(), globalConfig.Blob.BlobOperationTimeout)
	defer cancel()

	// Write data directly to blob without parsing (as per API spec)
	versionID, err := globalBlobClient.WriteFile(ctx, bucketName, fileName, msg.Data)
	if err != nil {
		log.Error().Err(err).Str("fileName", fileName).Str("bucketName", bucketName).Uint16("shardID", shardID).Msg("Failed to write file to blob storage")
		RespondWithNatsError(msg, ErrorCodeInternalServerError, fmt.Sprintf("failed to write file: %v", err))
		return
	}

	// Update manifest to track the new file
	if _, err := manifest.AppendFileToManifest(
		ctx,
		globalManifestCache,
		globalBlobClient,
		partitionKey,
		bucketName,
		fileName,
		versionID,
	); err != nil {
		log.Error().Err(err).Str("partitionKey", partitionKey).Str("fileName", fileName).Uint16("shardID", shardID).Msg("Failed to update manifest after file write")
		// Note: File was written successfully, but manifest update failed.
		// This is a partial failure scenario. We still return an error to indicate the operation didn't complete fully.
		RespondWithNatsError(msg, ErrorCodeInternalServerError, fmt.Sprintf("file written but failed to update manifest: %v", err))
		return
	}

	// Respond with success
	RespondWithNatsSuccess(msg)
}

// readResult represents a single file read result with its index for ordering.
type readResult struct {
	index int
	data  []byte
	err   error
}

// handleLineReadOperation reads all files under a line partition using rolling batch approach
// with bounded parallelism. Files are read concurrently up to MaxConcurrentReads limit,
// and results are published in manifest order to the responseOn NATS subject.
// The shard owner never inspects the payload bytes; they are returned verbatim as raw bytes.
// params:
//   - msg: The NATS message to respond to
//   - shardID: The shard ID for this operation
//   - partitionKey: The logical partition key under which files are stored
//   - bucketName: The bucket name where the partition resides
//   - responseOn: The NATS subject to publish file bytes to (in order)
func handleLineReadOperation(msg *nats.Msg, shardID uint16, partitionKey string, bucketName string, responseOn string) {
	ctx, cancel := context.WithTimeout(context.Background(), globalConfig.Blob.BlobOperationTimeout)
	defer cancel()

	// Load manifest to get file list
	manifestData, err := manifest.LoadManifest(ctx, globalManifestCache, globalBlobClient, partitionKey, bucketName)
	if err != nil {
		log.Error().
			Err(err).
			Str("partitionKey", partitionKey).
			Str("bucketName", bucketName).
			Uint16("shardID", shardID).
			Msg("Failed to load manifest for line read")
		RespondWithNatsError(msg, ErrorCodeInternalServerError, fmt.Sprintf("failed to load manifest: %v", err))
		return
	}

	files := manifestData.GetFilesSnapshot()
	if len(files) == 0 {
		// Empty partition - send 404
		RespondWithNatsError(msg, ErrorCodeNotFound, fmt.Sprintf("no files found under: %s", partitionKey))
		return
	}

	// Send success response to original request before starting processing
	// this signals client to start reading
	RespondWithNatsSuccess(msg)

	// Semaphore to limit concurrent reads
	semaphore := make(chan struct{}, globalConfig.Db.MaxConcurrentReads)
	// Result channel for completed reads
	resultCh := make(chan readResult, globalConfig.Db.MaxConcurrentReads)
	// Error channel to signal first error (bidirectional so publisher can receive)
	errChBidi := make(chan error, 1)

	// Start ordered publisher goroutine
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		orderedPublisher(ctx, resultCh, errChBidi, len(files), responseOn, shardID, partitionKey, bucketName)
	}()

	// Launch worker goroutines for each file
	for i, file := range files {
		// Acquire semaphore slot (blocks if at max concurrency)
		semaphore <- struct{}{}

		go func(index int, f manifest.File) {
			defer func() { <-semaphore }() // Release semaphore slot

			data, readErr := globalBlobClient.ReadFile(ctx, bucketName, f.Path, f.VersionId)
			if readErr != nil {
				// Send error result to publisher so it knows about the failure
				select {
				case resultCh <- readResult{index: index, data: nil, err: fmt.Errorf("failed to read file %s: %w", f.Path, readErr)}:
				case <-ctx.Done():
					return
				}
				return
			}

			// Send result to ordered publisher
			select {
			case resultCh <- readResult{index: index, data: data, err: nil}:
			case <-ctx.Done():
				return
			}
		}(i, file)
	}

	// Wait for all workers to complete by draining semaphore
	// Each worker releases a semaphore slot when done, so we need to wait for len(files) releases
	for i := 0; i < len(files); i++ {
		<-semaphore
	}

	// Close result channel to signal publisher that all reads are done
	close(resultCh)
	wg.Wait()

	// Check if there was an error
	select {
	case err := <-errChBidi:
		log.Error().
			Err(err).
			Str("partitionKey", partitionKey).
			Str("bucketName", bucketName).
			Uint16("shardID", shardID).
			Msg("Failed to read file in line read operation")
		return
	default:
		// No error, operation completed successfully
	}
}

// orderedPublisher receives read results and publishes them in order.
// It buffers out-of-order results and publishes sequentially as results become available.
func orderedPublisher(ctx context.Context, resultCh <-chan readResult, errCh chan error, totalFiles int, responseOn string, shardID uint16, partitionKey string, bucketName string) {
	// Buffer for out-of-order results
	buffer := make(map[int][]byte, globalConfig.Db.MaxConcurrentReads)
	nextIndex := 0

	for {
		select {
		case <-ctx.Done():
			return
		case result, ok := <-resultCh:
			if !ok {
				// Channel closed, all reads completed
				// Publish any remaining buffered results
				for nextIndex < totalFiles {
					if data, exists := buffer[nextIndex]; exists {
						if err := publishToNats(responseOn, data); err != nil {
							log.Error().
								Err(err).
								Str("partitionKey", partitionKey).
								Str("bucketName", bucketName).
								Str("responseOn", responseOn).
								Uint16("shardID", shardID).
								Int("fileIndex", nextIndex).
								Msg("Failed to publish file data to responseOn subject")
							select {
							case errCh <- fmt.Errorf("failed to publish file at index %d: %w", nextIndex, err):
							default:
							}
							return
						}
						delete(buffer, nextIndex)
						nextIndex++
					} else {
						// Missing file in sequence - this can happen if a file read failed
						// Skip it and continue with the next file
						log.Warn().
							Int("fileIndex", nextIndex).
							Msg("Skipping missing file in sequence during ordered publishing (likely due to read failure)")
						nextIndex++
					}
				}

				// Check if there was an error before publishing completion signal
				select {
				case err := <-errCh:
					// Error occurred - don't publish completion signal
					// Re-send error so main function can handle it
					select {
					case errCh <- err:
					default:
					}
					return
				default:
					// No error, publish completion signal
					if err := publishToNats(responseOn, []byte{}); err != nil {
						log.Error().
							Err(err).
							Str("partitionKey", partitionKey).
							Str("bucketName", bucketName).
							Str("responseOn", responseOn).
							Uint16("shardID", shardID).
							Msg("Failed to publish completion signal")
						// Log error but don't fail - files were already successfully published
					}
				}
				return
			}

			if result.err != nil {
				// File read failed - send error but continue processing other files
				// We'll let the main goroutine handle the error after all results are processed
				select {
				case errCh <- result.err:
				default:
					// Error already sent, continue processing other results
				}
				// Don't return - continue processing other results
				// The error will be checked by the main goroutine after all results are processed
				continue
			}

			// If this is the next expected index, publish immediately
			if result.index == nextIndex {
				if err := publishToNats(responseOn, result.data); err != nil {
					log.Error().
						Err(err).
						Str("partitionKey", partitionKey).
						Str("bucketName", bucketName).
						Str("responseOn", responseOn).
						Uint16("shardID", shardID).
						Int("fileIndex", result.index).
						Msg("Failed to publish file data to responseOn subject")
					select {
					case errCh <- fmt.Errorf("failed to publish file at index %d: %w", result.index, err):
					default:
					}
					return
				}
				nextIndex++

				// Publish any buffered results that are now in order
				for {
					if data, exists := buffer[nextIndex]; exists {
						if err := publishToNats(responseOn, data); err != nil {
							log.Error().
								Err(err).
								Str("partitionKey", partitionKey).
								Str("bucketName", bucketName).
								Str("responseOn", responseOn).
								Uint16("shardID", shardID).
								Int("fileIndex", nextIndex).
								Msg("Failed to publish file data to responseOn subject")
							select {
							case errCh <- fmt.Errorf("failed to publish file at index %d: %w", nextIndex, err):
							default:
							}
							return
						}
						delete(buffer, nextIndex)
						nextIndex++
					} else {
						break
					}
				}
			} else {
				// Out of order - buffer it
				buffer[result.index] = result.data
			}
		}
	}
}

// readBatchAndConcatenate reads a batch of files in parallel and concatenates their bytes.
// Files are read in parallel but bytes are concatenated in manifest order (first file first).
// params:
//   - ctx: Context that controls blob read lifetime
//   - bucketName: Target bucket name
//   - batch: Slice of manifest.File to read
//
// return:
//   - []byte: Concatenated bytes from all files in the batch (in order)
//   - error: Non-nil when any blob read fails
func readBatchAndConcatenate(ctx context.Context, bucketName string, batch []manifest.File) ([]byte, error) {
	if len(batch) == 0 {
		return []byte{}, nil
	}

	// Pre-allocate result array for parallel reads
	result := make([][]byte, len(batch))
	errCh := make(chan error, len(batch))
	var wg sync.WaitGroup

	// Launch parallel reads: each goroutine writes to a unique index in the pre-allocated array.
	// This is safe because: (1) each index is a separate memory location, (2) no two goroutines
	// write to the same index, and (3) wg.Wait() ensures all writes complete before returning.
	for idx, file := range batch {
		wg.Add(1)

		go func(index int, f manifest.File) {
			defer wg.Done()

			data, readErr := globalBlobClient.ReadFile(ctx, bucketName, f.Path, f.VersionId)
			if readErr != nil {
				errCh <- fmt.Errorf("failed to read file %s: %w", f.Path, readErr)
				return
			}

			result[index] = data
		}(idx, file)
	}

	wg.Wait()
	close(errCh)

	// Check for errors
	select {
	case err := <-errCh:
		if err != nil {
			return nil, err
		}
	default:
		// No errors
	}

	// Calculate total size for efficient allocation
	totalSize := 0
	for _, data := range result {
		totalSize += len(data)
	}

	// Concatenate bytes in order using bytes.Buffer for efficient memory usage
	var buf bytes.Buffer
	buf.Grow(totalSize) // Pre-allocate capacity
	for _, data := range result {
		buf.Write(data)
	}

	return buf.Bytes(), nil
}

// collectLinePartitionFiles loads the partition manifest and reads each referenced file in parallel.
// It preserves manifest order in the returned slice.
// params:
//   - ctx: Context that controls blob read lifetime
//   - partitionKey: The logical partition key
//   - bucketName: Target bucket name
//
// return:
//   - []LineReadFile: In-order collection of files stored under the partition
//   - error: Non-nil when manifest load or blob reads fail
func collectLinePartitionFiles(ctx context.Context, partitionKey string, bucketName string) ([]LineReadFile, error) {
	if partitionKey == "" {
		return nil, fmt.Errorf("partition key cannot be empty")
	}
	if bucketName == "" {
		return nil, fmt.Errorf("bucket name cannot be empty")
	}

	manifestData, err := manifest.LoadManifest(ctx, globalManifestCache, globalBlobClient, partitionKey, bucketName)
	if err != nil {
		return nil, err
	}

	files := manifestData.GetFilesSnapshot()
	if len(files) == 0 {
		return []LineReadFile{}, nil
	}

	result := make([]LineReadFile, len(files))
	errCh := make(chan error, len(files))
	var wg sync.WaitGroup

	// Launch parallel reads: each goroutine writes to a unique index in the pre-allocated array.
	// This is safe because: (1) each index is a separate memory location, (2) no two goroutines
	// write to the same index, and (3) wg.Wait() ensures all writes complete before returning.
	for idx, file := range files {
		wg.Add(1)

		go func(index int, f manifest.File) {
			defer wg.Done()

			data, readErr := globalBlobClient.ReadFile(ctx, bucketName, f.Path, f.VersionId)
			if readErr != nil {
				errCh <- fmt.Errorf("failed to read file %s: %w", f.Path, readErr)
				return
			}

			result[index] = LineReadFile{
				Path:      f.Path,
				VersionID: f.VersionId,
				Data:      data,
			}
		}(idx, file)
	}

	wg.Wait()
	close(errCh)

	if err := <-errCh; err != nil {
		return nil, err
	}

	return result, nil
}
