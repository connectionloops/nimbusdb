package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/minio/minio-go/v7"
)

// Point returns the key under which the storage holds a point object.
//
// params:
//   - partitionKey: The partition key, with or without its one optional leading slash.
//
// return:
//   - string: The key in the bucket.
func Point(partitionKey string) string { return strings.TrimPrefix(partitionKey, "/") + "/0.bin" }

// LineFile returns the key under which the storage holds one object of a line.
//
// params:
//   - partitionKey: The partition key, with or without its one optional leading slash.
//   - position: The position of the object, from 1 on.
//
// return:
//   - string: The key in the bucket.
func LineFile(partitionKey string, position int) string {
	return fmt.Sprintf("%s/%010d.bin", strings.TrimPrefix(partitionKey, "/"), position)
}

// Manifest returns the key of the manifest of a line.
//
// params:
//   - partitionKey: The partition key, with or without its one optional leading slash.
//
// return:
//   - string: The key in the bucket.
func Manifest(partitionKey string) string {
	return strings.TrimPrefix(partitionKey, "/") + "/manifest.json"
}

// ManifestContent returns what a server writes into the manifest of a line.
//
// params:
//   - last: The position that it records.
//
// return:
//   - []byte: The JSON.
func ManifestContent(last int) []byte { return fmt.Appendf(nil, `{"format":1,"last":%d}`, last) }

// ParseManifest reads the manifest of a line.
//
// params:
//   - content: The stored bytes.
//
// return:
//   - int: The recorded position.
//   - error: Why the content is not {"format":1,"last":n}, or nil.
func ParseManifest(content []byte) (int, error) {
	fields, err := parseObject(content, "format", "last")
	if err != nil {
		return 0, fmt.Errorf("the manifest %s is not the documented JSON: %w", Preview(content), err)
	}
	if string(fields["format"]) != "1" {
		return 0, fmt.Errorf("the manifest has the format %s, want 1", fields["format"])
	}
	return parsePosition(string(fields["last"]))
}

// ManifestRecords asserts what the manifest of a line says. The server writes it after its reply, so this waits a little.
//
// params:
//   - bucket: The bucket name.
//   - partitionKey: The partition key of the line.
//   - want: The position that it must record, or 0 when there must be no manifest.
func (s *Storage) ManifestRecords(bucket, partitionKey string, want int) {
	s.t.Helper()
	if want == 0 {
		s.IsMissing(bucket, Manifest(partitionKey))
		return
	}
	Eventually(s.t, metricsLimit, fmt.Sprintf("the manifest of %q records %d", partitionKey, want), func() error {
		content, exists, err := s.Find(bucket, Manifest(partitionKey))
		if err != nil || !exists {
			return errors.Join(errors.New("there is none"), err)
		}
		last, err := ParseManifest(content)
		if err == nil && last != want {
			err = fmt.Errorf("it records %d", last)
		}
		return err
	})
}

// parallelCalls is how many storage calls run at the same time when a whole line is read or written.
const parallelCalls = 32

// inParallel calls a function for the numbers from 1 to count and returns the first few errors.
func inParallel(count int, work func(number int) error) error {
	numbers := make(chan int)
	var mu sync.Mutex
	var problems []error
	var running sync.WaitGroup
	for range min(parallelCalls, count) {
		running.Go(func() {
			for number := range numbers {
				if err := work(number); err != nil {
					mu.Lock()
					if len(problems) < 5 {
						problems = append(problems, err)
					}
					mu.Unlock()
				}
			}
		})
	}
	for number := range count {
		numbers <- number + 1
	}
	close(numbers)
	running.Wait()
	return errors.Join(problems...)
}

// PutLine stores objects of a line directly, without a manifest, as if a server had written them long ago.
//
// params:
//   - bucket: The bucket name.
//   - partitionKey: The partition key of the line.
//   - first: The position of the first object.
//   - bodies: The objects.
func (s *Storage) PutLine(bucket, partitionKey string, first int, bodies ...[]byte) {
	s.t.Helper()
	err := inParallel(len(bodies), func(number int) error {
		ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
		defer cancel()
		body := bodies[number-1]
		_, err := s.Client.PutObject(ctx, bucket, LineFile(partitionKey, first+number-1), bytes.NewReader(body), int64(len(body)), minio.PutObjectOptions{})
		return err
	})
	if err != nil {
		s.t.Fatalf("store the line %s/%q directly: %v", bucket, partitionKey, err)
	}
}

// Line reads all objects of a line directly from the storage and checks the layout: the files are numbered from 1 without
// a gap, with ten digits, and there is nothing else except a manifest that records no more than what is there.
//
// params:
//   - bucket: The bucket name.
//   - partitionKey: The partition key of the line.
//
// return:
//   - [][]byte: The objects in order.
//   - error: The first few problems.
func (s *Storage) Line(bucket, partitionKey string) ([][]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*storageTimeout)
	defer cancel()
	prefix := strings.TrimPrefix(partitionKey, "/") + "/"
	found := map[string]bool{}
	manifest := false
	for object := range s.Client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Prefix: prefix}) {
		if object.Err != nil {
			return nil, fmt.Errorf("list %s: %w", prefix, object.Err)
		}
		switch key := object.Key; {
		case key == Manifest(partitionKey):
			manifest = true
		case key == Point(partitionKey) || strings.HasSuffix(key, "/"):
			// The point object of the same key, or a longer key that starts like this one. Neither belongs to the line.
		default:
			found[key] = true
		}
	}
	for position := range len(found) {
		if !found[LineFile(partitionKey, position+1)] {
			return nil, fmt.Errorf("the line %s has %d files, but %s is not one of them: %.300v", partitionKey, len(found), LineFile(partitionKey, position+1), found)
		}
	}
	if manifest {
		content, err := s.Get(bucket, Manifest(partitionKey))
		if err != nil {
			return nil, err
		}
		last, err := ParseManifest(content)
		if err != nil {
			return nil, err
		}
		if last > len(found) || last%ManifestInterval != 0 {
			return nil, fmt.Errorf("the manifest of %s records %d, but the line has %d files", partitionKey, last, len(found))
		}
	}
	bodies := make([][]byte, len(found))
	err := inParallel(len(found), func(position int) error {
		var err error
		bodies[position-1], err = s.Get(bucket, LineFile(partitionKey, position))
		return err
	})
	return bodies, err
}

// HoldsLine asserts that the storage has exactly these objects in a line.
//
// params:
//   - bucket: The bucket name.
//   - partitionKey: The partition key of the line.
//   - want: The objects in order.
func (s *Storage) HoldsLine(bucket, partitionKey string, want ...[]byte) {
	s.t.Helper()
	got, err := s.Line(bucket, partitionKey)
	if err != nil {
		s.t.Errorf("in the storage: %v", err)
		return
	}
	if len(got) != len(want) {
		s.t.Errorf("the storage has %d objects in the line %s/%q, want %d", len(got), bucket, partitionKey, len(want))
	}
	for i := range min(len(got), len(want)) {
		if !bytes.Equal(got[i], want[i]) {
			s.t.Errorf("the storage holds %s at position %d of %s/%q, want %s", Preview(got[i]), i+1, bucket, partitionKey, Preview(want[i]))
			break
		}
	}
}

// NumberedObjects makes small objects that differ from each other.
//
// params:
//   - first: The number in the first one.
//   - count: How many to make.
//
// return:
//   - [][]byte: The objects.
func NumberedObjects(first, count int) [][]byte {
	bodies := make([][]byte, count)
	for i := range bodies {
		bodies[i] = []byte("object " + strconv.Itoa(first+i))
	}
	return bodies
}
