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
	// CollectionWrite represents a write of several objects as one collection. Not implemented yet.
	// See devdocs/api.md (Operation Types) for details.
	CollectionWrite = 2
	// CollectionRead represents a read of several objects as one collection. Not implemented yet.
	// See devdocs/api.md (Operation Types) for details.
	CollectionRead = 3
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
	case CollectionWrite:
		return metrics.OperationCollectionWrite
	case CollectionRead:
		return metrics.OperationCollectionRead
	default:
		return metrics.OperationUnknown
	}
}

// handleShardOperation is the NATS callback of every shard subscription.
// It validates the request, checks that the object belongs to this shard, and
// hands the request to the worker that owns the object, without ever blocking: nats.go
// delivers the messages of one subscription one after the other, so a blocked callback
// would stall the whole shard. Requests that need no storage access
// (invalid, not implemented) are answered right here.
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
	if headers.OperationType == CollectionWrite || headers.OperationType == CollectionRead {
		s.reply(req, failure(ErrorCodeNotImplemented, "collection operations are not implemented"))
		return
	}

	// Requests for one object are only ordered when they all arrive on the same shard.
	// A client that calculates the shard differently would break that order unnoticed,
	// so its request is refused.
	if ShardOf(headers.FileName, s.shardCount) != shardID {
		s.reply(req, failure(ErrorCodeBadRequest, errWrongShard.Error()))
		return
	}

	// The same object always goes to the same worker. That is what keeps two requests
	// for one object from overlapping and keeps them in arrival order. The worker is not
	// the shard: it also depends on the bucket, and its hash is internal to this server.
	queue := s.queues[workerIndex(headers.BucketName, headers.FileName, len(s.queues))]
	// Counted before the send, because the worker may take the request at once.
	s.metrics.Queued.Inc()
	select {
	case queue <- req:
	default:
		s.metrics.Queued.Dec()
		s.reply(req, failure(ErrorCodeUnavailable, "server is busy, retry later"))
	}
}

// workerIndex picks the worker for an object with the FNV-1a hash of bucket and file name.
// The zero byte between the two keeps ("ab","c") and ("a","bc") apart; it cannot occur in
// either name.
//
// params:
//   - bucketName: The validated bucket name
//   - fileName: The normalised file name
//   - workerCount: The number of workers, at least 1
//
// return:
//   - int: An index in [0, workerCount)
func workerIndex(bucketName, fileName string, workerCount int) int {
	const (
		offset = 2166136261
		prime  = 16777619
	)
	hash := uint32(offset)
	for i := 0; i < len(bucketName); i++ {
		hash = (hash ^ uint32(bucketName[i])) * prime
	}
	hash *= prime // the zero separator: x ^ 0 == x
	for i := 0; i < len(fileName); i++ {
		hash = (hash ^ uint32(fileName[i])) * prime
	}
	return int(int64(hash) % int64(workerCount))
}

// handle carries out a validated request and returns the response for it.
// It is where storage outcomes become responses. Invalid requests, requests for a full
// queue, late requests and panics are answered by its callers.
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request, a point write or a point read
//
// return:
//   - response: What to send back
func (s *Server) handle(ctx context.Context, req request) response {
	// Route to appropriate handler based on operation type
	if req.headers.OperationType == PointWrite {
		return s.handleWriteOperation(ctx, req)
	}
	return s.handleReadOperation(ctx, req)
}

// handleWriteOperation handles write requests for shard operations.
// It writes the message data directly to blob storage without parsing.
// If overwrite is false the object store itself refuses to replace an existing file, so
// the check is atomic even when several processes write the same file.
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request; its message body is the pure byte[] data to be written to blob storage
//
// return:
//   - response: Success, or the failure reported by storage
func (s *Server) handleWriteOperation(ctx context.Context, req request) response {
	bucketName, fileName, data := req.headers.BucketName, pointObject(req.headers.FileName), req.msg.Data

	// Write data directly to blob without parsing (as per API spec)
	var err error
	operation := metrics.StorageWrite
	started := s.now()
	if req.headers.Overwrite {
		err = s.store.Write(ctx, bucketName, fileName, data)
	} else {
		operation = metrics.StorageWriteIfAbsent
		err = s.store.WriteIfAbsent(ctx, bucketName, fileName, data)
	}

	result, status, description := classifyStorageError(err)
	s.metrics.ObserveStorage(operation, result, s.now().Sub(started))
	if err != nil {
		logStorageFailure(req, status, err, "Failed to write file to blob storage")
		return failure(status, description)
	}

	// Respond with success
	s.metrics.ObservePayload(metrics.OperationWrite, len(data))
	return response{status: SuccessCode, body: s.okBody}
}

// handleReadOperation handles read requests for shard operations.
// It reads the file data directly from blob storage and returns it as byte[].
// The data is returned directly without parsing, as per API specification.
// An object that does not fit into one NATS reply is refused before it is downloaded.
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request
//
// return:
//   - response: The object data, or the failure reported by storage
func (s *Server) handleReadOperation(ctx context.Context, req request) response {
	// The limit is asked for on every read because it can change when the client
	// reconnects to a server with another configuration.
	maxSize := s.nc.MaxPayload() - int64(replyHeaderSize)

	// Read data directly from blob without parsing (as per API spec)
	started := s.now()
	data, err := s.store.Read(ctx, req.headers.BucketName, pointObject(req.headers.FileName), maxSize)

	result, status, description := classifyStorageError(err)
	s.metrics.ObserveStorage(metrics.StorageRead, result, s.now().Sub(started))
	if err != nil {
		logStorageFailure(req, status, err, "Failed to read file from blob storage")
		return failure(status, description)
	}

	// Respond with raw byte[] data directly (as per API spec: shard owner never parses data)
	s.metrics.ObservePayload(metrics.OperationRead, len(data))
	return response{status: SuccessCode, body: data}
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
		return metrics.ResultNotFound, ErrorCodeNotFound, "object or bucket does not exist"
	case errors.Is(err, blob.ErrAlreadyExists):
		return metrics.ResultAlreadyExists, ErrorCodeConflict, "object already exists"
	case errors.Is(err, blob.ErrTooLarge):
		return metrics.ResultTooLarge, ErrorCodeTooLarge, "object is too large for one reply"
	case errors.Is(err, blob.ErrAccessDenied):
		return metrics.ResultAccessDenied, ErrorCodeForbidden, "access to this bucket or object is denied"
	case errors.Is(err, blob.ErrInvalidName):
		return metrics.ResultInvalidName, ErrorCodeBadRequest, "invalid 'fileName' header: the object store does not accept this name"
	case errors.Is(err, blob.ErrUnavailable):
		return metrics.ResultUnavailable, ErrorCodeUnavailable, "storage is unavailable or timed out, retry later"
	default:
		return metrics.ResultError, ErrorCodeInternalServerError, "internal error"
	}
}

// logStorageFailure writes the full storage error to the log, where the details that are
// kept from the client can be found. Outcomes a client can cause at will (invalid name,
// not found, already exists, too large) are logged at debug level so they cannot flood
// the log. A denied access is a warning: a client can cause it at will too, but it
// can also mean that the policy of the storage key is wrong.
func logStorageFailure(req request, status int, err error, message string) {
	level := zerolog.DebugLevel
	switch {
	case status >= ErrorCodeInternalServerError:
		level = zerolog.ErrorLevel
	case status == ErrorCodeForbidden:
		level = zerolog.WarnLevel
	}
	log.WithLevel(level).Err(err).
		Str("subject", req.msg.Subject).
		Str("bucketName", req.headers.BucketName).
		Str("fileName", req.headers.FileName).
		Int("status", status).
		Msg(message)
}
