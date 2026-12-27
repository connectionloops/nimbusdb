package db

import (
	"NimbusDb/blob"
	"NimbusDb/metrics"
	"context"
	"errors"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

const (
	// PointWrite represents a write operation.
	// See devdocs/api.md (Operation Types) for details.
	PointWrite = 0
	// PointRead represents a read operation.
	// See devdocs/api.md (Operation Types) for details.
	PointRead = 1
	// LineWrite adds an object at the end of the line of a key.
	// See devdocs/api.md (Operation Types) for details.
	LineWrite = 2
	// LineRead reads the objects of the line of a key in order, a page at a time.
	// See devdocs/api.md (Operation Types) for details.
	LineRead = 3
)

// replyHeaderSize is the number of bytes the nimbusStatus header adds to a reply.
// NATS counts headers towards the maximum payload, so a read can return at most
// the maximum payload minus this size.
const replyHeaderSize = len("NATS/1.0\r\n" + StatusHeader + ": 200\r\n" + "\r\n")

// operationName returns the metrics label for an operation type.
func operationName(operationType int) string {
	switch operationType {
	case PointWrite:
		return metrics.OperationWrite
	case PointRead:
		return metrics.OperationRead
	case LineWrite:
		return metrics.OperationLineWrite
	case LineRead:
		return metrics.OperationLineRead
	default:
		return metrics.OperationUnknown
	}
}

// handleShardOperation is the NATS callback of every shard subscription.
// It validates the request, checks that the object belongs to this shard, and
// hands the request to the worker that owns the object, without ever blocking: nats.go
// delivers the messages of one subscription one after the other, so a blocked callback
// would stall the whole shard. Requests that need no storage access
// (invalid ones) are answered right here.
// When the queue of the worker is full the request is refused as busy at once, so that
// overload is visible to clients instead of turning into growing latency.
// params:
//   - shardID: The shard of the subscription that delivered the message
//   - msg: The request
func (s *Server) handleShardOperation(shardID uint64, msg *nats.Msg) {
	req := request{msg: msg, received: s.now()}

	// Extract headers
	headers, err := ExtractShardOperationHeaders(msg)
	req.headers = headers
	req.operation = operationName(headers.OperationType)
	if err != nil {
		s.reply(req, failure(ErrorCodeBadRequest, err.Error()))
		return
	}

	// Requests for one object are only ordered when they all arrive on the same shard.
	// A client that calculates the shard differently would break that order unnoticed,
	// so its request is refused.
	if ShardOf(headers.PartitionKey, s.shardCount) != shardID {
		s.reply(req, failure(ErrorCodeBadRequest, errWrongShard.Error()))
		return
	}

	// The same object always goes to the same worker. That is what keeps two requests
	// for one object from overlapping and keeps them in arrival order. The worker is not
	// the shard: its hash is another one, and internal to this server.
	queue := s.queues[workerIndex(headers.PartitionKey, len(s.queues))]
	// Counted before the send, because the worker may take the request at once.
	s.metrics.Queued.Inc()
	select {
	case queue <- req:
	default:
		s.metrics.Queued.Dec()
		s.reply(req, failure(ErrorCodeUnavailable, "server is busy, retry later"))
	}
}

// workerIndex picks the worker for a key with its FNV-1a hash. It is not the hash of the
// shard, so that the keys of every single shard spread over all workers.
//
// params:
//   - key: The normalised partition key
//   - workerCount: The number of workers, at least 1
//
// return:
//   - int: An index in [0, workerCount)
func workerIndex(key string, workerCount int) int {
	const (
		offset = 2166136261
		prime  = 16777619
	)
	hash := uint32(offset)
	for i := 0; i < len(key); i++ {
		hash = (hash ^ uint32(key[i])) * prime
	}
	return int(int64(hash) % int64(workerCount))
}

// handle carries out a validated request and returns the response for it.
// It is where storage outcomes become responses. Invalid requests, requests for a full
// queue, late requests and panics are answered by its callers.
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request
//
// return:
//   - response: What to send back
func (s *Server) handle(ctx context.Context, req request) response {
	// Route to appropriate handler based on operation type
	switch req.headers.OperationType {
	case PointWrite:
		return s.pointWrite(ctx, req)
	case LineWrite:
		return s.lineWrite(ctx, req)
	case LineRead:
		return s.lineRead(ctx, req)
	default:
		return s.pointRead(ctx, req)
	}
}

// classifyStorageError translates the outcome of a storage call for metrics and for the client.
// This is the only place that decides which status code a storage error becomes.
// The description never contains the error itself: storage errors carry host names,
// URLs and request IDs that are of no use to a client.
//
// params:
//   - err: The error returned by the store, or nil
//
// return:
//   - result: The metrics label, one of the metrics.Result constants
//   - status: The status code for the reply
//   - description: The text for the client, empty on success
func classifyStorageError(err error) (result string, status int, description string) {
	switch {
	case err == nil:
		return metrics.ResultOK, SuccessCode, ""
	case errors.Is(err, blob.ErrNotFound):
		return metrics.ResultNotFound, ErrorCodeNotFound, "object does not exist"
	case errors.Is(err, blob.ErrAlreadyExists):
		return metrics.ResultAlreadyExists, ErrorCodeConflict, "object already exists"
	case errors.Is(err, blob.ErrTooLarge):
		return metrics.ResultTooLarge, ErrorCodeTooLarge, "object is too large for one reply"
	case errors.Is(err, blob.ErrAccessDenied):
		return metrics.ResultAccessDenied, ErrorCodeInternalServerError, storeProblem
	case isStoreProblem(err):
		return metrics.ResultError, ErrorCodeInternalServerError, storeProblem
	case errors.Is(err, blob.ErrInvalidName):
		return metrics.ResultInvalidName, ErrorCodeBadRequest, "invalid 'partitionKey' header: the object store does not accept this key"
	case errors.Is(err, blob.ErrUnavailable):
		return metrics.ResultUnavailable, ErrorCodeUnavailable, "storage is unavailable or timed out, retry later"
	default:
		return metrics.ResultError, ErrorCodeInternalServerError, "internal error"
	}
}

// storeProblem is the text for the client when the object store does not let this server
// use its bucket. The client can do nothing about it, and the log has the cause.
const storeProblem = "the server has a problem with its object store, the cause is in the server log"

// isStoreProblem reports whether a storage error means that the object store does not let
// this server use its bucket at all: the bucket is missing, the access is denied or the
// credentials are refused. No client has caused that and none can change it.
func isStoreProblem(err error) bool {
	return errors.Is(err, blob.ErrBucketNotFound) || errors.Is(err, blob.ErrAccessDenied) ||
		errors.Is(err, blob.ErrCredentialsRefused)
}

// logStorageFailure writes the full storage error to the log, where the details that are
// kept from the client can be found. Outcomes a client can cause at will (invalid name,
// not found, already exists, too large) are logged at debug level so they cannot flood
// the log. Everything else is an error somebody has to look at.
func logStorageFailure(req request, status int, err error, message string) {
	level := zerolog.DebugLevel
	if status >= ErrorCodeInternalServerError {
		level = zerolog.ErrorLevel
	}
	log.WithLevel(level).Err(err).
		Str("subject", req.msg.Subject).
		Str("partitionKey", req.headers.PartitionKey).
		Int("status", status).
		Msg(message)
}
