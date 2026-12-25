package functional

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/nats-io/nats.go"
)

// TestWriteThenRead covers the plain round trip through NimbusDb and its storage.
func TestWriteThenRead(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	db.Write(bucket, "folder/hello.txt", []byte("hello")).IsAcknowledged()

	db.Read(bucket, "folder/hello.txt").Returns([]byte("hello"))
	db.Storage.Holds(bucket, "folder/hello.txt", []byte("hello"))
}

// TestObjectsWrittenDirectlyAreReadable proves that NimbusDb adds no format of its own.
func TestObjectsWrittenDirectlyAreReadable(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	body := harness.RandomBytes(5000)

	db.Storage.Put(bucket, "direct.bin", body)

	db.Read(bucket, "direct.bin").Returns(body)
}

// TestOverwrite covers the overwrite header: absent, true, false and nonsense.
func TestOverwrite(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	first, second := []byte("first"), []byte("second")

	t.Run("default replaces", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "default", first).IsAcknowledged()
		db.Write(bucket, "default", second).IsAcknowledged()
		db.Read(bucket, "default").Returns(second)
	})
	t.Run("true replaces", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "true", first, harness.Overwrite("true")).IsAcknowledged()
		db.Write(bucket, "true", second, harness.Overwrite("true")).IsAcknowledged()
		db.Read(bucket, "true").Returns(second)
	})
	t.Run("false keeps the first", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "false", first, harness.CreateOnly()).IsAcknowledged()
		db.Write(bucket, "false", second, harness.CreateOnly()).FailsWith(harness.Conflict)
		db.Read(bucket, "false").Returns(first)
	})
	t.Run("false respects objects written directly", func(t *testing.T) {
		db := db.For(t)
		db.Storage.Put(bucket, "direct", first)
		db.Write(bucket, "direct", second, harness.CreateOnly()).FailsWith(harness.Conflict)
		db.Storage.Holds(bucket, "direct", first)
	})
	t.Run("false succeeds again after a delete", func(t *testing.T) {
		db := db.For(t)
		versioned := db.Storage.NewVersionedBucket()
		db.Write(versioned, "deleted", first, harness.CreateOnly()).IsAcknowledged()
		db.Storage.Remove(versioned, "deleted")
		db.Read(versioned, "deleted").FailsWith(harness.NotFound)
		db.Write(versioned, "deleted", second, harness.CreateOnly()).IsAcknowledged()
		db.Read(versioned, "deleted").Returns(second)
	})
	t.Run("empty counts as missing", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "empty", first, harness.Overwrite("")).IsAcknowledged()
		db.Write(bucket, "empty", second, harness.Overwrite("")).IsAcknowledged()
		db.Read(bucket, "empty").Returns(second)
	})
	for _, value := range []string{
		"maybe", "yes", "null", "-1", "1", "0", "t", "f", "T", "F", "True", "False", "TRUE", "FALSE", "truefalse", `"true"`,
	} {
		t.Run("invalid "+value, func(t *testing.T) {
			db := db.For(t)
			db.Write(bucket, "invalid", first, harness.Overwrite(value)).FailsWith(harness.BadRequest)
			db.Read(bucket, "invalid").FailsWith(harness.NotFound)
		})
	}
	t.Run("ignored on reads", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "read", first).IsAcknowledged()
		db.Read(bucket, "read", harness.Overwrite("maybe")).Returns(first)
	})
}

// TestMissingThings covers 404 for objects and buckets that do not exist.
func TestMissingThings(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	const noBucket = "nimbus-e2e-does-not-exist"

	db.Read(bucket, "missing").FailsWith(harness.NotFound)
	db.Read(noBucket, "file").FailsWith(harness.NotFound)
	db.Write(noBucket, "file", []byte("x")).FailsWith(harness.NotFound)
	db.Write(noBucket, "file", []byte("x"), harness.CreateOnly()).FailsWith(harness.NotFound)

	db.Write(bucket, "folder/file", []byte("x")).IsAcknowledged()
	db.Read(bucket, "folder").FailsWith(harness.NotFound)
	db.Read(bucket, "FOLDER/file").FailsWith(harness.NotFound)
}

// TestDataIsNeverMistakenForAnError covers both directions: data that looks like an error reply is returned as data, and
// an error stays recognisable by its header although its body could be somebody's data.
func TestDataIsNeverMistakenForAnError(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	lookalikes := []string{
		`{"error":"object not found","status":404}`,
		`{"error":"","status":200}`,
		`{"shardCount":16}`,
		"NATS/1.0 503\r\nnimbusStatus: 500\r\n\r\n",
		"-ERR 'Authorization Violation'\r\n",
		"null", "{", " ", "\n", "\x00",
	}
	for i, text := range lookalikes {
		file := fmt.Sprintf("lookalike-%d", i)
		db.Write(bucket, file, []byte(text)).IsAcknowledged()
		db.Read(bucket, file).Returns([]byte(text))
	}
	failure := db.Read(bucket, "missing").FailsWith(harness.NotFound)
	db.Write(bucket, "failure", failure.Body).IsAcknowledged()
	db.Read(bucket, "failure").Returns(failure.Body)
}

// TestCollectionOperationsAreNotImplemented covers 501, which comes on every shard and whatever the headers are.
func TestCollectionOperationsAreNotImplemented(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	db.Write(bucket, "c", []byte("x"), harness.With("type", harness.TypeCollectionWrite)).FailsWith(harness.NotImplemented)
	db.Read(bucket, "c", harness.With("type", harness.TypeCollectionRead)).FailsWith(harness.NotImplemented)
	db.Read(bucket, "c").FailsWith(harness.NotFound)

	for _, kind := range []string{harness.TypeCollectionWrite, harness.TypeCollectionRead} {
		for title, headers := range map[string]nats.Header{
			"alone":                    {},
			"with empty headers":       {"bucketName": {""}, "fileName": {""}, "overwrite": {""}},
			"with an invalid bucket":   {"bucketName": {"NO"}, "fileName": {"f"}},
			"with a missing bucket":    {"bucketName": {"nimbus-e2e-does-not-exist"}, "fileName": {"f"}},
			"with an invalid file":     {"bucketName": {bucket}, "fileName": {"../a//b"}},
			"with an invalid override": {"bucketName": {bucket}, "fileName": {"f"}, "overwrite": {"maybe"}},
			"with valid headers":       {"bucketName": {bucket}, "fileName": {"f"}},
		} {
			t.Run("type "+kind+" "+title, func(t *testing.T) {
				headers["type"] = []string{kind}
				for shard := range db.Shards {
					db.For(t).Send(&nats.Msg{Subject: db.ShardSubject(shard), Header: headers}).FailsWith(harness.NotImplemented)
				}
			})
		}
	}
}

// TestFirstOfRepeatedHeadersCounts repeats one header at a time. Both values are valid, so only the choice between them
// decides the outcome.
func TestFirstOfRepeatedHeadersCounts(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket, other := db.NewBucket(), db.NewBucket()
	db.Write(bucket, "first", []byte("first")).IsAcknowledged()
	db.Write(bucket, "second", []byte("second")).IsAcknowledged()
	db.Write(other, "first", []byte("other bucket")).IsAcknowledged()

	t.Run("type", func(t *testing.T) {
		db := db.For(t)
		db.Read(bucket, "first", harness.Repeated("type", harness.TypeRead, harness.TypeWrite)).Returns([]byte("first"))
		db.Write(bucket, "written", []byte("x"), harness.Repeated("type", harness.TypeWrite, harness.TypeRead)).IsAcknowledged()
		db.Read(bucket, "written").Returns([]byte("x"))
		db.Read(bucket, "first", harness.Repeated("type", harness.TypeCollectionRead, harness.TypeRead)).FailsWith(harness.NotImplemented)
	})
	t.Run("bucketName", func(t *testing.T) {
		db := db.For(t)
		db.Read(bucket, "first", harness.Repeated("bucketName", bucket, other)).Returns([]byte("first"))
		db.Read(bucket, "first", harness.Repeated("bucketName", other, bucket)).Returns([]byte("other bucket"))
	})
	t.Run("fileName", func(t *testing.T) {
		db := db.For(t)
		db.Read(bucket, "", harness.Repeated("fileName", "first", "second")).Returns([]byte("first"))
		db.Read(bucket, "", harness.Repeated("fileName", "second", "first")).Returns([]byte("second"))
	})
	t.Run("overwrite", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "first", []byte("x"), harness.Repeated("overwrite", "false", "true")).FailsWith(harness.Conflict)
		db.Write(bucket, "first", []byte("new"), harness.Repeated("overwrite", "true", "false")).IsAcknowledged()
		db.Read(bucket, "first").Returns([]byte("new"))
	})
}

// TestUnneededPartsAreIgnored covers unknown headers and the body of a read.
func TestUnneededPartsAreIgnored(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	unknown := []harness.Option{
		harness.With("Type", "9"), harness.With("OVERWRITE", "maybe"), harness.With("traceparent", "00-ab-cd-01"),
		harness.With("nimbusStatus", "500"),
		// These sound as if they could choose a shard. Only the file name does.
		harness.With("partitionKey", "other"), harness.With("shardId", "0"), harness.With("Nats-Partition", "0"),
	}
	db.Write(bucket, "f", []byte("x"), unknown...).IsAcknowledged()
	db.Read(bucket, "f", unknown...).Returns([]byte("x"))

	read := db.ReadRequest(bucket, "f")
	read.Data = []byte("ignore me")
	db.Send(read).Returns([]byte("x"))
}

// TestErrorTextsAreFixed proves that no text repeats what the request contained. The marker stands for a secret that a
// client put into the wrong header.
func TestErrorTextsAreFixed(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	const marker = "zq7marker"
	db.Write(bucket, marker, nil).IsAcknowledged()
	for title, reply := range map[string]*harness.Reply{
		"type":              db.Read(bucket, "f", harness.With("type", marker)).FailsWith(harness.BadRequest),
		"overwrite":         db.Write(bucket, "f", nil, harness.Overwrite(marker)).FailsWith(harness.BadRequest),
		"invalid bucket":    db.Read(marker+"_", "f").FailsWith(harness.BadRequest),
		"missing bucket":    db.Read("nimbus-"+marker, "f").FailsWith(harness.NotFound),
		"invalid file":      db.Read(bucket, marker+"//").FailsWith(harness.BadRequest),
		"file for storage":  db.Read(bucket, marker+strings.Repeat("s", 255)).FailsWith(harness.BadRequest),
		"missing file":      db.Read(bucket, "no-"+marker).FailsWith(harness.NotFound),
		"existing file":     db.Write(bucket, marker, nil, harness.CreateOnly()).FailsWith(harness.Conflict),
		"wrong shard":       db.Read(bucket, marker, harness.OnWrongShard()).FailsWith(harness.BadRequest),
		"unneeded override": db.Read(bucket, "f", harness.With("type", "2"), harness.Overwrite(marker)).FailsWith(harness.NotImplemented),
	} {
		if strings.Contains(string(reply.Body), marker) {
			t.Errorf("%s: the reply %s repeats the header value", title, harness.Preview(reply.Body))
		}
	}
}

// TestReplyHeaderBytes reads a reply with every status code from the connection itself. The largest readable object
// depends on these 31 bytes, and simple clients may rely on them.
func TestReplyHeaderBytes(t *testing.T) {
	t.Parallel()
	storage := &scriptedStorage{attempts: map[string]int{}}
	lab := harness.CalmLab(t)
	lab.ProxyStorage(storage.intercept)
	db := lab.StartServer(nil).Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "f", []byte("data")).IsAcknowledged()
	db.Storage.Put(bucket, "big", make([]byte, db.Conn.MaxPayload()))
	for title, test := range map[string]struct {
		// request is what to send.
		request *nats.Msg
		// status is the code that must come back, and body the start of what follows the header.
		status int
		body   string
	}{
		"read":              {db.ReadRequest(bucket, "f"), harness.OK, "data"},
		"write":             {db.WriteRequest(bucket, "g", []byte("x")), harness.OK, "{"},
		"shard count":       {&nats.Msg{Subject: db.SubjectPrefix + ".config.getShardCount"}, harness.OK, "{"},
		"bad request":       {db.ReadRequest(bucket, ".."), harness.BadRequest, "{"},
		"forbidden":         {db.ReadRequest(bucket, "answer/403/AccessDenied/9/f"), harness.Forbidden, "{"},
		"not found":         {db.ReadRequest(bucket, "missing"), harness.NotFound, "{"},
		"conflict":          {db.WriteRequest(bucket, "f", nil, harness.CreateOnly()), harness.Conflict, "{"},
		"too large":         {db.ReadRequest(bucket, "big"), harness.TooLarge, "{"},
		"unexpected":        {db.ReadRequest(bucket, "answer/418/E2EStrange/9/f"), harness.InternalError, "{"},
		"not implemented":   {db.ReadRequest(bucket, "f", harness.With("type", "3")), harness.NotImplemented, "{"},
		"storage is broken": {db.ReadRequest(bucket, "answer/500/InternalError/9/f"), harness.Busy, "{"},
	} {
		headerSize, reply := db.RawRequest(test.request)
		want := fmt.Sprintf("NATS/1.0\r\nnimbusStatus: %d\r\n\r\n%s", test.status, test.body)
		if headerSize != 31 || !strings.HasPrefix(reply, want) {
			t.Errorf("%s: the reply has %d header bytes and is %q, want 31 bytes and a reply that starts with %q", title, headerSize, reply, want)
		}
	}
}

// TestRequiredHeaders covers missing, empty, unknown and misspelled headers.
func TestRequiredHeaders(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for _, header := range []string{"type", "bucketName", "fileName"} {
		t.Run("without "+header, func(t *testing.T) {
			refusedOnEveryShard(db.For(t), bucket, "f", harness.Without(header))
		})
		t.Run("empty "+header, func(t *testing.T) {
			refusedOnEveryShard(db.For(t), bucket, "f", harness.With(header, ""))
		})
	}
	for _, unknown := range []string{"4", "-1", "+1", "01", "00", "write", "1.0", "0x1", "1,0", "true", "١", "999999999999999999999"} {
		t.Run("unknown type "+unknown, func(t *testing.T) {
			db.For(t).Read(bucket, "f", harness.With("type", unknown)).FailsWith(harness.BadRequest)
		})
	}
	for right, wrong := range map[string]string{"type": "Type", "bucketName": "bucketname", "fileName": "FileName"} {
		t.Run("header names are case-sensitive: "+wrong, func(t *testing.T) {
			// The value stays valid, so only the name can be the reason.
			refusedOnEveryShard(db.For(t), bucket, "f", harness.Renamed(right, wrong))
		})
	}
	t.Run("overwrite is case-sensitive too", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "twice", []byte("1")).IsAcknowledged()
		db.Write(bucket, "twice", []byte("2"), harness.CreateOnly(), harness.Renamed("overwrite", "Overwrite")).IsAcknowledged()
	})
	t.Run("no headers at all", func(t *testing.T) {
		db := db.For(t)
		db.Send(&nats.Msg{Subject: db.ShardSubject(0), Data: []byte("x")}).FailsWith(harness.BadRequest)
	})
	db.Read(bucket, "f").FailsWith(harness.NotFound)
}

// TestShards proves that every shard answers, and that there are no others.
func TestShards(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for shard := range db.Shards {
		file := db.FileOn(shard, "shard")
		db.Write(bucket, file, []byte(file)).IsAcknowledged()
		db.Read(bucket, file).Returns([]byte(file))
	}
	db.Read(bucket, "f", harness.OnShard(db.Shards)).HasNoResponder()
	db.Read(bucket, "f", harness.OnShard(-1)).HasNoResponder()
}

// TestGetShardCountIgnoresTheRequest proves that the count is stable whatever the request carries.
func TestGetShardCountIgnoresTheRequest(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	for range 20 {
		if count := db.ShardCount(); count != db.Shards {
			t.Errorf("shard count changed from %d to %d", db.Shards, count)
		}
	}
	reply := db.Send(&nats.Msg{
		Subject: db.SubjectPrefix + ".config.getShardCount",
		Header:  nats.Header{"type": {"9"}}, Data: []byte("not json"),
	})
	if count, err := harness.ParseShardCount(reply.Body); reply.Status != harness.OK || err != nil || count != db.Shards {
		t.Errorf("getShardCount with a body and headers answered status %d and %s, want %d shards", reply.Status, harness.Preview(reply.Body), db.Shards)
	}
}

// TestRequestsWithoutReplySubject proves that fire-and-forget messages are applied when valid, and never disturb the
// server when not.
func TestRequestsWithoutReplySubject(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for _, msg := range []*nats.Msg{
		db.WriteRequest(bucket, "silent", []byte("stored")),
		db.ReadRequest(bucket, "missing"),
		db.ReadRequest(bucket, "bad", harness.Without("type")),
		db.WriteRequest(bucket, "bad", nil, harness.With("type", harness.TypeCollectionWrite)),
		{Subject: db.SubjectPrefix + ".config.getShardCount"},
	} {
		if err := db.Conn.PublishMsg(msg); err != nil {
			t.Fatal(err)
		}
	}
	harness.Eventually(t, 10*time.Second, "the silent write is stored", func() error {
		_, err := db.Storage.Get(bucket, "silent")
		return err
	})
	db.Read(bucket, "silent").Returns([]byte("stored"))
	if !db.HTTP.IsReady() {
		t.Error("the server is not ready after messages without a reply subject")
	}
}
