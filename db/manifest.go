package db

import (
	"NimbusDb/blob"
	"NimbusDb/cache"
	"NimbusDb/metrics"
	"context"
	"encoding/json"
	"errors"
	"runtime/debug"

	"github.com/rs/zerolog/log"
)

// The manifest of a line is a small file next to its objects that says where the end
// of the line was when the manifest was written:
//
//	{"format":1,"last":128}
//
// It is a hint and nothing more. A server that knows nothing about a line starts its
// search for the end there instead of at the first object (see coldStart). So the
// manifest may be old, and it may be missing; it must only never be trusted.
// That is why it is written rarely, after the reply, and why a failed write is
// just counted: the price of a stale manifest is a few requests on the next cold start.

const (
	// manifestFormat is the only format this server reads and writes.
	manifestFormat = 1
	// manifestInterval is how often the manifest is written: after every object whose
	// position is a multiple of it. A cold start then has at most this many objects
	// behind the hint to search through.
	manifestInterval = 64
	// maxManifestSize is the largest manifest that is read. Ours has about 30 bytes.
	maxManifestSize = 4096
)

// errForeignManifest means that the manifest of a line was written by something
// this server does not understand. The line is then left alone completely.
var errForeignManifest = errors.New("the manifest of the line has an unknown format")

// manifest is the content of a manifest file.
type manifest struct {
	// Format tells how to read the rest. Only manifestFormat is known.
	Format int `json:"format"`
	// Last is the position of the last object of the line when the manifest was written.
	Last int64 `json:"last"`
}

// manifestKnowledge says what a server knows about the manifest file of a line. It
// decides how the next write of the manifest is sent.
type manifestKnowledge uint8

const (
	// manifestUnknown means the file has to be read before it can be written:
	// a write of it failed, or the state of the line is no longer in memory.
	manifestUnknown manifestKnowledge = iota
	// manifestAbsent means there was no manifest file. It is written create-only.
	manifestAbsent
	// manifestKnown means the etag of the file is known. It is written only if the
	// file still has that etag.
	manifestKnown
)

// readManifest reads the manifest of a line and turns it into the state to start from.
//
// params:
//   - ctx: Carries the deadline of the request
//   - bucketName: The bucket of the line
//   - key: The normalised partition key
//
// return:
//   - lineState: last is the hint, 0 if there is none; manifest and etag say how to write the file
//   - error: errForeignManifest, or a typed error of package blob
func (s *Server) readManifest(ctx context.Context, bucketName, key string) (lineState, error) {
	started := s.now()
	data, etag, err := s.store.ReadWithETag(ctx, bucketName, manifestObject(key), maxManifestSize)
	s.observeStorage(metrics.StorageRead, started, err)
	switch {
	case errors.Is(err, blob.ErrNotFound):
		return lineState{manifest: manifestAbsent}, nil
	case errors.Is(err, blob.ErrTooLarge):
		// Not ours, whatever it is. It is not read, so nothing can be said about its format.
		return lineState{}, errForeignManifest
	case err != nil:
		return lineState{}, err
	}
	return lineState{last: hintOf(data), manifest: manifestKnown, etag: etag}, foreignFormat(data)
}

// foreignFormat tells a manifest of another format from a damaged one.
// Valid JSON that does not say "format": 1 was written on purpose by something else,
// and is never overwritten. Anything that is not JSON at all is a broken file
// that the next write of the manifest replaces.
//
// return:
//   - error: errForeignManifest, or nil for a manifest of this format and for a damaged one
func foreignFormat(data []byte) error {
	var content manifest
	if json.Valid(data) && (json.Unmarshal(data, &content) != nil || content.Format != manifestFormat) {
		return errForeignManifest
	}
	return nil
}

// hintOf returns the position a manifest names, or 0 if it names none that can be used.
func hintOf(data []byte) int64 {
	var content manifest
	if json.Unmarshal(data, &content) != nil || content.Format != manifestFormat || content.Last < 0 {
		return 0
	}
	return content.Last
}

// saveManifest writes the manifest of a line after an object was added to it.
// The worker calls it after the reply has been sent: the client does not wait for a
// hint, and nothing here can change the outcome of its write.
// The file is written only if it is still the one this server has seen last. When
// several servers write the same line, they cannot overwrite each other's manifest
// blindly this way, and a manifest of another format, which somebody could have put
// there in the meantime, is never replaced.
// A failure is counted and logged, and the etag is forgotten, so that the next time
// the file is read first.
//
// params:
//   - req: The line write that has just been answered
//   - last: The position of the object it added
func (s *Server) saveManifest(req request, last int64) {
	bucketName, key := req.headers.BucketName, req.headers.PartitionKey
	cacheKey := cache.Key{Bucket: bucketName, Name: key}
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Error().Interface("panic", recovered).Bytes("stack", debug.Stack()).
				Str("bucketName", bucketName).Str("partitionKey", key).Msg("Recovered from panic while writing a manifest")
			s.metrics.ManifestWriteFailures.Inc()
			s.lines.Delete(cacheKey)
		}
	}()
	// The time of the request still limits the work, so that a storage that does not
	// answer cannot hold the worker for longer than a request could.
	ctx, cancel := context.WithDeadline(context.Background(), req.received.Add(s.cfg.Db.RequestTimeout))
	defer cancel()

	// The state can be gone from memory when the cache is full or switched off
	state, known := s.lines.Get(cacheKey)
	if !known {
		state = lineState{last: last}
	}
	err := s.writeManifest(ctx, bucketName, key, last, &state)
	if err != nil {
		state.manifest, state.etag = manifestUnknown, ""
		s.metrics.ManifestWriteFailures.Inc()
		log.Warn().Err(err).Str("bucketName", bucketName).Str("partitionKey", key).Int64("last", last).
			Msg("Failed to write the manifest of a line; it stays a little older")
	}
	s.lines.Set(cacheKey, state)
}

// manifestIsAhead reports whether the manifest in the object store is at least as
// good a hint as the one this server is about to write.
// A manifest that names a higher position is the better hint when another server is
// ahead of this one. It is a useless hint when the file it names does not exist, as
// after a restore of files that are older than the manifest: every cold start then
// searches the end from the beginning. Left alone it would stay that way for as long
// as this server does not know its etag, so the file is looked for, and a manifest
// that names a missing file is replaced.
//
// params:
//   - hint: The position the manifest names
//   - last: The position this server wants to write
//
// return:
//   - bool: True if the manifest must be left as it is
//   - error: Why the file the manifest names could not be looked for
func (s *Server) manifestIsAhead(ctx context.Context, bucketName, key string, hint, last int64) (bool, error) {
	if hint <= last {
		return hint == last, nil
	}
	return s.lineObjectExists(ctx, bucketName, key, hint)
}

// writeManifest stores a manifest that names last, and updates what state says about the file.
//
// return:
//   - error: Why the manifest was not written, nil if it was written or did not need to be
func (s *Server) writeManifest(ctx context.Context, bucketName, key string, last int64, state *lineState) error {
	if state.manifest == manifestUnknown {
		current, err := s.readManifest(ctx, bucketName, key)
		if err != nil {
			return err
		}
		state.manifest, state.etag = current.manifest, current.etag
		if ahead, err := s.manifestIsAhead(ctx, bucketName, key, current.last, last); ahead || err != nil {
			return err
		}
	}

	started := s.now()
	etag, err := s.store.Replace(ctx, bucketName, manifestObject(key), jsonBody(manifest{Format: manifestFormat, Last: last}), state.etag)
	s.observeStorage(metrics.StorageReplace, started, err)
	if err != nil {
		return err
	}
	state.manifest, state.etag = manifestKnown, etag
	return nil
}
