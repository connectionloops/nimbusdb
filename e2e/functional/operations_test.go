package functional

import (
	"fmt"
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

	db.Write(bucket, "folder/hello.txt", []byte("hello")).Succeeds()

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
		db.Write(bucket, "default", first).Succeeds()
		db.Write(bucket, "default", second).Succeeds()
		db.Read(bucket, "default").Returns(second)
	})
	t.Run("true replaces", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "true", first, harness.Overwrite("true")).Succeeds()
		db.Write(bucket, "true", second, harness.Overwrite("true")).Succeeds()
		db.Read(bucket, "true").Returns(second)
	})
	t.Run("false keeps the first", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "false", first, harness.CreateOnly()).Succeeds()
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
		db.Write(versioned, "deleted", first, harness.CreateOnly()).Succeeds()
		db.Storage.Remove(versioned, "deleted")
		db.Read(versioned, "deleted").FailsWith(harness.NotFound)
		db.Write(versioned, "deleted", second, harness.CreateOnly()).Succeeds()
		db.Read(versioned, "deleted").Returns(second)
	})
	for _, value := range []string{"maybe", "yes", "2", "-1", "truefalse", "null"} {
		t.Run("invalid "+value, func(t *testing.T) {
			db := db.For(t)
			db.Write(bucket, "invalid", first, harness.Overwrite(value)).FailsWith(harness.BadRequest)
			db.Read(bucket, "invalid").FailsWith(harness.NotFound)
		})
	}
	t.Run("ignored on reads", func(t *testing.T) {
		db := db.For(t)
		db.Write(bucket, "read", first).Succeeds()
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

	db.Write(bucket, "folder/file", []byte("x")).Succeeds()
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
		db.Write(bucket, file, []byte(text)).Succeeds()
		db.Read(bucket, file).Returns([]byte(text))
	}
	failure := db.Read(bucket, "missing").FailsWith(harness.NotFound)
	db.Write(bucket, "failure", failure.Body).Succeeds()
	db.Read(bucket, "failure").Returns(failure.Body)
}

// TestCollectionOperationsAreNotImplemented covers 501.
func TestCollectionOperationsAreNotImplemented(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	db.Write(bucket, "c", []byte("x"), harness.With("type", harness.TypeCollectionWrite)).FailsWith(harness.NotImplemented)
	db.Read(bucket, "c", harness.With("type", harness.TypeCollectionRead)).FailsWith(harness.NotImplemented)
	db.Read(bucket, "c").FailsWith(harness.NotFound)
}

// TestRequiredHeaders covers missing, empty, unknown and misspelled headers.
func TestRequiredHeaders(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for _, header := range []string{"type", "bucketName", "fileName"} {
		t.Run("write without "+header, func(t *testing.T) {
			db.For(t).Write(bucket, "f", nil, harness.Without(header)).FailsWith(harness.BadRequest)
		})
		t.Run("read without "+header, func(t *testing.T) {
			db.For(t).Read(bucket, "f", harness.Without(header)).FailsWith(harness.BadRequest)
		})
		t.Run("empty "+header, func(t *testing.T) {
			db.For(t).Read(bucket, "f", harness.With(header, "")).FailsWith(harness.BadRequest)
		})
	}
	for _, unknown := range []string{"4", "-1", "write", "1.0", "0x1", "999999999999999999999"} {
		t.Run("unknown type "+unknown, func(t *testing.T) {
			db.For(t).Read(bucket, "f", harness.With("type", unknown)).FailsWith(harness.BadRequest)
		})
	}
	for right, wrong := range map[string]string{"type": "Type", "bucketName": "bucketname", "fileName": "FileName"} {
		t.Run("header names are case-sensitive: "+wrong, func(t *testing.T) {
			db.For(t).Read(bucket, "f", harness.Without(right), harness.With(wrong, "1")).FailsWith(harness.BadRequest)
		})
	}
	t.Run("no headers at all", func(t *testing.T) {
		db := db.For(t)
		db.Send(&nats.Msg{Subject: db.ShardSubject(0), Data: []byte("x")}).FailsWith(harness.BadRequest)
	})
	db.Read(bucket, "f").FailsWith(harness.NotFound)
}

// TestShards proves that every shard answers, that all shards see the same data, and that there are no others.
func TestShards(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()

	for shard := range db.Shards {
		file := fmt.Sprintf("shard-%d", shard)
		db.Write(bucket, file, []byte(file), harness.OnShard(shard)).Succeeds()
		db.Read(bucket, file, harness.OnShard(shard)).Returns([]byte(file))
		db.Read(bucket, file, harness.OnShard(db.Shards-1-shard)).Returns([]byte(file))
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
	if want := fmt.Sprintf(`{"shardCount":%d}`, db.Shards); string(reply.Body) != want {
		t.Errorf("getShardCount with a body and headers answered %s, want %s", harness.Preview(reply.Body), want)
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
