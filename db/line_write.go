package db

import (
	"NimbusDb/blob"
	"NimbusDb/cache"
	"NimbusDb/metrics"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
)

// lineHeaderReserve is how many bytes of a NATS message are kept free for the headers
// of a line read reply. An object of a line can have the maximum payload minus this.
// It is more than the headers need today, so that there is room for another one.
const lineHeaderReserve = 256

// maxLineObjectSize returns the size of the largest object a line can hold, so that
// every object that was written can also be sent in a reply.
func (s *Server) maxLineObjectSize() int64 {
	return s.nc.MaxPayload() - lineHeaderReserve
}

// lineWrite handles a line write: it adds the message data as the next object at the
// end of the line of the key and answers with the position it got.
//
// The object is created under the number after the last known one, and the object
// store refuses to create a file that exists. That makes the positions unique even
// with several writers, and it corrects a server whose knowledge is behind: it is
// told that the file exists and goes on to the next number.
//
// The request to create the file is sent exactly once. If it gets no definite answer,
// the client is told that the outcome is unknown and nothing is assumed: the last
// known position stays as it was. Should the file have been created after all, the
// next write runs into it and passes it. A client that sends its object again after
// such an answer may so store it twice: delivery is at least once.
//
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request; its message body is the object
//
// return:
//   - response: Success with the position, or the failure
func (s *Server) lineWrite(ctx context.Context, req request) response {
	bucketName, key, data := req.headers.BucketName, req.headers.PartitionKey, req.msg.Data
	if int64(len(data)) > s.maxLineObjectSize() {
		return failure(ErrorCodeTooLarge, "object is too large for a line: it could not be sent back in one reply")
	}

	state, err := s.lineEnd(ctx, bucketName, key)
	if err != nil {
		return s.lineFailure(req, err, "Failed to find the end of the line")
	}

	// The attempt id marks the file as created by this request and by nothing else.
	attempt := rand.Text()
	cacheKey := cache.Key{Bucket: bucketName, Name: key}
	for taken := 0; ; {
		position := state.last + 1
		created, err := s.createLineObject(ctx, bucketName, key, position, data, attempt)
		if err != nil {
			return s.lineWriteFailure(req, err)
		}
		if created {
			state.last = position
			s.lines.Set(cacheKey, state)
			s.metrics.ObservePayload(metrics.OperationLineWrite, len(data))
			return response{
				status:   SuccessCode,
				body:     jsonBody(LineWriteResponse{Status: SuccessCode, Position: position}),
				position: position,
			}
		}

		// The position belongs to somebody else's object. That much is known for sure,
		// whatever becomes of this request.
		state.last = position
		taken++
		if taken >= 2 {
			// Two in a row: this server is far behind. Walking to the end one file at
			// a time could take longer than the request has.
			state.last, err = s.searchEnd(ctx, bucketName, key, position)
			if err != nil {
				return s.lineFailure(req, err, "Failed to find the end of the line")
			}
		}
		s.lines.Set(cacheKey, state)
	}
}

// createLineObject tries to create the object of one position.
//
// When the object store says that the file exists, it can still be the file of this
// very request: something between here and the object store may have sent the request
// twice, and the second one then failed on the file of the first. The attempt id
// stored with the file tells whose it is.
//
// return:
//   - bool: True if the file at the position is now the object of this request,
//     false if the position is taken by another object
//   - error: A typed error of package blob if neither is known for sure
func (s *Server) createLineObject(ctx context.Context, bucketName, key string, position int64, data []byte, attempt string) (bool, error) {
	started := s.now()
	err := s.store.Create(ctx, bucketName, lineObject(key, position), data, attempt)
	s.observeStorage(metrics.StorageCreate, started, err)
	if !errors.Is(err, blob.ErrAlreadyExists) {
		return err == nil, err
	}

	owner, err := s.headLineObject(ctx, bucketName, key, position)
	if err != nil {
		// Whose file it is stays unknown. "Not found" is no better: the file was there a
		// moment ago. The cause is only text here, so that it is not taken for the outcome.
		return false, fmt.Errorf("%w: cannot tell whose file it is: %s", blob.ErrUnavailable, err.Error())
	}
	return owner == attempt, nil
}

// lineWriteFailure builds the response for a line write whose file was not created
// for sure. A missing bucket, a denied access and a key the object store refuses are
// definite answers: nothing was written. After everything else the object may or may
// not be in the line, now or later, and the client is told so.
func (s *Server) lineWriteFailure(req request, err error) response {
	_, status, description := classifyStorageError(err)
	switch status {
	case ErrorCodeNotFound, ErrorCodeForbidden, ErrorCodeBadRequest:
	default:
		status = ErrorCodeUnavailable
		description = "storage gave no definite answer: the object may or may not have been added to the line"
	}
	logStorageFailure(req, status, err, "Failed to write an object of a line")
	return failure(status, description)
}

// lineFailure builds the response for a line operation that failed while it only
// looked at the line, before it wrote or sent anything.
//
// params:
//   - req: The request
//   - err: errForeignManifest or an error of the store
//   - message: The log message
//
// return:
//   - response: The failure for the client
func (s *Server) lineFailure(req request, err error, message string) response {
	if errors.Is(err, errForeignManifest) {
		logStorageFailure(req, ErrorCodeInternalServerError, err,
			"Refused a line whose manifest.json was not written by NimbusDb in a format this version knows; the file is left untouched")
		return failure(ErrorCodeInternalServerError, "the manifest of this line has a format this server does not know")
	}
	_, status, description := classifyStorageError(err)
	logStorageFailure(req, status, err, message)
	return failure(status, description)
}
