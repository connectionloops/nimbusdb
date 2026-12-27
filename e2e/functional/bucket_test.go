package functional

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/minio/minio-go/v7"
)

// TestBucketNameHeaderIsIgnored sends the header that chose a bucket before that was a setting. Whatever it says, every
// request goes to the bucket of the server.
func TestBucketNameHeaderIsIgnored(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	db := lab.StartServer(nil).Connect()
	other := lab.ConnectStorage()
	other.Bucket = lab.NewBucket()
	for title, name := range map[string]string{
		"existing": other.Bucket, "own": db.Bucket, "missing": "no-such-bucket", "empty": "", "invalid": "Not/A bucket",
	} {
		t.Run(title, func(t *testing.T) {
			db, header := db.For(t), harness.With("bucketName", name)
			db.Read(title, header).FailsWith(harness.NotFound)
			db.LineRead(title, header).FailsWith(harness.NotFound, 0)
			db.Write(title, []byte("point"), header).IsAcknowledged()
			db.LineWrite(title, []byte("line"), header).IsStoredAt(1)
			for _, options := range [][]harness.Option{nil, {header}} {
				db.Read(title, options...).Returns([]byte("point"))
				db.LineRead(title, options...).Holds([]byte("line")).EndsWith(2, true)
			}
			db.Storage.Holds(harness.Point(title), []byte("point"))
			db.Storage.HoldsLine(title, []byte("line"))
		})
	}
	if objects := other.Versions(); len(objects) != 0 {
		t.Errorf("the header sent %v to another bucket", objects)
	}
}

// TestTwoDatabases runs two deployments in one NATS server and one storage, each with a prefix and a bucket of its own. They
// use the same keys and must not notice each other. One prefix has every kind of allowed character.
func TestTwoDatabases(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	databases := map[string]*harness.DB{}
	for name, prefix := range map[string]string{"first": "Team-1_a:b.nimbus", "second": "Team-1_a:b"} {
		databases[name] = lab.StartServer(harness.Env{"NATS_SUBJECT_PREFIX": prefix}).Connect()
	}
	databases["first"].Write("only first", []byte("x")).IsAcknowledged()
	databases["first"].LineWrite("only first", []byte("x")).IsStoredAt(1)
	databases["second"].Read("only first").FailsWith(harness.NotFound)
	databases["second"].LineRead("only first").FailsWith(harness.NotFound, 0)
	for round := range 3 {
		for name, db := range databases {
			if round == 0 {
				db.Write("f", []byte(name), harness.CreateOnly()).IsAcknowledged()
			}
			db.LineWrite("f", []byte(name)).IsStoredAt(round + 1)
		}
	}
	for name, db := range databases {
		body := []byte(name)
		db.Read("f").Returns(body)
		db.LineRead("f").Holds(body, body, body).EndsWith(4, true)
		db.Storage.Holds(harness.Point("f"), body)
		db.Storage.HoldsLine("f", body, body, body)
	}
}

// TestUnusableBucketEndsTheStart covers every definite no of the storage. The error must name the bucket and the setting, so
// that whoever reads it knows what to correct.
func TestUnusableBucketEndsTheStart(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	// The configuration in the log has the bucket and the setting in it too. So a server that works, and logs only errors, is
	// the measure: the error has to name them once more.
	server := lab.StartServer(harness.Env{"LOG_LEVEL": "error"})
	usual := linesWith(everythingPrinted(server), server.Connect().Bucket)
	forbidden := lab.NewBucket()
	lab.AddStorageUser("stranger", "stranger-secret", harness.ObjectPolicy("elsewhere", "s3:*"))
	for title, settings := range map[string]harness.Env{
		"missing":          {"BLOB_BUCKET": "no-such-bucket"},
		"forbidden":        {"BLOB_BUCKET": forbidden, "BLOB_ACCESS_KEY_ID": "stranger", "BLOB_SECRET_ACCESS_KEY": "stranger-secret"},
		"unknown key":      {"BLOB_BUCKET": forbidden, "BLOB_ACCESS_KEY_ID": "nobody"},
		"wrong secret key": {"BLOB_BUCKET": forbidden, "BLOB_SECRET_ACCESS_KEY": "wrong-secret"},
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			ended := server.RunToEnd(t, harness.Launch{Env: settings})
			if ended.Code != 1 {
				t.Errorf("exit code %d, want 1", ended.Code)
			}
			if linesWith(ended.Output(), settings["BLOB_BUCKET"]) <= usual {
				t.Errorf("no error names the bucket %s and the setting blob.bucket: %s", settings["BLOB_BUCKET"], ended.Output())
			}
		})
	}
}

// linesWith counts the lines of a log that name a bucket and the setting for it.
func linesWith(output, bucket string) int {
	count := 0
	for line := range strings.Lines(output) {
		if strings.Contains(line, bucket) && (strings.Contains(line, "blob.bucket") || strings.Contains(line, "BLOB_BUCKET")) {
			count++
		}
	}
	return count
}

// TestMissingObjectsThatLookForbidden lets the storage answer like AWS does when the key may not list the bucket: 403 for an
// object that does not exist. Such a server could never answer 404 nor find the end of a line, so it must not start.
func TestMissingObjectsThatLookForbidden(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	gate := lab.GateStorage()
	server := lab.StartServer(nil)
	gate.Treat("GET", "*", harness.Always, harness.Answer(http.StatusForbidden, "AccessDenied"))
	server.Refuses(t, harness.Launch{})
}

// TestReadOnlyKey starts a server with a key that may not write. The check at the start only reads, so this shows at the first
// write.
func TestReadOnlyKey(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	bucket := lab.NewBucket()
	lab.AddStorageUser("reader", "reader-secret", harness.ObjectPolicy(bucket, "s3:GetObject"))
	db := lab.StartServer(harness.Env{
		"BLOB_BUCKET": bucket, "BLOB_ACCESS_KEY_ID": "reader", "BLOB_SECRET_ACCESS_KEY": "reader-secret",
	}).Connect()
	db.Storage.Put(harness.Point("f"), []byte("point"))
	db.Storage.PutLine("f", 1, []byte("line"))
	db.Read("f").Returns([]byte("point"))
	db.LineRead("f").Holds([]byte("line")).EndsWith(2, true)
	db.Write("f", []byte("x")).FailsWith(harness.InternalError)
	db.LineWrite("f", []byte("x")).FailsWith(harness.InternalError)
	db.Storage.Holds(harness.Point("f"), []byte("point"))
	db.Storage.HoldsLine("f", []byte("line"))
}

// TestUnclearAnswerDoesNotStopTheStart lets the storage answer the first question with trouble. That says nothing about the
// bucket, so the server starts. Its requests get 503 until the storage is well again.
func TestUnclearAnswerDoesNotStopTheStart(t *testing.T) {
	t.Parallel()
	const requestTimeout = time.Second
	for title, trouble := range map[string]harness.Intercept{
		"error":    harness.Answer(http.StatusInternalServerError, "InternalError"),
		"overload": harness.Answer(http.StatusServiceUnavailable, "SlowDown"),
		"broken connection": func(answer http.ResponseWriter, _ *http.Request, _ http.HandlerFunc) {
			harness.DropConnection(t, answer)
		},
		"silence": harness.Hold(t.Context().Done()),
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			lab := harness.CalmLab(t)
			gate := lab.GateStorage()
			for _, method := range []string{"GET", "HEAD", "PUT"} {
				gate.Treat(method, "*", harness.Always, trouble)
			}
			started := time.Now()
			server := lab.StartServer(harness.Env{"DB_REQUEST_TIMEOUT": requestTimeout.String()})
			// The rest is what the container engine and NATS need.
			if took := time.Since(started); took > requestTimeout+10*time.Second {
				t.Errorf("the server was ready after %v, but its question to the storage may take only %v", took, requestTimeout)
			}
			db := server.Connect()
			everythingFails(t, db, harness.Busy)
			gate.Cure()
			db.Write("f", []byte("x")).IsAcknowledged()
			db.Read("f").Returns([]byte("x"))
			db.LineWrite("f", []byte("x")).IsStoredAt(1)
			db.LineRead("f").Holds([]byte("x")).EndsWith(2, true)
		})
	}
}

// everythingFails sends every kind of request, for keys that the server knows from fillDatabase and for new ones, and expects
// the same status for all of them. No answer may name the bucket.
func everythingFails(t *testing.T, db *harness.DB, status int) {
	t.Helper()
	x := []byte("x")
	replies := map[string]*harness.Reply{}
	for _, key := range []string{"known", "never seen"} {
		replies["read "+key] = db.Read(key).FailsWith(status)
		replies["write "+key] = db.Write(key, x).FailsWith(status)
		replies["create "+key] = db.Write(key, x, harness.CreateOnly()).FailsWith(status)
		replies["line write "+key] = db.LineWrite(key, x).FailsWith(status)
		for title, option := range map[string]harness.Option{
			"line read ": harness.From(1), "line read at the end ": harness.From(4), "line read behind the end ": harness.From(9),
		} {
			// Without next and end the last message is an ordinary reply, so an empty line cannot hide here.
			page := db.LineRead(key, option).Holds().FailsWith(status, 0)
			if strings.Contains(string(page.LastBody), db.Bucket) {
				t.Errorf("%s%s: the answer names the bucket: %s", title, key, page.LastBody)
			}
		}
	}
	for title, reply := range replies {
		if strings.Contains(string(reply.Body), db.Bucket) {
			t.Errorf("%s: the answer names the bucket: %s", title, reply.Body)
		}
	}
}

// fillDatabase stores a point and a line, both under the key known. The server remembers the end of the line, but the point
// is not in its cache.
func fillDatabase(db *harness.DB) {
	db.Write("known", []byte("point")).IsAcknowledged()
	for i, body := range harness.NumberedObjects(1, 3) {
		db.LineWrite("known", body).IsStoredAt(i + 1)
	}
}

// withoutHints removes what only MinIO says. An answer to a HEAD request has no body, so by the S3 protocol nobody knows from
// its 404 whether the object or the bucket is missing.
func withoutHints(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
	forward(hintless{answer}, request)
}

// hintless is an answer without the headers of MinIO.
type hintless struct{ http.ResponseWriter }

// WriteHeader sends the status and the other headers.
func (h hintless) WriteHeader(status int) {
	for name := range h.Header() {
		if strings.HasPrefix(name, "X-Minio-") {
			h.Header().Del(name)
		}
	}
	h.ResponseWriter.WriteHeader(status)
}

// TestBucketIsDeleted takes the bucket away from a running server. That is no fault of the clients, and above all it is not
// what a missing object looks like: whoever reads 404 or an empty line may believe that nothing was ever stored. When the
// bucket is back the server works without a restart.
func TestBucketIsDeleted(t *testing.T) {
	t.Parallel()
	for title, intercept := range map[string]harness.Intercept{
		"MinIO": func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
			forward(answer, request)
		},
		"other storage": withoutHints,
	} {
		for caches, settings := range map[string]harness.Env{"caches": {}, "no caches": noManifestCache} {
			t.Run(title+", "+caches, func(t *testing.T) {
				t.Parallel()
				lab := harness.CalmLab(t)
				lab.ProxyStorage(intercept)
				settings := harness.Env{"DB_MANIFEST_CACHE_MB": settings["DB_MANIFEST_CACHE_MB"], "LOG_LEVEL": "error"}
				server := lab.StartServer(settings)
				db := server.Connect()
				fillDatabase(db)
				remove := minio.RemoveBucketOptions{ForceDelete: true}
				if err := db.Storage.Client.RemoveBucketWithOptions(t.Context(), db.Bucket, remove); err != nil {
					t.Fatal(err)
				}
				explainsItself(t, server, db, func() { everythingFails(t, db, harness.InternalError) })

				if err := db.Storage.Client.MakeBucket(t.Context(), db.Bucket, minio.MakeBucketOptions{}); err != nil {
					t.Fatal(err)
				}
				worksAgain(t, db)
			})
		}
	}
}

// TestAccessIsWithdrawn changes the rights of a running server. It must not answer 403, because the client did nothing that
// is forbidden.
func TestAccessIsWithdrawn(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	bucket := lab.NewBucket()
	const user = "withdrawn"
	rights := harness.ObjectPolicy(bucket, "s3:GetObject", "s3:PutObject")
	lab.AddStorageUser(user, "withdrawn-secret", rights)
	server := lab.StartServer(harness.Env{
		"BLOB_BUCKET": bucket, "BLOB_ACCESS_KEY_ID": user, "BLOB_SECRET_ACCESS_KEY": "withdrawn-secret", "LOG_LEVEL": "error",
	})
	db := server.Connect()
	fillDatabase(db)

	lab.SetStoragePolicy(user, harness.ObjectPolicy("elsewhere", "s3:*"))
	explainsItself(t, server, db, func() { everythingFails(t, db, harness.InternalError) })
	lab.SetStoragePolicy(user, harness.ObjectPolicy(bucket, "s3:GetObject"))
	db.Write("known", []byte("x")).FailsWith(harness.InternalError)
	db.LineWrite("known", []byte("x")).FailsWith(harness.InternalError)
	db.Read("known").Returns([]byte("point"))
	db.LineRead("known").Holds(harness.NumberedObjects(1, 3)...).EndsWith(4, true)
	lab.SetStoragePolicy(user, rights)
	db.LineWrite("known", []byte("next")).IsStoredAt(4)
	worksAgain(t, db)
}

// worksAgain asserts that every operation succeeds with new keys.
func worksAgain(t *testing.T, db *harness.DB) {
	t.Helper()
	db.Read("new").FailsWith(harness.NotFound)
	db.LineRead("new").FailsWith(harness.NotFound, 0)
	db.Write("new", []byte("point")).IsAcknowledged()
	db.Read("new").Returns([]byte("point"))
	db.LineWrite("new", []byte("line")).IsStoredAt(1)
	db.LineRead("new").Holds([]byte("line")).EndsWith(2, true)
	if !db.HTTP.IsReady() {
		t.Error("the server is not ready")
	}
}

// explainsItself runs a function in which the storage refuses requests, and asserts that a server that logs only errors says
// why, with the name of the bucket. The clients cannot tell the operator.
func explainsItself(t *testing.T, server *harness.Server, db *harness.DB, trouble func()) {
	t.Helper()
	before := everythingPrinted(server)
	trouble()
	harness.Eventually(t, 10*time.Second, "the log names the bucket", func() error {
		if !strings.Contains(strings.TrimPrefix(everythingPrinted(server), before), db.Bucket) {
			return errors.New("it does not")
		}
		return nil
	})
}
