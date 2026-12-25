package db

import (
	"NimbusDb/blob"
	"NimbusDb/configurations"
	"NimbusDb/db/manifest"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/ristretto/v2"
	"github.com/nats-io/nats.go"
	"github.com/oklog/ulid/v2"
)

const (
	// ErrorCodeBadRequest represents a client error (400)
	ErrorCodeBadRequest = 400
	// ErrorCodeInternalServerError represents a server error (500)
	ErrorCodeInternalServerError = 500
	// ErrorCodeNotFound represents a not found error (404)
	ErrorCodeNotFound = 404

	SuccessCode = 200
)

var (
	// globalConfig holds the configuration for system handlers.
	// It is set once during initialization and never modified.
	globalConfig *configurations.Config

	// globalNATSConn holds the NATS connection for system handlers.
	// It is set once during initialization and never modified.
	globalNATSConn *nats.Conn

	// globalBlobClient holds the blob client for system handlers.
	// It is set once during initialization and never modified.
	globalBlobClient *blob.Client

	// globalManifestCache holds the manifest cache for system handlers.
	globalManifestCache *ristretto.Cache[string, *manifest.Manifest]

	// globalULIDEntropy holds the ULID entropy source for generating unique IDs.
	// It is created once during initialization and is thread-safe for concurrent use.
	globalULIDEntropy io.Reader

	// initOnce ensures InitializeGlobals can only be called once.
	initOnce sync.Once
)

var (
	// globalState holds the runtime state of this node.
	// Uses atomic.Value for lock-free reads and thread-safe writes.
	globalState atomic.Value // *configurations.State
)

// ShardOperationHeaders contains the extracted headers from a shard operation request.
type ShardOperationHeaders struct {
	OperationType int
	FileName      string
	BucketName    string
	Overwrite     bool
	ResponseOn    string
}

type DbResponse struct {
	Error  string `json:"error"`
	Status int    `json:"status"`
}

// InitializeGlobals sets the global configuration, NATS connection, and blob client for use by handlers.
// This should be called once during application startup before starting handlers.
// Subsequent calls to this function will be ignored (idempotent).
//
// params:
//   - cfg: The application configuration containing NATS and shard settings
//   - nc: The NATS connection to use for subscriptions
//   - blobClient: The blob client to use for storage operations
func InitializeGlobals(cfg *configurations.Config, nc *nats.Conn, blobClient *blob.Client) {
	initOnce.Do(func() {
		globalConfig = cfg
		globalNATSConn = nc
		globalBlobClient = blobClient
		globalManifestCache = manifest.NewManifestCache(cfg)
		// Initialize ULID entropy source once for the entire application
		// MonotonicReader ensures uniqueness even when generating IDs at the same timestamp
		globalULIDEntropy = ulid.DefaultEntropy()
	})
}

// InitializeSingleModeState initializes the global state for single mode.
// It creates a state with all shard IDs from 0 to ShardCount-1.
// This function is thread-safe.
func InitializeSingleModeState() {
	shardIds := []uint16{}
	for shardID := uint16(0); shardID < globalConfig.ShardCount; shardID++ {
		shardIds = append(shardIds, shardID)
	}
	SetGlobalState(configurations.NewState(shardIds))
}

// GetGlobalState returns the current global state.
// This function is thread-safe for concurrent reads (lock-free).
// Multiple goroutines can call this simultaneously without blocking.
// The returned State object is effectively immutable (shardIDs field is unexported).
// This is optimized for read-heavy workloads with zero allocations.
//
// return:
//   - *configurations.State: The current global state, or nil if not initialized
func GetGlobalState() *configurations.State {
	val := globalState.Load()
	if val == nil {
		return nil
	}
	return val.(*configurations.State)
}

// SetGlobalState sets the global state to the provided state.
// This function is thread-safe for concurrent writes.
//
// params:
//   - state: The new state to set
func SetGlobalState(state *configurations.State) {
	globalState.Store(state)
}

// RespondWithNatsError responds with a NATS native error using headers.
// This provides a standardized, reusable error response format across all handlers.
// Uses NATS native error headers as per NATS best practices.
// Retryability can be determined by the error code: 4xx errors are typically not retriable,
// while 5xx errors may be retriable depending on the specific error.
// params:
//   - msg: The NATS message to respond to
//   - errorCode: The error code (e.g., "400" for bad request, "500" for server error)
//   - errorDescription: The error description/message
//
// return:
//   - nil
func RespondWithNatsError(msg *nats.Msg, status int, description string) {
	resp := DbResponse{
		Error:  description,
		Status: status,
	}
	b, _ := json.Marshal(resp)
	respondToNats(msg, b)
}

// RespondWithNatsSuccess responds with a NATS success response using headers.
// This provides a standardized, reusable success response format across all handlers.
// params:
//   - msg: The NATS message to respond to
//
// return:
//   - nil
func RespondWithNatsSuccess(msg *nats.Msg) {
	resp := DbResponse{
		Error:  "",
		Status: SuccessCode,
	}
	b, _ := json.Marshal(resp)
	respondToNats(msg, b)

}

// respondToNats is the indirection used to send responses back to callers.
// This is used to send actual data back, rather than the DbResponse struct.
// params:
//   - msg: The NATS message to respond to
//   - data: The data to send back to the caller
//
// return:
//   - error: An error if the data could not be sent
//
// Tests override this to capture responses without requiring a live NATS connection.
var respondToNats = func(msg *nats.Msg, data []byte) error {
	if msg == nil {
		return fmt.Errorf("nil NATS message")
	}
	return msg.Respond(data)
}

// publishToNats is the indirection used to publish messages to NATS subjects.
// Tests override this to capture published messages without requiring a live NATS connection.
var publishToNats = func(subject string, data []byte) error {
	if globalNATSConn == nil {
		return fmt.Errorf("NATS connection not initialized")
	}
	return globalNATSConn.Publish(subject, data)
}

// extractShardOperationHeaders extracts and validates required headers from a NATS message.
// It extracts operation type, fileName, and bucketName from the message headers.
// Optimized for performance by using direct map access and explicit base parsing.
// params:
//   - msg: The NATS message containing the operation request
//
// return:
//   - *ShardOperationHeaders: The extracted headers
//   - error: An error if any required header is missing or invalid
func ExtractShardOperationHeaders(msg *nats.Msg) (*ShardOperationHeaders, error) {
	h := msg.Header

	// --- type ---
	opStr := h.Get("type")
	if opStr == "" {
		return nil, errors.New("missing 'type' header")
	}
	op, err := strconv.Atoi(opStr)
	if err != nil {
		return nil, fmt.Errorf("invalid 'type' header: %s", opStr)
	}

	// --- fileName ---
	fn := h.Get("fileName")
	if fn == "" {
		return nil, errors.New("missing 'fileName' header")
	}

	// --- bucketName ---
	bn := h.Get("bucketName")
	if bn == "" {
		return nil, errors.New("missing 'bucketName' header")
	}

	// --- overwrite (default true) ---
	owStr := h.Get("overwrite")
	ow := true // backward-compatible default
	if owStr != "" {
		ow, err = strconv.ParseBool(owStr)
		if err != nil {
			return nil, fmt.Errorf("invalid 'overwrite' header: %s", owStr)
		}
	}

	// --- responseOn (required for LineRead operations) ---
	responseOn := h.Get("responseOn")
	if op == 3 { // LineRead = 3
		if responseOn == "" {
			return nil, errors.New("missing 'responseOn' header (required for line read operations)")
		}
	}

	// return the struct pointer (single heap alloc)
	return &ShardOperationHeaders{
		OperationType: op,
		FileName:      fn,
		BucketName:    bn,
		Overwrite:     ow,
		ResponseOn:    responseOn,
	}, nil
}

// GenerateULID generates a new ULID (Universally Unique Lexicographically Sortable Identifier).
// ULIDs are unique across distributed systems and are chronologically sortable.
// This function uses the global entropy source initialized in InitializeGlobals.
//
// return:
//   - string: The ULID as a string (26 characters, base32 encoded)
//   - error: An error if the ULID could not be generated
func GenerateULID() (string, error) {
	if globalULIDEntropy == nil {
		return "", errors.New("ULID entropy not initialized, call InitializeGlobals first")
	}
	id, err := ulid.New(ulid.Timestamp(time.Now()), globalULIDEntropy)
	if err != nil {
		return "", fmt.Errorf("failed to generate ULID: %w", err)
	}
	return id.String(), nil
}
