package db

import (
	"NimbusDb/blob"
	"NimbusDb/cache"
	"NimbusDb/metrics"
	"context"
	"errors"
	"time"
)

// A line is the sequence of objects of one key: the files 1, 2, 3 and so on under the
// key, see layout.go. A file is written once and never changed, and there are no
// gaps: file n+1 is only ever created when file n exists. The end of the line is
// therefore the one position where a file exists and the next one does not.
//
// The files are the truth. Everything a server remembers about a line, in memory or
// in the manifest, is only a hint that saves requests. A hint can be too low, because
// another writer added files or because a write whose answer was lost did arrive after
// all. It is never used without being checked against the files: a number that is too
// low is found out by the next write, which is refused because its file exists.

// lineState is what this server knows about the line of one key. It lives in the
// manifest cache, and only the worker of the key reads and writes it there.
type lineState struct {
	// last is the highest position that is known to exist, 0 if none is.
	last int64
	// manifest says what is known about the manifest file of the line.
	manifest manifestKnowledge
	// etag is the etag of the manifest file, set when manifest is manifestKnown.
	etag string
}

// sizeOfLineState is what a lineState counts in the manifest cache.
func sizeOfLineState(state lineState) int {
	return 8 + 1 + 16 + len(state.etag)
}

// lineEnd returns what is known about the line of a key: from memory, or else by
// looking at the object store. The caller is the worker of the key, so the state it
// gets is still true when it uses it, as far as this server is concerned.
//
// params:
//   - ctx: Carries the deadline of the request
//   - bucketName: The bucket of the line
//   - key: The normalised partition key
//
// return:
//   - lineState: The state, with the position of the last object
//   - error: A typed error of package blob, or errForeignManifest
func (s *Server) lineEnd(ctx context.Context, bucketName, key string) (lineState, error) {
	cacheKey := cache.Key{Bucket: bucketName, Name: key}
	if state, known := s.lines.Get(cacheKey); known {
		return state, nil
	}
	state, err := s.coldStart(ctx, bucketName, key)
	if err != nil {
		return lineState{}, err
	}
	s.lines.Set(cacheKey, state)
	return state, nil
}

// coldStart finds the end of a line this server knows nothing about.
// The manifest says where the end was at some time in the past. If the file it
// names really exists, the search starts there instead of at the beginning; if not,
// the manifest is wrong and is not believed at all.
func (s *Server) coldStart(ctx context.Context, bucketName, key string) (lineState, error) {
	state, err := s.readManifest(ctx, bucketName, key)
	if err != nil {
		return lineState{}, err
	}
	if state.last > 0 {
		exists, err := s.lineObjectExists(ctx, bucketName, key, state.last)
		if err != nil {
			return lineState{}, err
		}
		if !exists {
			state.last = 0
		}
	}
	state.last, err = s.searchEnd(ctx, bucketName, key, state.last)
	return state, err
}

// searchEnd finds the last object of a line with as few requests as possible.
// It asks for the files at the distances 1, 2, 4, 8 and so on from the start until
// one does not exist, and then halves the range between the last file it saw and that
// one. Because a line has no gaps, every file below an existing one exists too.
// A line of n objects behind the start costs about 2*log2(n) requests.
//
// params:
//   - ctx: Carries the deadline of the request
//   - bucketName: The bucket of the line
//   - key: The normalised partition key
//   - start: A position that is known to exist, or 0
//
// return:
//   - int64: The position of the last object, start if nothing follows it
//   - error: A typed error of package blob
func (s *Server) searchEnd(ctx context.Context, bucketName, key string, start int64) (int64, error) {
	s.metrics.LineEndSearches.Inc()
	// found exists (or is the start), missing does not, and the end is in between
	found, missing := start, int64(0)
	for distance := int64(1); missing == 0; distance *= 2 {
		exists, err := s.lineObjectExists(ctx, bucketName, key, start+distance)
		if err != nil {
			return 0, err
		}
		if exists {
			found = start + distance
		} else {
			missing = start + distance
		}
	}
	for missing-found > 1 {
		middle := found + (missing-found)/2
		exists, err := s.lineObjectExists(ctx, bucketName, key, middle)
		if err != nil {
			return 0, err
		}
		if exists {
			found = middle
		} else {
			missing = middle
		}
	}
	return found, nil
}

// lineObjectExists asks the object store whether a position of a line has an object.
//
// return:
//   - bool: Whether the object exists. A missing bucket counts as "no".
//   - error: A typed error of package blob for every other answer than yes and no
func (s *Server) lineObjectExists(ctx context.Context, bucketName, key string, position int64) (bool, error) {
	_, err := s.headLineObject(ctx, bucketName, key, position)
	if errors.Is(err, blob.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// headLineObject asks the object store for the attempt id of a line object.
//
// return:
//   - string: The attempt id the object was created with
//   - error: A typed error of package blob, blob.ErrNotFound if there is no such object
func (s *Server) headLineObject(ctx context.Context, bucketName, key string, position int64) (string, error) {
	started := s.now()
	attempt, err := s.store.Head(ctx, bucketName, lineObject(key, position))
	s.observeStorage(metrics.StorageHead, started, err)
	return attempt, err
}

// observeStorage records one call of the object store in the metrics.
//
// params:
//   - operation: One of the metrics.Storage constants
//   - started: When the call began
//   - err: What the call returned
func (s *Server) observeStorage(operation string, started time.Time, err error) {
	result, _, _ := classifyStorageError(err)
	s.metrics.ObserveStorage(operation, result, s.now().Sub(started))
}
