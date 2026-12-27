package functional

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/nats-io/nats.go"
)

// TestWriteThenRead covers the plain round trip of a point through NimbusDb and its storage.
func TestWriteThenRead(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	db.Write(bucket, "folder/hello.txt", []byte("hello")).IsAcknowledged()

	db.Read(bucket, "folder/hello.txt").Returns([]byte("hello"))
	db.Storage.Holds(bucket, harness.Point("folder/hello.txt"), []byte("hello"))
}

// TestObjectsWrittenDirectlyAreReadable proves that NimbusDb adds no format of its own.
func TestObjectsWrittenDirectlyAreReadable(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	body := harness.RandomBytes(5000)

	db.Storage.Put(bucket, harness.Point("direct.bin"), body)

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
		db.Storage.Put(bucket, harness.Point("direct"), first)
		db.Write(bucket, "direct", second, harness.CreateOnly()).FailsWith(harness.Conflict)
		db.Storage.Holds(bucket, harness.Point("direct"), first)
	})
	t.Run("false succeeds again after a delete", func(t *testing.T) {
		db := db.For(t)
		versioned := db.Storage.NewVersionedBucket()
		db.Write(versioned, "deleted", first, harness.CreateOnly()).IsAcknowledged()
		db.Storage.Remove(versioned, harness.Point("deleted"))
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

	db.LineRead(bucket, "missing").FailsWith(harness.NotFound, 0)
	db.LineRead(bucket, "missing", harness.From(7)).FailsWith(harness.NotFound, 0)
	db.LineRead(noBucket, "file").FailsWith(harness.NotFound, 0)
	db.LineWrite(noBucket, "file", []byte("x")).FailsWith(harness.NotFound)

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
		db.LineWrite(bucket, "first", []byte("in a line"), harness.Repeated("type", harness.TypeLineWrite, harness.TypeWrite)).IsStoredAt(1)
		db.LineRead(bucket, "first", harness.Repeated("type", harness.TypeLineRead, harness.TypeRead)).Holds([]byte("in a line"))
		db.Read(bucket, "first", harness.Repeated("type", harness.TypeRead, harness.TypeLineRead)).Returns([]byte("first"))
	})
	t.Run("bucketName", func(t *testing.T) {
		db := db.For(t)
		db.Read(bucket, "first", harness.Repeated("bucketName", bucket, other)).Returns([]byte("first"))
		db.Read(bucket, "first", harness.Repeated("bucketName", other, bucket)).Returns([]byte("other bucket"))
	})
	t.Run("partitionKey", func(t *testing.T) {
		db := db.For(t)
		db.Read(bucket, "", harness.Repeated("partitionKey", "first", "second")).Returns([]byte("first"))
		db.Read(bucket, "", harness.Repeated("partitionKey", "second", "first")).Returns([]byte("second"))
	})
	t.Run("overwrite", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "first", []byte("x"), harness.Repeated("overwrite", "false", "true")).FailsWith(harness.Conflict)
		db.Write(bucket, "first", []byte("new"), harness.Repeated("overwrite", "true", "false")).IsAcknowledged()
		db.Read(bucket, "first").Returns([]byte("new"))
	})
	t.Run("from and limit", func(t *testing.T) {
		db := db.For(t)
		line := harness.NumberedObjects(1, 5)
		db.Storage.PutLine(bucket, "line", 1, line...)
		request := db.LineReadRequest(bucket, "line", harness.Repeated("from", "2", "4"), harness.Repeated("limit", "3", "1"))
		db.SendLineRead(request).Holds(line[1:4]...)
	})
}

// TestUnneededPartsAreIgnored covers unknown headers, headers of other operations, and the body of a read.
func TestUnneededPartsAreIgnored(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	unknown := []harness.Option{
		harness.With("Type", "9"), harness.With("OVERWRITE", "maybe"), harness.With("traceparent", "00-ab-cd-01"),
		harness.With("nimbusStatus", "500"),
		// These sound as if they could choose an object or a shard. Only the key does.
		harness.With("fileName", "other"), harness.With("shardId", "0"), harness.With("Nats-Partition", "0"),
	}
	db.Write(bucket, "f", []byte("x"), unknown...).IsAcknowledged()
	db.Read(bucket, "f", unknown...).Returns([]byte("x"))
	db.LineWrite(bucket, "f", []byte("y"), unknown...).IsStoredAt(1)
	db.LineRead(bucket, "f", unknown...).Holds([]byte("y")).EndsWith(2, true)

	// Every operation looks only at its own headers.
	page := []harness.Option{harness.With("from", "0"), harness.With("limit", "many")}
	db.Write(bucket, "f", []byte("x"), page...).IsAcknowledged()
	db.Read(bucket, "f", page...).Returns([]byte("x"))
	db.LineWrite(bucket, "f", []byte("z"), append(page, harness.Overwrite("maybe"))...).IsStoredAt(2)
	db.LineRead(bucket, "f", harness.Overwrite("maybe")).Holds([]byte("y"), []byte("z")).EndsWith(3, true)

	read := db.ReadRequest(bucket, "f")
	read.Data = []byte("ignore me")
	db.Send(read).Returns([]byte("x"))
	lineRead := db.LineReadRequest(bucket, "f")
	lineRead.Data = []byte("ignore me")
	db.SendLineRead(lineRead).Holds([]byte("y"), []byte("z")).EndsWith(3, true)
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
		"type":             db.Read(bucket, "f", harness.With("type", marker)).FailsWith(harness.BadRequest),
		"overwrite":        db.Write(bucket, "f", nil, harness.Overwrite(marker)).FailsWith(harness.BadRequest),
		"invalid bucket":   db.Read(marker+"_", "f").FailsWith(harness.BadRequest),
		"missing bucket":   db.Read("nimbus-"+marker, "f").FailsWith(harness.NotFound),
		"invalid file":     db.Read(bucket, marker+"//").FailsWith(harness.BadRequest),
		"file for storage": db.Read(bucket, marker+strings.Repeat("s", 255)).FailsWith(harness.BadRequest),
		"missing file":     db.Read(bucket, "no-"+marker).FailsWith(harness.NotFound),
		"existing file":    db.Write(bucket, marker, nil, harness.CreateOnly()).FailsWith(harness.Conflict),
		"wrong shard":      db.Read(bucket, marker, harness.OnWrongShard()).FailsWith(harness.BadRequest),
		"missing line":     db.Read(bucket, "no-"+marker, harness.With("type", harness.TypeLineRead)).FailsWith(harness.NotFound),
		"from":             db.Read(bucket, "f", harness.With("type", harness.TypeLineRead), harness.With("from", marker)).FailsWith(harness.BadRequest),
		"limit":            db.Read(bucket, "f", harness.With("type", harness.TypeLineRead), harness.With("limit", marker)).FailsWith(harness.BadRequest),
		"line and bucket":  db.LineWrite("nimbus-"+marker, "f", nil).FailsWith(harness.NotFound),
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
	db.Storage.Put(bucket, harness.Point("big"), make([]byte, db.Conn.MaxPayload()))
	db.LineWrite(bucket, "line", []byte("data")).IsStoredAt(1)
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
		"line write":        {db.LineWriteRequest(bucket, "f", []byte("x")), harness.OK, "{"},
		"line too large":    {db.LineWriteRequest(bucket, "f", make([]byte, db.LargestLineWrite()+1)), harness.TooLarge, "{"},
		"no line":           {db.LineReadRequest(bucket, "missing"), harness.NotFound, "{"},
		"end of a line":     {db.LineReadRequest(bucket, "line", harness.From(9)), harness.OK, "{"},
		"storage is broken": {db.ReadRequest(bucket, "answer/500/InternalError/9/f"), harness.Busy, "{"},
	} {
		headerSize, reply := db.RawRequest(test.request)
		want := fmt.Sprintf("NATS/1.0\r\nnimbusStatus: %d\r\n\r\n%s", test.status, test.body)
		if headerSize != 31 || !strings.HasPrefix(reply, want) {
			t.Errorf("%s: the reply has %d header bytes and is %q, want 31 bytes and a reply that starts with %q", title, headerSize, reply, want)
		}
	}
	// An object of a line is the only message with a second header. The order of the two is free.
	_, object := db.RawRequest(db.LineReadRequest(bucket, "line"))
	first, second := "nimbusStatus: 200\r\n", "nimbusPosition: 1\r\n"
	if object != "NATS/1.0\r\n"+first+second+"\r\ndata" && object != "NATS/1.0\r\n"+second+first+"\r\ndata" {
		t.Errorf("the message with an object of a line is %q", object)
	}
}

// TestRequiredHeaders covers missing, empty, unknown and misspelled headers.
func TestRequiredHeaders(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for _, header := range []string{"type", "bucketName", "partitionKey"} {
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
	for right, wrong := range map[string]string{"type": "Type", "bucketName": "bucketname", "partitionKey": "PartitionKey"} {
		t.Run("header names are case-sensitive: "+wrong, func(t *testing.T) {
			// The value stays valid, so only the name can be the reason.
			refusedOnEveryShard(db.For(t), bucket, "f", harness.Renamed(right, wrong))
		})
	}
	t.Run("only the old header fileName", func(t *testing.T) {
		// The key had this header before. There is no second name for it, so the request has no key.
		refusedOnEveryShard(db.For(t), bucket, "f", harness.Renamed("partitionKey", "fileName"))
	})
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
		key := db.KeyOn(shard, "shard")
		db.Write(bucket, key, []byte(key)).IsAcknowledged()
		db.Read(bucket, key).Returns([]byte(key))
		db.LineWrite(bucket, key, []byte(key)).IsStoredAt(1)
		db.LineRead(bucket, key).Holds([]byte(key)).EndsWith(2, true)
	}
	db.LineWrite(bucket, "f", []byte("x"), harness.OnShard(db.Shards)).HasNoResponder()
	db.LineRead(bucket, "f", harness.OnShard(db.Shards)).HasNoResponder()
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
		db.LineReadRequest(bucket, "missing"),
		db.LineWriteRequest(bucket, "silent", []byte("in a line")),
		{Subject: db.SubjectPrefix + ".config.getShardCount"},
	} {
		if err := db.Conn.PublishMsg(msg); err != nil {
			t.Fatal(err)
		}
	}
	harness.Eventually(t, 10*time.Second, "the silent write is stored", func() error {
		_, pointErr := db.Storage.Get(bucket, harness.Point("silent"))
		_, lineErr := db.Storage.Get(bucket, harness.LineFile("silent", 1))
		return errors.Join(pointErr, lineErr)
	})
	db.Read(bucket, "silent").Returns([]byte("stored"))
	if !db.HTTP.IsReady() {
		t.Error("the server is not ready after messages without a reply subject")
	}
}
