package db

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"NimbusDb/blob"
	"NimbusDb/configurations"
	"NimbusDb/db/manifest"

	"github.com/nats-io/nats.go"
	"github.com/oklog/ulid/v2"
)

// testConfig returns a minimal config suitable for unit tests.
func testConfig() *configurations.Config {
	return &configurations.Config{
		Blob: configurations.BlobConfig{
			BlobOperationTimeout: 5 * time.Second,
		},
		Db: configurations.DbConfig{
			ManifestCacheMaxMemoryMb: 10,
			MaxConcurrentReads:       4,
		},
	}
}

// mockNATSConn captures published messages for testing.
type mockNATSConn struct {
	publishedMessages map[string][][]byte
	mu                sync.RWMutex
}

func newMockNATSConn() *mockNATSConn {
	return &mockNATSConn{
		publishedMessages: make(map[string][][]byte),
	}
}

func (m *mockNATSConn) GetPublishedMessages(subject string) [][]byte {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.publishedMessages[subject]
}

// setupLineReadTestEnv initializes globals required by line read tests.
func setupLineReadTestEnv(t *testing.T, responseOn string) (*blob.Client, *manifest.Manifest, string, string, *mockNATSConn) {
	t.Helper()

	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	mockNATS := newMockNATSConn()
	globalBlobClient = client
	globalConfig = cfg
	globalManifestCache = manifest.NewManifestCache(cfg)
	globalNATSConn = nil // Not needed for tests since we mock publishToNats

	// Override publishToNats to capture messages
	originalPublisher := publishToNats
	t.Cleanup(func() {
		publishToNats = originalPublisher
		globalBlobClient = nil
		globalConfig = nil
		globalManifestCache = nil
		globalNATSConn = nil
	})

	publishToNats = func(subject string, data []byte) error {
		mockNATS.mu.Lock()
		mockNATS.publishedMessages[subject] = append(mockNATS.publishedMessages[subject], data)
		mockNATS.mu.Unlock()
		return nil
	}

	return client, &manifest.Manifest{}, bucketName, "/audits/users/123", mockNATS
}

func writeManifest(t *testing.T, client *blob.Client, bucketName, partitionKey string, files []manifest.File) {
	t.Helper()

	m := &manifest.Manifest{
		Files: files,
	}
	m.WriteVersion.Store(int64(len(files)))
	m.FlushVersion.Store(int64(len(files)))

	data, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("failed to marshal manifest: %v", err)
	}

	ctx := context.Background()
	_, err = client.WriteFile(ctx, bucketName, fmt.Sprintf("%s/%s", partitionKey, manifest.ManifestFileName), data)
	if err != nil {
		t.Fatalf("failed to write manifest: %v", err)
	}
}

func TestHandleLineReadOperationSuccess(t *testing.T) {
	responseOn := "test.response.subject"
	client, _, bucketName, partitionKey, mockNATS := setupLineReadTestEnv(t, responseOn)

	ctx := context.Background()
	fileOnePath := fmt.Sprintf("%s/entry-1", partitionKey)
	fileTwoPath := fmt.Sprintf("%s/entry-2", partitionKey)

	versionOne, err := client.WriteFile(ctx, bucketName, fileOnePath, []byte("alpha"))
	if err != nil {
		t.Fatalf("failed to write fileOne: %v", err)
	}
	versionTwo, err := client.WriteFile(ctx, bucketName, fileTwoPath, []byte("beta"))
	if err != nil {
		t.Fatalf("failed to write fileTwo: %v", err)
	}

	writeManifest(t, client, bucketName, partitionKey, []manifest.File{
		{Path: fileOnePath, VersionId: versionOne},
		{Path: fileTwoPath, VersionId: versionTwo},
	})

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineReadOperation(&nats.Msg{}, 7, partitionKey, bucketName, responseOn)

	// Should receive success response
	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Should have published 2 files separately + completion signal
	published := mockNATS.GetPublishedMessages(responseOn)
	if len(published) != 3 {
		t.Fatalf("expected 3 published messages (2 files + 1 completion), got %d", len(published))
	}

	// Verify file 1: "alpha"
	if string(published[0]) != "alpha" {
		t.Fatalf("expected file 1 bytes %q, got %q", "alpha", string(published[0]))
	}

	// Verify file 2: "beta"
	if string(published[1]) != "beta" {
		t.Fatalf("expected file 2 bytes %q, got %q", "beta", string(published[1]))
	}

	// Verify completion signal (empty message)
	if len(published[2]) != 0 {
		t.Fatalf("expected empty completion signal, got %q", string(published[2]))
	}
}

func TestHandleLineReadOperationReturnsError(t *testing.T) {
	responseOn := "test.response.subject"
	client, _, bucketName, partitionKey, _ := setupLineReadTestEnv(t, responseOn)

	// manifest references a file that does not exist.
	writeManifest(t, client, bucketName, partitionKey, []manifest.File{
		{Path: fmt.Sprintf("%s/missing-entry", partitionKey), VersionId: "version-1"},
	})

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineReadOperation(&nats.Msg{}, 2, partitionKey, bucketName, responseOn)

	// Should receive error response before batch processing starts
	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var errorResp DbResponse
	if err := json.Unmarshal(captured[0], &errorResp); err != nil {
		t.Fatalf("failed to unmarshal error response: %v", err)
	}

	if errorResp.Status != ErrorCodeInternalServerError {
		t.Fatalf("expected status %d, got %d", ErrorCodeInternalServerError, errorResp.Status)
	}

	if errorResp.Error == "" {
		t.Fatalf("expected error message to be populated")
	}
}

// setupTestEnv initializes globals required for shard operation tests.
func setupTestEnv(t *testing.T) (*blob.Client, string) {
	t.Helper()

	cfg := testConfig()
	mockClient := blob.NewMockMinioClient()
	bucketName := "test-bucket"
	mockClient.CreateBucketForTesting(bucketName)

	client := blob.NewClientWithInterface(mockClient, cfg)
	globalBlobClient = client
	globalConfig = cfg
	globalManifestCache = manifest.NewManifestCache(cfg)
	globalULIDEntropy = ulid.DefaultEntropy()

	t.Cleanup(func() {
		globalBlobClient = nil
		globalConfig = nil
		globalManifestCache = nil
		globalULIDEntropy = nil
	})

	return client, bucketName
}

// createNatsMsgWithHeaders creates a NATS message with the specified headers.
func createNatsMsgWithHeaders(opType int, fileName, bucketName string, overwrite *bool, data []byte) *nats.Msg {
	return createNatsMsgWithHeadersAndResponseOn(opType, fileName, bucketName, overwrite, "", data)
}

// createNatsMsgWithHeadersAndResponseOn creates a NATS message with the specified headers including responseOn.
func createNatsMsgWithHeadersAndResponseOn(opType int, fileName, bucketName string, overwrite *bool, responseOn string, data []byte) *nats.Msg {
	msg := &nats.Msg{
		Header: make(nats.Header),
		Data:   data,
	}
	msg.Header.Set("type", fmt.Sprintf("%d", opType))
	msg.Header.Set("fileName", fileName)
	msg.Header.Set("bucketName", bucketName)
	if overwrite != nil {
		msg.Header.Set("overwrite", fmt.Sprintf("%t", *overwrite))
	}
	if responseOn != "" {
		msg.Header.Set("responseOn", responseOn)
	}
	return msg
}

// TestHandlePointWriteOperationSuccess tests successful point write with overwrite=true.
func TestHandlePointWriteOperationSuccess(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	fileName := "/test/file.txt"
	testData := []byte("test data")
	msg := createNatsMsgWithHeaders(PointWrite, fileName, bucketName, boolPtr(true), testData)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handlePointWriteOperation(msg, 0, fileName, bucketName, true)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Verify file was written
	ctx := context.Background()
	readData, err := client.ReadFile(ctx, bucketName, fileName, "")
	if err != nil {
		t.Fatalf("failed to read file: %v", err)
	}

	if string(readData) != string(testData) {
		t.Fatalf("expected data %s, got %s", string(testData), string(readData))
	}
}

// TestHandlePointWriteOperationNoOverwrite tests write when file doesn't exist and overwrite=false.
func TestHandlePointWriteOperationNoOverwrite(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	fileName := "/test/newfile.txt"
	testData := []byte("test data")
	msg := createNatsMsgWithHeaders(PointWrite, fileName, bucketName, boolPtr(false), testData)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handlePointWriteOperation(msg, 0, fileName, bucketName, false)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Verify file was written
	ctx := context.Background()
	readData, err := client.ReadFile(ctx, bucketName, fileName, "")
	if err != nil {
		t.Fatalf("failed to read file: %v", err)
	}

	if string(readData) != string(testData) {
		t.Fatalf("expected data %s, got %s", string(testData), string(readData))
	}
}

// TestHandlePointWriteOperationFileExists tests error when file exists and overwrite=false.
func TestHandlePointWriteOperationFileExists(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	fileName := "/test/existing.txt"
	testData := []byte("original data")
	ctx := context.Background()

	// Write file first
	_, err := client.WriteFile(ctx, bucketName, fileName, testData)
	if err != nil {
		t.Fatalf("failed to write initial file: %v", err)
	}

	// Try to write again with overwrite=false
	newData := []byte("new data")
	msg := createNatsMsgWithHeaders(PointWrite, fileName, bucketName, boolPtr(false), newData)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handlePointWriteOperation(msg, 0, fileName, bucketName, false)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != ErrorCodeBadRequest {
		t.Fatalf("expected status %d, got %d", ErrorCodeBadRequest, response.Status)
	}

	if response.Error == "" {
		t.Fatalf("expected error message to be populated")
	}
}

// TestHandlePointWriteOperationBlobError tests error handling when blob write fails.
func TestHandlePointWriteOperationBlobError(t *testing.T) {
	setupTestEnv(t)

	// Use non-existent bucket to cause error
	bucketName := "nonexistent-bucket"
	fileName := "/test/file.txt"
	testData := []byte("test data")
	msg := createNatsMsgWithHeaders(PointWrite, fileName, bucketName, boolPtr(true), testData)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handlePointWriteOperation(msg, 0, fileName, bucketName, true)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != ErrorCodeInternalServerError {
		t.Fatalf("expected status %d, got %d", ErrorCodeInternalServerError, response.Status)
	}
}

// TestHandlePointReadOperationSuccess tests successful point read.
func TestHandlePointReadOperationSuccess(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	fileName := "/test/file.txt"
	testData := []byte("test read data")
	ctx := context.Background()

	// Write file first
	_, err := client.WriteFile(ctx, bucketName, fileName, testData)
	if err != nil {
		t.Fatalf("failed to write file: %v", err)
	}

	msg := createNatsMsgWithHeaders(PointRead, fileName, bucketName, nil, nil)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handlePointReadOperation(msg, 0, fileName, bucketName)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	if string(captured[0]) != string(testData) {
		t.Fatalf("expected data %s, got %s", string(testData), string(captured[0]))
	}
}

// TestHandlePointReadOperationFileNotFound tests error when file doesn't exist.
func TestHandlePointReadOperationFileNotFound(t *testing.T) {
	_, bucketName := setupTestEnv(t)

	fileName := "/test/nonexistent.txt"
	msg := createNatsMsgWithHeaders(PointRead, fileName, bucketName, nil, nil)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handlePointReadOperation(msg, 0, fileName, bucketName)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != ErrorCodeInternalServerError {
		t.Fatalf("expected status %d, got %d", ErrorCodeInternalServerError, response.Status)
	}
}

// TestHandleLineWriteOperationSuccess tests successful line write with manifest update.
func TestHandleLineWriteOperationSuccess(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	partitionKey := "/audits/users/123"
	testData := []byte("line write data")
	msg := createNatsMsgWithHeaders(LineWrite, partitionKey, bucketName, nil, testData)

	// Create empty manifest first so LoadManifest can find it (or it will create empty one)
	writeManifest(t, client, bucketName, partitionKey, []manifest.File{})

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineWriteOperation(msg, 0, partitionKey, bucketName)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Verify manifest was updated in cache (Ristretto is eventually consistent, so we check cache directly)
	// Give it a moment for cache to update
	time.Sleep(10 * time.Millisecond)
	manifestData, found := globalManifestCache.Get(partitionKey)
	if !found {
		t.Fatal("expected manifest to be in cache")
	}

	if len(manifestData.GetFilesSnapshot()) != 1 {
		t.Fatalf("expected 1 file in manifest, got %d", len(manifestData.GetFilesSnapshot()))
	}
}

// TestHandleLineWriteOperationULIDGenerationError tests error when ULID generation fails.
func TestHandleLineWriteOperationULIDGenerationError(t *testing.T) {
	_, bucketName := setupTestEnv(t)

	partitionKey := "/audits/users/123"
	testData := []byte("line write data")
	msg := createNatsMsgWithHeaders(LineWrite, partitionKey, bucketName, nil, testData)

	// Set ULID entropy to nil to cause error
	originalEntropy := globalULIDEntropy
	globalULIDEntropy = nil
	t.Cleanup(func() {
		globalULIDEntropy = originalEntropy
	})

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineWriteOperation(msg, 0, partitionKey, bucketName)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != ErrorCodeInternalServerError {
		t.Fatalf("expected status %d, got %d", ErrorCodeInternalServerError, response.Status)
	}
}

// TestHandleLineWriteOperationBlobWriteError tests error when blob write fails.
func TestHandleLineWriteOperationBlobWriteError(t *testing.T) {
	setupTestEnv(t)

	// Use non-existent bucket to cause error
	bucketName := "nonexistent-bucket"
	partitionKey := "/audits/users/123"
	testData := []byte("line write data")
	msg := createNatsMsgWithHeaders(LineWrite, partitionKey, bucketName, nil, testData)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineWriteOperation(msg, 0, partitionKey, bucketName)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != ErrorCodeInternalServerError {
		t.Fatalf("expected status %d, got %d", ErrorCodeInternalServerError, response.Status)
	}
}

// TestHandleShardOperationPointWrite tests routing to point write handler.
func TestHandleShardOperationPointWrite(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	fileName := "/test/file.txt"
	testData := []byte("test data")
	msg := createNatsMsgWithHeaders(PointWrite, fileName, bucketName, boolPtr(true), testData)

	ch := make(chan *nats.Msg, 1)
	ch <- msg
	close(ch)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleShardOperation(0, ch)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Verify file was written
	ctx := context.Background()
	readData, err := client.ReadFile(ctx, bucketName, fileName, "")
	if err != nil {
		t.Fatalf("failed to read file: %v", err)
	}

	if string(readData) != string(testData) {
		t.Fatalf("expected data %s, got %s", string(testData), string(readData))
	}
}

// TestHandleShardOperationPointRead tests routing to point read handler.
func TestHandleShardOperationPointRead(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	fileName := "/test/file.txt"
	testData := []byte("test read data")
	ctx := context.Background()

	// Write file first
	_, err := client.WriteFile(ctx, bucketName, fileName, testData)
	if err != nil {
		t.Fatalf("failed to write file: %v", err)
	}

	msg := createNatsMsgWithHeaders(PointRead, fileName, bucketName, nil, nil)

	ch := make(chan *nats.Msg, 1)
	ch <- msg
	close(ch)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleShardOperation(0, ch)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	if string(captured[0]) != string(testData) {
		t.Fatalf("expected data %s, got %s", string(testData), string(captured[0]))
	}
}

// TestHandleShardOperationLineWrite tests routing to line write handler.
func TestHandleShardOperationLineWrite(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	partitionKey := "/audits/users/123"
	testData := []byte("line write data")
	msg := createNatsMsgWithHeaders(LineWrite, partitionKey, bucketName, nil, testData)

	// Create empty manifest first so LoadManifest can find it
	writeManifest(t, client, bucketName, partitionKey, []manifest.File{})

	ch := make(chan *nats.Msg, 1)
	ch <- msg
	close(ch)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleShardOperation(0, ch)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}
}

// TestHandleShardOperationLineRead tests routing to line read handler.
func TestHandleShardOperationLineRead(t *testing.T) {
	responseOn := "test.response.subject"
	client, bucketName := setupTestEnv(t)

	// Setup mock NATS publisher for line read
	mockNATS := newMockNATSConn()
	originalPublisher := publishToNats
	t.Cleanup(func() {
		publishToNats = originalPublisher
	})

	publishToNats = func(subject string, data []byte) error {
		mockNATS.mu.Lock()
		mockNATS.publishedMessages[subject] = append(mockNATS.publishedMessages[subject], data)
		mockNATS.mu.Unlock()
		return nil
	}

	partitionKey := "/audits/users/123"
	ctx := context.Background()
	fileOnePath := fmt.Sprintf("%s/entry-1", partitionKey)
	fileTwoPath := fmt.Sprintf("%s/entry-2", partitionKey)

	versionOne, err := client.WriteFile(ctx, bucketName, fileOnePath, []byte("alpha"))
	if err != nil {
		t.Fatalf("failed to write fileOne: %v", err)
	}
	versionTwo, err := client.WriteFile(ctx, bucketName, fileTwoPath, []byte("beta"))
	if err != nil {
		t.Fatalf("failed to write fileTwo: %v", err)
	}

	writeManifest(t, client, bucketName, partitionKey, []manifest.File{
		{Path: fileOnePath, VersionId: versionOne},
		{Path: fileTwoPath, VersionId: versionTwo},
	})

	msg := createNatsMsgWithHeadersAndResponseOn(LineRead, partitionKey, bucketName, nil, responseOn, nil)

	ch := make(chan *nats.Msg, 1)
	ch <- msg
	close(ch)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleShardOperation(0, ch)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Verify files were published to responseOn subject
	published := mockNATS.GetPublishedMessages(responseOn)
	if len(published) != 3 {
		t.Fatalf("expected 3 published messages (2 files + 1 completion), got %d", len(published))
	}
}

// TestHandleShardOperationInvalidHeaders tests error when headers are invalid.
func TestHandleShardOperationInvalidHeaders(t *testing.T) {
	setupTestEnv(t)

	msg := &nats.Msg{
		Header: make(nats.Header),
		Data:   []byte("test"),
	}
	// Missing required headers

	ch := make(chan *nats.Msg, 1)
	ch <- msg
	close(ch)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleShardOperation(0, ch)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != ErrorCodeBadRequest {
		t.Fatalf("expected status %d, got %d", ErrorCodeBadRequest, response.Status)
	}
}

// TestHandleShardOperationUnknownOperationType tests error for unknown operation type.
func TestHandleShardOperationUnknownOperationType(t *testing.T) {
	setupTestEnv(t)

	msg := createNatsMsgWithHeaders(99, "/test/file.txt", "test-bucket", nil, []byte("test"))
	// Set invalid operation type
	msg.Header.Set("type", "99")

	ch := make(chan *nats.Msg, 1)
	ch <- msg
	close(ch)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleShardOperation(0, ch)

	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != ErrorCodeBadRequest {
		t.Fatalf("expected status %d, got %d", ErrorCodeBadRequest, response.Status)
	}
}

// TestCollectLinePartitionFilesSuccess tests successfully collecting files in order.
func TestCollectLinePartitionFilesSuccess(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	partitionKey := "/audits/users/123"
	ctx := context.Background()
	fileOnePath := fmt.Sprintf("%s/entry-1", partitionKey)
	fileTwoPath := fmt.Sprintf("%s/entry-2", partitionKey)

	versionOne, err := client.WriteFile(ctx, bucketName, fileOnePath, []byte("alpha"))
	if err != nil {
		t.Fatalf("failed to write fileOne: %v", err)
	}
	versionTwo, err := client.WriteFile(ctx, bucketName, fileTwoPath, []byte("beta"))
	if err != nil {
		t.Fatalf("failed to write fileTwo: %v", err)
	}

	writeManifest(t, client, bucketName, partitionKey, []manifest.File{
		{Path: fileOnePath, VersionId: versionOne},
		{Path: fileTwoPath, VersionId: versionTwo},
	})

	files, err := collectLinePartitionFiles(ctx, partitionKey, bucketName)
	if err != nil {
		t.Fatalf("failed to collect files: %v", err)
	}

	if len(files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(files))
	}

	if string(files[0].Data) != "alpha" || string(files[1].Data) != "beta" {
		t.Fatalf("unexpected file payloads")
	}
}

// TestCollectLinePartitionFilesEmptyPartition tests returning empty slice for empty partition.
func TestCollectLinePartitionFilesEmptyPartition(t *testing.T) {
	_, bucketName := setupTestEnv(t)

	partitionKey := "/audits/users/123"
	ctx := context.Background()

	// Create empty manifest
	writeManifest(t, globalBlobClient, bucketName, partitionKey, []manifest.File{})

	files, err := collectLinePartitionFiles(ctx, partitionKey, bucketName)
	if err != nil {
		t.Fatalf("failed to collect files: %v", err)
	}

	if len(files) != 0 {
		t.Fatalf("expected 0 files, got %d", len(files))
	}
}

// TestCollectLinePartitionFilesEmptyPartitionKey tests error for empty partition key.
func TestCollectLinePartitionFilesEmptyPartitionKey(t *testing.T) {
	_, bucketName := setupTestEnv(t)

	ctx := context.Background()

	_, err := collectLinePartitionFiles(ctx, "", bucketName)
	if err == nil {
		t.Fatalf("expected error for empty partition key")
	}
}

// TestCollectLinePartitionFilesEmptyBucketName tests error for empty bucket name.
func TestCollectLinePartitionFilesEmptyBucketName(t *testing.T) {
	setupTestEnv(t)

	ctx := context.Background()

	_, err := collectLinePartitionFiles(ctx, "/test/partition", "")
	if err == nil {
		t.Fatalf("expected error for empty bucket name")
	}
}

// TestCollectLinePartitionFilesManifestLoadError tests error when manifest load fails.
func TestCollectLinePartitionFilesManifestLoadError(t *testing.T) {
	setupTestEnv(t)

	partitionKey := "/audits/users/123"
	ctx := context.Background()

	// Use non-existent bucket to cause error
	bucketName := "nonexistent-bucket"

	_, err := collectLinePartitionFiles(ctx, partitionKey, bucketName)
	if err == nil {
		t.Fatalf("expected error when manifest load fails")
	}
}

// TestCollectLinePartitionFilesBlobReadError tests error when blob read fails.
func TestCollectLinePartitionFilesBlobReadError(t *testing.T) {
	client, bucketName := setupTestEnv(t)

	partitionKey := "/audits/users/123"
	ctx := context.Background()

	// Write manifest with reference to non-existent file
	writeManifest(t, client, bucketName, partitionKey, []manifest.File{
		{Path: fmt.Sprintf("%s/missing-file", partitionKey), VersionId: "version-1"},
	})

	_, err := collectLinePartitionFiles(ctx, partitionKey, bucketName)
	if err == nil {
		t.Fatalf("expected error when blob read fails")
	}
}

// boolPtr returns a pointer to the given bool value.
func boolPtr(b bool) *bool {
	return &b
}

// TestHandleLineReadOperationBatched tests concurrent processing with multiple files.
func TestHandleLineReadOperationBatched(t *testing.T) {
	responseOn := "test.response.subject"
	client, _, bucketName, partitionKey, mockNATS := setupLineReadTestEnv(t, responseOn)

	// Set max concurrent reads to 2 for this test
	globalConfig.Db.MaxConcurrentReads = 2

	ctx := context.Background()
	// Create 5 files to test concurrent reads
	files := []struct {
		path string
		data []byte
	}{
		{fmt.Sprintf("%s/file-1", partitionKey), []byte("one")},
		{fmt.Sprintf("%s/file-2", partitionKey), []byte("two")},
		{fmt.Sprintf("%s/file-3", partitionKey), []byte("three")},
		{fmt.Sprintf("%s/file-4", partitionKey), []byte("four")},
		{fmt.Sprintf("%s/file-5", partitionKey), []byte("five")},
	}

	manifestFiles := make([]manifest.File, len(files))
	for i, f := range files {
		version, err := client.WriteFile(ctx, bucketName, f.path, f.data)
		if err != nil {
			t.Fatalf("failed to write file %d: %v", i, err)
		}
		manifestFiles[i] = manifest.File{Path: f.path, VersionId: version}
	}

	writeManifest(t, client, bucketName, partitionKey, manifestFiles)

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineReadOperation(&nats.Msg{}, 7, partitionKey, bucketName, responseOn)

	// Should receive success response
	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Should have published 5 files separately + completion signal
	published := mockNATS.GetPublishedMessages(responseOn)
	if len(published) != 6 {
		t.Fatalf("expected 6 published messages (5 files + 1 completion), got %d", len(published))
	}

	// Verify file contents in order
	expectedFiles := []string{"one", "two", "three", "four", "five"}
	for i, expected := range expectedFiles {
		if string(published[i]) != expected {
			t.Fatalf("file %d: expected %q, got %q", i+1, expected, string(published[i]))
		}
	}

	// Verify completion signal (empty message)
	if len(published[5]) != 0 {
		t.Fatalf("expected empty completion signal, got %q", string(published[5]))
	}
}

// TestHandleLineReadOperationEmptyPartition tests empty partition handling.
func TestHandleLineReadOperationEmptyPartition(t *testing.T) {
	responseOn := "test.response.subject"
	client, _, bucketName, partitionKey, mockNATS := setupLineReadTestEnv(t, responseOn)

	// Create empty manifest
	writeManifest(t, client, bucketName, partitionKey, []manifest.File{})

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineReadOperation(&nats.Msg{}, 7, partitionKey, bucketName, responseOn)

	// Should receive success response
	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Should not publish any batches for empty partition (no completion signal either)
	published := mockNATS.GetPublishedMessages(responseOn)
	if len(published) != 0 {
		t.Fatalf("expected 0 published messages for empty partition, got %d", len(published))
	}
}

// TestHandleLineReadOperationBatchFailure tests that operation fails if any batch fails.
func TestHandleLineReadOperationBatchFailure(t *testing.T) {
	responseOn := "test.response.subject"
	client, _, bucketName, partitionKey, mockNATS := setupLineReadTestEnv(t, responseOn)

	ctx := context.Background()
	fileOnePath := fmt.Sprintf("%s/entry-1", partitionKey)
	fileTwoPath := fmt.Sprintf("%s/entry-2", partitionKey)
	fileThreePath := fmt.Sprintf("%s/missing-entry", partitionKey) // This will fail

	versionOne, err := client.WriteFile(ctx, bucketName, fileOnePath, []byte("alpha"))
	if err != nil {
		t.Fatalf("failed to write fileOne: %v", err)
	}
	versionTwo, err := client.WriteFile(ctx, bucketName, fileTwoPath, []byte("beta"))
	if err != nil {
		t.Fatalf("failed to write fileTwo: %v", err)
	}

	// Manifest references a file that doesn't exist - this will cause batch read to fail
	writeManifest(t, client, bucketName, partitionKey, []manifest.File{
		{Path: fileOnePath, VersionId: versionOne},
		{Path: fileTwoPath, VersionId: versionTwo},
		{Path: fileThreePath, VersionId: "version-3"}, // Missing file
	})

	originalResponder := respondToNats
	t.Cleanup(func() {
		respondToNats = originalResponder
	})

	var captured [][]byte
	respondToNats = func(_ *nats.Msg, data []byte) error {
		captured = append(captured, data)
		return nil
	}

	handleLineReadOperation(&nats.Msg{}, 7, partitionKey, bucketName, responseOn)

	// Should receive success response (sent before batch processing)
	if len(captured) != 1 {
		t.Fatalf("expected 1 response, got %d", len(captured))
	}

	var response DbResponse
	if err := json.Unmarshal(captured[0], &response); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}

	if response.Status != SuccessCode {
		t.Fatalf("expected status %d, got %d", SuccessCode, response.Status)
	}

	// Should have published files that succeeded before the error, but no completion signal
	// Note: With concurrent reads, files 1 and 2 might be published before file 3 fails
	published := mockNATS.GetPublishedMessages(responseOn)
	// Operation fails when reading missing file, so no completion signal should be published
	// Files that succeeded before the error may or may not be published depending on timing
	// The key is that no completion signal is published when operation fails
	if len(published) > 0 {
		// If any files were published, verify no completion signal
		lastMsg := published[len(published)-1]
		if len(lastMsg) == 0 {
			t.Fatalf("expected no completion signal when operation fails, but got empty message")
		}
	}
}

// TestExtractShardOperationHeadersMissingResponseOn tests that responseOn is required for LineRead.
func TestExtractShardOperationHeadersMissingResponseOn(t *testing.T) {
	msg := &nats.Msg{
		Header: make(nats.Header),
	}
	msg.Header.Set("type", fmt.Sprintf("%d", LineRead))
	msg.Header.Set("fileName", "/test/partition")
	msg.Header.Set("bucketName", "test-bucket")
	// responseOn header is missing

	_, err := ExtractShardOperationHeaders(msg)
	if err == nil {
		t.Fatalf("expected error for missing responseOn header")
	}

	if err.Error() != "missing 'responseOn' header (required for line read operations)" {
		t.Fatalf("unexpected error message: %v", err)
	}
}

// TestExtractShardOperationHeadersResponseOnOptionalForOtherOps tests that responseOn is optional for non-LineRead operations.
func TestExtractShardOperationHeadersResponseOnOptionalForOtherOps(t *testing.T) {
	msg := &nats.Msg{
		Header: make(nats.Header),
	}
	msg.Header.Set("type", fmt.Sprintf("%d", PointRead))
	msg.Header.Set("fileName", "/test/file.txt")
	msg.Header.Set("bucketName", "test-bucket")
	// responseOn header is missing but should be OK for PointRead

	headers, err := ExtractShardOperationHeaders(msg)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if headers.OperationType != PointRead {
		t.Fatalf("expected operation type %d, got %d", PointRead, headers.OperationType)
	}

	if headers.ResponseOn != "" {
		t.Fatalf("expected empty responseOn, got %s", headers.ResponseOn)
	}
}
