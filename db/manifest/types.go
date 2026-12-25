package manifest

import (
	"encoding/json"
	"sync"
	"sync/atomic"
)

type Manifest struct {
	// mu is a read write lock for the manifest
	mu sync.RWMutex

	// Files represents the list of files in this manifest
	Files []File

	// WriteVersion increments each time write has happened to this manifest
	WriteVersion AtomicCounter

	// FlushVersion increments each time flush has happened for this manifest
	// If WriteVersion > FlushVersion , it indicates there are changes in manifest that needs to be flushed to blob
	FlushVersion AtomicCounter
}

type File struct {
	// Path represents the path on blob storage where this file is stored
	Path string
	// VersionId represents the current version of this file that should be read
	// This is really needed to maintain consistency and integrity of data during online compaction
	// If an online compaction process started mid read path,
	// this makes sure we are reading data irrespective of any side effects by compaction
	VersionId string
}

// AtomicCounter wraps sync/atomic.Int64 to provide JSON marshal/unmarshal helpers.
type AtomicCounter struct {
	atomic.Int64
}

// MarshalJSON marshals the atomic value as a plain int64.
func (a *AtomicCounter) MarshalJSON() ([]byte, error) {
	return json.Marshal(a.Load())
}

// UnmarshalJSON unmarshals a plain int64 into the atomic counter.
func (a *AtomicCounter) UnmarshalJSON(b []byte) error {
	var v int64
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	a.Store(v)
	return nil
}

// GetFilesSnapshot returns a copy of the manifest's files slice while holding a read lock.
// Callers get an immutable view that remains consistent even if the manifest mutates later.
func (m *Manifest) GetFilesSnapshot() []File {
	if m == nil {
		return nil
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	if len(m.Files) == 0 {
		return []File{}
	}

	files := make([]File, len(m.Files))
	copy(files, m.Files)
	return files
}
