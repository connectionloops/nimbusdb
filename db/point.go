package db

import (
	"NimbusDb/blob"
	"NimbusDb/cache"
	"NimbusDb/metrics"
	"context"
	"errors"
	"math/rand/v2"
	"time"
)

const (
	// pointWriteTries is how often a plain point write is sent at most.
	pointWriteTries = 3
	// defaultWriteRetryPause is the longest pause between two tries of a point write.
	// It gives a short trouble on the way to the object store time to pass.
	defaultWriteRetryPause = 50 * time.Millisecond
)

// The point cache keeps whole point objects in memory, so that reading an object again
// costs no request to the object store. It must never return anything but what the
// object store holds, and it gets there with three rules instead of versions or expiry:
//
//  1. Only the worker of a key touches the entry of that key. Reads and writes of one
//     key therefore see the cache in the same order as the object store does.
//  2. A write removes the entry before it sends anything, and does not put the new
//     value in. Whatever happens to the write, the old value is gone, and the next
//     read asks the object store what is really there.
//  3. A write that ends without a definite answer may still reach the object store at
//     any later time, even after newer writes. From then on nothing read for that key
//     can be trusted to stay true, so the key is never cached again by this process.
//     This is also why no write is ever repeated without this code knowing: the
//     storage client sends every write once, and the repetition of plain writes
//     happens here, after the key has been marked.
//  4. The marks of rule 3 are gone when the process ends, but a write it has sent may
//     arrive after the next process has started. So a server puts nothing into the
//     cache until db.pointCacheDelay has passed since its start. Until then every read
//     asks the object store.
//
// What remains: a write that is under way for longer than db.pointCacheDelay and
// outlives the process that sent it can still be hidden by the cache of the next
// process. That is a known limit; a longer delay makes it smaller.
//
// All this holds for one process. A second process that serves the same keys has its
// own cache and would not see the writes of the first.

// pointWrite handles a point write: it writes the message data to the object store
// without parsing it. If overwrite is false the object store itself refuses to replace
// an existing object, so the check is atomic even when several processes write it.
//
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request; its message body is the object
//
// return:
//   - response: Success, or the failure reported by storage
func (s *Server) pointWrite(ctx context.Context, req request) response {
	bucketName, key, data := req.headers.BucketName, req.headers.FileName, req.msg.Data

	// Rule 2: the entry goes before the write is sent
	s.points.Delete(cache.Key{Bucket: bucketName, Name: key})
	// Rule 3. This is a deferred call so that a panic counts as "no definite answer" too.
	definite := false
	defer func() {
		if !definite {
			s.neverCacheAgain(bucketName, key)
		}
	}()

	var err error
	if req.headers.Overwrite {
		err = s.writeWithRetries(ctx, bucketName, key, data)
	} else {
		// A create-only write is sent once. A second try could not tell the object of
		// the first from one that was there before.
		started := s.now()
		err = s.store.WriteIfAbsent(ctx, bucketName, pointObject(key), data)
		s.observeStorage(metrics.StorageWriteIfAbsent, started, err)
	}
	definite = isDefinite(err)

	_, status, description := classifyStorageError(err)
	if err != nil {
		logStorageFailure(req, status, err, "Failed to write file to blob storage")
		return failure(status, description)
	}

	s.metrics.ObservePayload(metrics.OperationWrite, len(data))
	return response{status: SuccessCode, body: s.okBody}
}

// writeWithRetries writes a point object and tries again when the object store gave
// no definite answer, so that a short trouble does not reach the client.
// Before every further try the key is marked as never to be cached again: the try
// that got no answer may still arrive, at any time, also after this write and after
// newer ones have succeeded.
//
// params:
//   - ctx: Carries the deadline of the request, which also ends the pauses
//
// return:
//   - error: The answer to the last try, nil if one try succeeded
func (s *Server) writeWithRetries(ctx context.Context, bucketName, key string, data []byte) error {
	var err error
	for try := 1; ; try++ {
		started := s.now()
		err = s.store.Write(ctx, bucketName, pointObject(key), data)
		s.observeStorage(metrics.StorageWrite, started, err)
		if !isWorthAnotherTry(err) {
			return err
		}
		s.neverCacheAgain(bucketName, key)
		if try == pointWriteTries || !pause(ctx, s.writeRetryPause) {
			return err
		}
	}
}

// isWorthAnotherTry reports whether a point write may succeed when it is sent again.
// A definite answer stays the same, and so does the refusal of a name.
func isWorthAnotherTry(err error) bool {
	return !isDefinite(err) && !errors.Is(err, blob.ErrInvalidName)
}

// pause waits for a random time between half of longest and longest. Random, so that
// writers that failed together do not all come back together.
//
// return:
//   - bool: False if the context ended, before or during the pause
func pause(ctx context.Context, longest time.Duration) bool {
	half := longest / 2
	// The random part only spreads the load; nobody gains anything by guessing it.
	timer := time.NewTimer(half + rand.N(half+1)) //nolint:gosec // not a secret
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err() == nil
}

// neverCacheAgain marks a key whose content in the object store can change at any
// time without this server noticing. The mark is never taken back.
func (s *Server) neverCacheAgain(bucketName, key string) {
	if s.uncacheable.mark(bucketName, key) {
		s.metrics.UncacheableKeys.Inc()
	}
}

// isDefinite reports whether the outcome of a write tells for sure what the object
// store did with it: it stored the object, or it refused it and stored nothing.
// Everything else, such as a timeout, a lost connection or a server error, leaves
// open whether the write was carried out or still will be.
func isDefinite(err error) bool {
	return err == nil ||
		errors.Is(err, blob.ErrAccessDenied) || errors.Is(err, blob.ErrNotFound) ||
		errors.Is(err, blob.ErrAlreadyExists) || errors.Is(err, blob.ErrTooLarge)
}

// cachedPoint answers a point read from the cache if it can. It is tried before
// anything is prepared for a storage request, so that a hit costs no allocation.
//
// params:
//   - req: The request, a point read
//
// return:
//   - response: The object, or 413 if it no longer fits into a reply
//   - bool: False if the object is not cached; the response is then empty
func (s *Server) cachedPoint(req request) (response, bool) {
	data, cached := s.points.Get(cache.Key{Bucket: req.headers.BucketName, Name: req.headers.FileName})
	if !cached {
		return response{}, false
	}
	// The object was small enough when it was cached, but the limit may be lower now
	if int64(len(data)) > s.maxPointSize() {
		_, status, description := classifyStorageError(blob.ErrTooLarge)
		return failure(status, description), true
	}
	s.metrics.ObservePayload(metrics.OperationRead, len(data))
	return response{status: SuccessCode, body: data}, true
}

// maxPointSize returns the size of the largest point object that fits into a reply.
// It is asked for on every read because it can change when the client reconnects
// to a NATS server with another configuration.
func (s *Server) maxPointSize() int64 {
	return s.nc.MaxPayload() - int64(replyHeaderSize)
}

// pointRead handles a point read that the cache could not answer: it returns the
// object as it is in the object store and puts it into the cache. An object that
// does not fit into one NATS reply is refused before it is downloaded.
//
// params:
//   - ctx: Carries the deadline of the request
//   - req: The request
//
// return:
//   - response: The object data, or the failure reported by storage
func (s *Server) pointRead(ctx context.Context, req request) response {
	bucketName, key := req.headers.BucketName, req.headers.FileName

	started := s.now()
	data, err := s.store.Read(ctx, bucketName, pointObject(key), s.maxPointSize())

	result, status, description := classifyStorageError(err)
	s.metrics.ObserveStorage(metrics.StorageRead, result, s.now().Sub(started))
	if err != nil {
		// Failures are never cached: the next read asks again
		logStorageFailure(req, status, err, "Failed to read file from blob storage")
		return failure(status, description)
	}

	// The cache and the reply share these bytes. Nobody changes them: the store made
	// them for this call, and NATS only copies them to the connection.
	if !s.uncacheable.has(bucketName, key) && !s.now().Before(s.fillPointsFrom) {
		s.points.Set(cache.Key{Bucket: bucketName, Name: key}, data)
	}
	s.metrics.ObservePayload(metrics.OperationRead, len(data))
	return response{status: SuccessCode, body: data}
}
