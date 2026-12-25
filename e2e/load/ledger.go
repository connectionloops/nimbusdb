package load

import (
	"bytes"
	"fmt"
	"hash/crc32"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// Ledger remembers what clients wrote to a set of objects and decides which content each may have later. It is exactly
// as strict as the section "Ordering" of devdocs/api.md, for clients that send all requests for one object over one
// connection to one shard of one instance, or that wait for each reply before they send the next request for the object.
//
// Each write has a content of its own: name, number and checksum. So a lost, repeated, reordered or damaged write
// cannot look like another one.
type Ledger struct {
	// bucket holds the objects.
	bucket string
	// size is the length of each object in bytes.
	size int
	// timeout is the request timeout of the server. Only a write that was refused after such a time may still reach the
	// storage later than its successors; one that was refused at once was never started.
	timeout time.Duration

	// mu guards the writes.
	mu sync.Mutex
	// writes holds the state of every write by object, in the order of sending.
	writes map[string][]writeState
}

// writeState is what the client knows about one write.
type writeState byte

const (
	// unknown means that there is no reply, or that the request timed out in the server. The write may have been stored
	// and may even be stored later.
	unknown writeState = iota
	// stored means that the write was acknowledged.
	stored
	// refused means a quick 503. The write may have been stored, for example when the storage broke its connection, but
	// nothing will happen any more.
	refused
)

// smallestSize leaves room for the name, the number and the checksum.
const smallestSize = 128

// NewLedger starts with a set of objects that do not exist yet.
//
// params:
//   - bucket: The bucket of the objects.
//   - size: The length of each object in bytes, at least 128.
//   - timeout: The request timeout of the server, or 0 when even a quick 503 may be followed by a late write.
//
// return:
//   - *Ledger: The empty ledger.
func NewLedger(bucket string, size int, timeout time.Duration) *Ledger {
	return &Ledger{bucket: bucket, size: max(size, smallestSize), timeout: timeout, writes: map[string][]writeState{}}
}

// content builds the bytes of one write.
func (l *Ledger) content(file string, number int) []byte {
	text := fmt.Sprintf("%s#%d|", file, number)
	body := []byte(strings.Repeat(text, l.size/len(text)+1)[:l.size-8])
	return fmt.Appendf(body, "%08x", crc32.ChecksumIEEE(body))
}

// numberOf returns which write of an object a content belongs to, or an error when it is none of them.
func (l *Ledger) numberOf(file string, content []byte) (int, error) {
	var number int
	start, _, _ := bytes.Cut(content, []byte("|"))
	if _, err := fmt.Sscanf(strings.TrimPrefix(string(start), file), "#%d", &number); err != nil {
		return 0, fmt.Errorf("%s holds what nobody wrote there: %s", file, harness.Preview(content))
	}
	if !bytes.Equal(content, l.content(file, number)) {
		return 0, fmt.Errorf("%s holds a damaged write %d: %s", file, number, harness.Preview(content))
	}
	return number, nil
}

// Write announces the next write of an object. Send it at once, before the next write of the same object.
//
// params:
//   - file: The object.
//
// return:
//   - body: What to store.
//   - answered: Has to be called with the status of the reply, when there is one.
func (l *Ledger) Write(file string) (body []byte, answered func(status int)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	number := len(l.writes[file])
	l.writes[file] = append(l.writes[file], unknown)
	sent := time.Now()
	return l.content(file, number), func(status int) {
		l.mu.Lock()
		defer l.mu.Unlock()
		switch {
		case status == harness.OK:
			l.writes[file][number] = stored
		case time.Since(sent) < l.timeout:
			l.writes[file][number] = refused
		}
	}
}

// Read announces a read of an object. Send it at once, before the next write of the same object.
//
// params:
//   - file: The object.
//
// return:
//   - Check: Judges the reply. Other failures than 404 are left to the caller.
func (l *Ledger) Read(file string) Check {
	l.mu.Lock()
	before := len(l.writes[file])
	l.mu.Unlock()
	return func(status int, body []byte) error {
		switch status {
		case harness.OK:
			return l.judge(file, before, body)
		case harness.NotFound:
			return l.mayBeMissing(file, before)
		}
		return nil
	}
}

// judge decides whether an object may have this content after its first writes, as many as before says: the newest
// acknowledged one, or a newer one with another outcome, or an older one that timed out.
func (l *Ledger) judge(file string, before int, content []byte) error {
	number, err := l.numberOf(file, content)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if number >= before {
		return fmt.Errorf("%s holds write %d, but only %d were sent by then", file, number, before)
	}
	newest := l.newestStored(file, before)
	if number < newest && l.writes[file][number] != unknown {
		return fmt.Errorf("%s holds write %d, but the later write %d was acknowledged", file, number, newest)
	}
	return nil
}

// mayBeMissing decides whether an object may not exist after its first writes.
func (l *Ledger) mayBeMissing(file string, before int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if newest := l.newestStored(file, before); newest >= 0 {
		return fmt.Errorf("%s does not exist, but write %d was acknowledged", file, newest)
	}
	return nil
}

// newestStored returns the number of the last acknowledged write among the first ones, or -1.
func (l *Ledger) newestStored(file string, before int) int {
	for number, state := range slices.Backward(l.writes[file][:before]) {
		if state == stored {
			return number
		}
	}
	return -1
}

// SubmitWrite sends the next write of an object without waiting for the reply.
//
// params:
//   - audit: Sends it and checks the reply.
//   - db: Builds the request.
//   - file: The object.
//   - options: Changes to the request.
//
// return:
//   - error: Why it could not be sent.
func (l *Ledger) SubmitWrite(audit *Audit, db *harness.DB, file string, options ...harness.Option) error {
	body, answered := l.Write(file)
	return audit.Submit(db.WriteRequest(l.bucket, file, body, options...), func(status int, body []byte) error {
		answered(status)
		if status != harness.OK {
			return nil
		}
		return harness.CheckWriteBody(body)
	})
}

// SubmitRead sends a read of an object without waiting for the reply.
//
// params:
//   - audit: Sends it and checks the reply.
//   - db: Builds the request.
//   - file: The object.
//   - options: Changes to the request.
//
// return:
//   - error: Why it could not be sent.
func (l *Ledger) SubmitRead(audit *Audit, db *harness.DB, file string, options ...harness.Option) error {
	return audit.Submit(db.ReadRequest(l.bucket, file, options...), l.Read(file))
}

// readers is how many objects are read from the storage at the same time.
const readers = 32

// Verify reads every object from the storage itself, not through NimbusDb, and reports each that has lost an
// acknowledged write. Call it when all requests are answered.
//
// params:
//   - t: The running test.
//   - storage: The storage behind the server.
//
// return:
//   - int: How many writes were acknowledged.
func (l *Ledger) Verify(t testing.TB, storage *harness.Storage) int {
	t.Helper()
	files := make(chan string)
	problems := make(chan error)
	var running sync.WaitGroup
	for range readers {
		running.Go(func() {
			for file := range files {
				if err := l.verify(storage, file); err != nil {
					problems <- err
				}
			}
		})
	}
	acknowledged := 0
	names := []string{}
	l.mu.Lock()
	for file, writes := range l.writes {
		names = append(names, file)
		for _, state := range writes {
			if state == stored {
				acknowledged++
			}
		}
	}
	l.mu.Unlock()
	go func() {
		for _, file := range names {
			files <- file
		}
		close(files)
		running.Wait()
		close(problems)
	}()

	count := 0
	for err := range problems {
		if count++; count <= maxExamples {
			t.Errorf("in the storage: %v", err)
		}
	}
	if count > maxExamples {
		t.Errorf("in the storage: %d of %d objects are wrong", count, len(names))
	}
	return acknowledged
}

// verify checks one object in the storage.
func (l *Ledger) verify(storage *harness.Storage, file string) error {
	l.mu.Lock()
	before := len(l.writes[file])
	l.mu.Unlock()
	content, exists, err := storage.Find(l.bucket, file)
	switch {
	case err != nil:
		return fmt.Errorf("read %s: %w", file, err)
	case !exists:
		return l.mayBeMissing(file, before)
	}
	return l.judge(file, before, content)
}
