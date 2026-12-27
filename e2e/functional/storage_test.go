package functional

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// scriptedStorage answers requests for some objects itself, the way a storage can. All others go to the real one.
type scriptedStorage struct {
	// mu guards the count.
	mu sync.Mutex
	// attempts counts the requests by method and path.
	attempts map[string]int
}

// storageMarker is in every scripted answer. A client must never see it.
const storageMarker = "zq7marker"

// intercept answers a request for an object named answer/{status}/{code}/{times}/... with that status and S3 error code,
// but only so many times. After that the storage behind it answers.
func (s *scriptedStorage) intercept(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
	_, script, scripted := strings.Cut(request.URL.Path, "/answer/")
	if !scripted {
		forward(answer, request)
		return
	}
	key := request.Method + " " + script
	s.mu.Lock()
	s.attempts[key]++
	attempt := s.attempts[key]
	s.mu.Unlock()

	parts := strings.Split(script, "/")
	status, _ := strconv.Atoi(parts[0])
	if times, _ := strconv.Atoi(parts[2]); attempt > times {
		forward(answer, request)
		return
	}
	answer.Header().Set("Content-Type", "application/xml")
	answer.Header().Set("Server", storageMarker)
	answer.WriteHeader(status)
	_, _ = fmt.Fprintf(answer, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s at storage:9000</Message>`+
		`<Resource>/%[2]s</Resource><RequestId>%[2]s</RequestId><HostId>%[2]s</HostId></Error>`, parts[1], storageMarker)
}

// count returns how often the server asked for a scripted object.
func (s *scriptedStorage) count(method, script string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts[method+" "+script]
}

// TestStorageErrors covers what clients hear when the storage refuses, for each operation, how it is counted, and that
// nothing of the storage's own words gets through.
func TestStorageErrors(t *testing.T) {
	t.Parallel()
	const always = 1000
	storage := &scriptedStorage{attempts: map[string]int{}}
	lab := harness.CalmLab(t)
	lab.ProxyStorage(storage.intercept)
	server := lab.StartServer(nil)
	db := server.Connect()
	db.Write("normal", []byte("x")).IsAcknowledged()

	tests := []struct {
		// answer is the status and the S3 error code of the storage.
		answer string
		// read, write and create are the statuses that a client must get.
		read, write, create int
		// result is the label of the storage metric.
		result string
	}{
		{"418/E2EStrange", harness.InternalError, harness.InternalError, harness.InternalError, "error"},
		{"400/InvalidRequest", harness.InternalError, harness.InternalError, harness.InternalError, "error"},
		// These are no fault of the client.
		{"403/AccessDenied", harness.InternalError, harness.InternalError, harness.InternalError, "access_denied"},
		{"403/InvalidAccessKeyId", harness.InternalError, harness.InternalError, harness.InternalError, "access_denied"},
		{"403/SignatureDoesNotMatch", harness.InternalError, harness.InternalError, harness.InternalError, "access_denied"},
		{"404/NoSuchBucket", harness.InternalError, harness.InternalError, harness.InternalError, "not_found"},
		{"500/InternalError", harness.Busy, harness.Busy, harness.Busy, "unavailable"},
		{"503/SlowDown", harness.Busy, harness.Busy, harness.Busy, "unavailable"},
		{"504/GatewayTimeout", harness.Busy, harness.Busy, harness.Busy, "unavailable"},
		{"429/TooManyRequests", harness.Busy, harness.Busy, harness.Busy, "unavailable"},
		{"400/RequestTimeout", harness.Busy, harness.Busy, harness.Busy, "unavailable"},
		// MinIO says this to everybody when it shuts down.
		{"499/ClientDisconnected", harness.Busy, harness.Busy, harness.Busy, "unavailable"},
	}
	// This group ends when all of its parallel tests have ended.
	t.Run("answers", func(t *testing.T) {
		for _, test := range tests {
			t.Run(test.answer, func(t *testing.T) {
				t.Parallel()
				db := db.For(t)
				script := fmt.Sprintf("%s/%d/", test.answer, always)
				for operation, reply := range map[string]*harness.Reply{
					"read":   db.Read("answer/" + script + "read").FailsWith(test.read),
					"write":  db.Write("answer/"+script+"write", []byte("x")).FailsWith(test.write),
					"create": db.Write("answer/"+script+"create", []byte("x"), harness.CreateOnly()).FailsWith(test.create),
				} {
					// The codes are written like InvalidRequest, which no sentence of the server's own contains.
					_, code, _ := strings.Cut(test.answer, "/")
					if text := string(reply.Body); strings.Contains(text, storageMarker) || strings.Contains(text, code) {
						t.Errorf("%s: the reply repeats the words of the storage: %s", operation, harness.Preview(reply.Body))
					}
				}
				reads, writes, creates := storage.count("GET", harness.Point(script+"read")), storage.count("PUT", harness.Point(script+"write")), storage.count("PUT", harness.Point(script+"create"))
				if reads < 1 || reads > 3 || writes != 1 || creates != 1 {
					t.Errorf("the storage was asked %d times for the read, %d for the write and %d for the create-only write, want up to 3, 1 and 1",
						reads, writes, creates)
				}
			})
		}
	})
	// The keys are the labels of the series.
	results, requests := map[string]float64{}, map[[2]string]float64{}
	for _, test := range tests {
		results[test.result]++
		requests[[2]string{"read", strconv.Itoa(test.read)}]++
		requests[[2]string{"write", strconv.Itoa(test.write)}]++
		requests[[2]string{"write", strconv.Itoa(test.create)}]++
	}
	db.HTTP.WaitForMetrics("every request and every storage call is counted once, with its result", func(metrics harness.Metrics) error {
		for result, want := range results {
			for _, operation := range []string{"read", "write", "write_if_absent"} {
				labels := harness.Labels{"operation": operation, "result": result}
				if got := metrics.Value(harness.StorageDuration, labels); got != want {
					return fmt.Errorf("%v is counted %v times, want %v", labels, got, want)
				}
			}
		}
		for series, want := range requests {
			labels := harness.Labels{"operation": series[0], "status": series[1]}
			if got := metrics.Value(harness.RequestsTotal, labels); got != want {
				return fmt.Errorf("%v is counted %v times, want %v", labels, got, want)
			}
		}
		return nil
	})
}

// TestShortStorageTroubleIsHiddenFromReads lets the storage fail twice for each request. Reads are tried up to three times,
// so the client notices nothing. Every write is sent once, whatever happens, and only the client can send it again.
func TestShortStorageTroubleIsHiddenFromReads(t *testing.T) {
	t.Parallel()
	storage := &scriptedStorage{attempts: map[string]int{}}
	lab := harness.CalmLab(t)
	lab.ProxyStorage(storage.intercept)
	db := lab.StartServer(nil).Connect()
	const script = "503/SlowDown/2/"
	db.Storage.Put(harness.Point("answer/"+script+"read"), []byte("there"))

	db.Read("answer/" + script + "read").Returns([]byte("there"))
	for file, options := range map[string][]harness.Option{"write": nil, "create": {harness.CreateOnly()}} {
		for try := 1; try <= 2; try++ {
			db.Write("answer/"+script+file, []byte("stored"), options...).FailsWith(harness.Busy)
			if arrived := storage.count("PUT", harness.Point(script+file)); arrived != try {
				t.Errorf("%s: after %d requests of the client the storage has got %d writes", file, try, arrived)
			}
		}
		db.Storage.IsMissing(harness.Point("answer/" + script + file))
		db.Write("answer/"+script+file, []byte("stored"), options...).IsAcknowledged()
		db.Storage.Holds(harness.Point("answer/"+script+file), []byte("stored"))
	}
}

// TestCreateOnlyAnswersOfTheStorage covers the two answers that only create-only writes can get. The first means that
// the object exists. The second comes from S3 when two such writes overlap: then nobody knows yet whether the object will
// exist, so it must not become a 409.
func TestCreateOnlyAnswersOfTheStorage(t *testing.T) {
	t.Parallel()
	storage := &scriptedStorage{attempts: map[string]int{}}
	lab := harness.CalmLab(t)
	lab.ProxyStorage(storage.intercept)
	db := lab.StartServer(nil).Connect()
	db.Write("answer/412/PreconditionFailed/1000/f", []byte("x"), harness.CreateOnly()).FailsWith(harness.Conflict)
	db.Write("answer/409/ConditionalRequestConflict/1000/f", []byte("x"), harness.CreateOnly()).FailsWith(harness.Busy)
}

// TestOneStorageRequestPerOperation counts what arrives at the storage. A second request for the same operation, such as
// a look before a write or a multipart upload, would double the load and open a gap between the two.
func TestOneStorageRequestPerOperation(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	db := lab.StartServer(nil).Connect()
	db.Storage.Put(harness.Point("read"), []byte("x"))
	db.Storage.Put(harness.Point("big"), make([]byte, db.Conn.MaxPayload()+1))

	db.Read("read").Returns([]byte("x"))
	db.Read("missing").FailsWith(harness.NotFound)
	db.Read("big").FailsWith(harness.TooLarge)
	db.Write("new", []byte("x")).IsAcknowledged()
	db.Write("largest", make([]byte, db.LargestWrite("largest"))).IsAcknowledged()
	db.Write("created", []byte("x"), harness.CreateOnly()).IsAcknowledged()

	for file, method := range map[string]string{
		"read": "GET", "missing": "GET", "big": "GET", "new": "PUT", "largest": "PUT", "created": "PUT",
	} {
		if requests := gate.Requests(file + "/*"); len(requests) != 1 || requests[0].Method != method {
			t.Errorf("%q needed the storage requests %v, want one %s", file, requests, method)
		}
	}
}

// TestTooLargeObjectsAreNotDownloaded announces a large object and never sends it. The announcement is enough for a 413.
func TestTooLargeObjectsAreNotDownloaded(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	lab.ProxyStorage(func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		if !strings.HasSuffix(request.URL.Path, "/endless/0.bin") {
			forward(answer, request)
			return
		}
		answer.Header().Set("Content-Length", strconv.Itoa(100<<20))
		answer.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		answer.Header().Set("ETag", `"0123456789abcdef0123456789abcdef"`)
		answer.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(answer).Flush()
		<-request.Context().Done()
	})
	db := lab.StartServer(nil).Connect()
	db.Read("endless").FailsWith(harness.TooLarge).Within(5 * time.Second)
}
