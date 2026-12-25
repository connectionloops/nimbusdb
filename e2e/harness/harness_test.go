package harness

import (
	"strconv"
	"testing"

	"github.com/nats-io/nats.go"
)

// TestParseReplyIsStrict feeds replies that break one rule each to the check that every suite relies on, and valid ones
// that differ from those of today's server.
func TestParseReplyIsStrict(t *testing.T) {
	reply := func(status, body string) nats.Msg {
		return nats.Msg{Header: nats.Header{StatusHeader: {status}}, Data: []byte(body)}
	}
	for title, msg := range map[string]nats.Msg{
		"success with any data":   reply("200", "http://10.0.0.1"),
		"failure":                 reply("404", `{"error":"object not found","status":404}`),
		"other order and spaces":  reply("404", "{ \"status\": 404,\n\"error\": \"object not found\" }\n"),
		"words of library errors": reply("503", `{"error":"lookup of the MinIO object: timeout, connection refused, unexpected EOF","status":503}`),
	} {
		if _, err := ParseReply(&msg); err != nil {
			t.Errorf("%s: refused with %v", title, err)
		}
	}
	for title, msg := range map[string]nats.Msg{
		"no header":            {Data: []byte("x")},
		"second header":        {Header: nats.Header{StatusHeader: {"200"}, "nimbusServer": {"x"}}},
		"second status":        {Header: nats.Header{StatusHeader: {"200", "200"}}},
		"other header name":    {Header: nats.Header{"Nimbusstatus": {"200"}}},
		"unknown code":         reply("418", `{"error":"x","status":418}`),
		"sign":                 reply("+400", `{"error":"x","status":400}`),
		"space":                reply(" 400", `{"error":"x","status":400}`),
		"leading zero":         reply("0400", `{"error":"x","status":400}`),
		"other code in body":   reply("404", `{"error":"x","status":400}`),
		"other case":           reply("404", `{"STATUS":404,"Error":"x"}`),
		"status as text":       reply("404", `{"error":"x","status":"404"}`),
		"status as decimal":    reply("404", `{"error":"x","status":404.0}`),
		"error is null":        reply("404", `{"error":null,"status":404}`),
		"error is a number":    reply("404", `{"error":1,"status":404}`),
		"no error":             reply("404", `{"status":404}`),
		"unknown key":          reply("404", `{"error":"x","status":404,"code":1}`),
		"repeated key":         reply("404", `{"error":"x","error":"x","status":404}`),
		"something behind":     reply("404", `{"error":"x","status":404}{}`),
		"not closed":           reply("404", `{"error":"x","status":404`),
		"no object":            reply("404", `["error","status"]`),
		"no JSON":              reply("404", `not found`),
		"no UTF-8":             reply("404", "{\"error\":\"\xff\",\"status\":404}"),
		"empty text":           reply("404", `{"error":"","status":404}`),
		"blank text":           reply("404", `{"error":" ","status":404}`),
		"leaks an address":     reply("503", `{"error":"cannot reach 10.0.0.2","status":503}`),
		"leaks an IPv6 socket": reply("503", `{"error":"cannot reach [fd00::2]:9000","status":503}`),
		"leaks a host":         reply("503", `{"error":"cannot reach storage:9000","status":503}`),
		"leaks a URL":          reply("503", `{"error":"see s3://data","status":503}`),
		"leaks a stack frame":  reply("500", `{"error":"failed at main.rs:12","status":500}`),
		"leaks the login":      reply("403", `{"error":"lab-admin may not do this","status":403}`),
		"repeats the bucket":   reply("404", `{"error":"no bucket nimbus-e2e-1234","status":404}`),
	} {
		if _, err := ParseReply(&msg); err == nil {
			t.Errorf("%s: accepted", title)
		}
	}
}

// TestShardCountBodyIsStrict does the same for the third kind of body.
func TestShardCountBodyIsStrict(t *testing.T) {
	if count, err := ParseShardCount([]byte(`{"shardCount": 16}`)); count != 16 || err != nil {
		t.Errorf("a valid body gives %d and %v", count, err)
	}
	for _, body := range []string{
		``, `16`, `{}`, `{"shardcount":16}`, `{"shardCount":"16"}`, `{"shardCount":0}`, `{"shardCount":16.0}`, `{"shardCount":16,"x":1}`,
	} {
		if _, err := ParseShardCount([]byte(body)); err == nil {
			t.Errorf("%s is accepted", body)
		}
	}
}

// TestSameImage covers both ways in which the engines print an id.
func TestSameImage(t *testing.T) {
	if !sameImage("sha256:ab", "ab") || !sameImage("ab", "ab") || sameImage("sha256:ab", "ac") {
		t.Error("image ids are compared wrongly")
	}
}

// TestLabServesNATSAndStorage proves that a lab is usable before any server test relies on it.
func TestLabServesNATSAndStorage(t *testing.T) {
	lab := NewLab(t)
	storage := newStorage(t, lab.endpoints)
	bucket := storage.NewBucket()
	storage.Put(bucket, "a/b.txt", []byte("hello"))
	storage.Holds(bucket, "a/b.txt", []byte("hello"))
	lab.NATS.Stop()
	lab.NATS.Start()
	lab.WaitForNATS()
	lab.Storage.Pause()
	lab.Storage.Unpause()
	lab.WaitForStorage()
	storage.Holds(bucket, "a/b.txt", []byte("hello"))
}

// TestShardOf checks the shards of the tests against the reference library, because all requests depend on them.
func TestShardOf(t *testing.T) {
	for _, vector := range ShardVectors {
		if vector.Hash%16 != uint64(vector.Mod16) || vector.Hash%10 != uint64(vector.Mod10) || vector.Hash%256 != uint64(vector.Mod256) {
			t.Errorf("the vector of %q contradicts itself, it was copied wrongly", vector.File)
		}
		for shards, want := range map[int]int{16: vector.Mod16, 10: vector.Mod10, 256: vector.Mod256} {
			for _, file := range []string{vector.File, "/" + vector.File} {
				if got := ShardOf(file, shards); got != want {
					t.Errorf("%q belongs to shard %d of %d, got %d", file, want, shards, got)
				}
			}
		}
	}
	if ShardOf("//visits/42", 256) == ShardOf("visits/42", 256) {
		t.Error("only one leading slash may be removed")
	}
}

// TestRequestsGoToTheirShard covers the default and the options that choose a shard.
func TestRequestsGoToTheirShard(t *testing.T) {
	db := &DB{Endpoints: Endpoints{SubjectPrefix: "p"}, Shards: 10}
	used := map[string]bool{}
	for i := range 200 {
		used[db.ReadRequest("bucket", strconv.Itoa(i)).Subject] = true
	}
	if len(used) != db.Shards {
		t.Errorf("200 objects use only %d of %d shards", len(used), db.Shards)
	}
	for title, test := range map[string]struct {
		// options change a request for visits/42.
		options []Option
		// shard is where it must go.
		shard int
	}{
		"plain":           {nil, 5},
		"another file":    {[]Option{With("fileName", "42")}, 1},
		"first of two":    {[]Option{Repeated("fileName", "42", "a")}, 1},
		"without a name":  {[]Option{Without("fileName")}, 5},
		"misspelled name": {[]Option{Renamed("fileName", "filename")}, 5},
		"chosen shard":    {[]Option{OnShard(77)}, 77},
		"wrong shard":     {[]Option{OnWrongShard()}, 6},
	} {
		if msg := db.WriteRequest("bucket", "visits/42", nil, test.options...); msg.Subject != db.ShardSubject(test.shard) {
			t.Errorf("%s: the request goes to %s, want shard %d", title, msg.Subject, test.shard)
		}
	}
	if file := db.FileOn(3, "f"); ShardOf(file, db.Shards) != 3 {
		t.Errorf("%s does not belong to shard 3", file)
	}
}
