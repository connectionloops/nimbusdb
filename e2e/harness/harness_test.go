package harness

import (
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
