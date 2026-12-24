package harness

import (
	"testing"

	"github.com/nats-io/nats.go"
)

// TestParseReplyIsStrict feeds replies that break one rule each to the check that every suite relies on.
func TestParseReplyIsStrict(t *testing.T) {
	request := &nats.Msg{Header: nats.Header{"fileName": {"see http://10.0.0.1:9000/minio"}, "type": {"."}}}
	status := func(code string) nats.Header { return nats.Header{StatusHeader: {code}} }
	for title, reply := range map[string]struct {
		msg   nats.Msg
		valid bool
	}{
		"success":            {nats.Msg{Header: status("200"), Data: []byte("http://10.0.0.1")}, true},
		"failure":            {nats.Msg{Header: status("404"), Data: []byte(`{"error":"object not found","status":404}`)}, true},
		"repeats the client": {nats.Msg{Header: status("400"), Data: []byte(`{"error":"bad name see http://10.0.0.1:9000/minio","status":400}`)}, true},
		"leaks an address":   {nats.Msg{Header: status("503"), Data: []byte(`{"error":"dial 10.0.0.2:9000","status":503}`)}, false},
		"no header":          {nats.Msg{Data: []byte("x")}, false},
		"second header":      {nats.Msg{Header: nats.Header{StatusHeader: {"200"}, "nimbusServer": {"x"}}}, false},
		"second status":      {nats.Msg{Header: nats.Header{StatusHeader: {"200", "200"}}}, false},
		"unknown code":       {nats.Msg{Header: status("418")}, false},
		"other code in body": {nats.Msg{Header: status("404"), Data: []byte(`{"error":"x","status":400}`)}, false},
		"empty text":         {nats.Msg{Header: status("404"), Data: []byte(`{"error":"","status":404}`)}, false},
	} {
		if _, err := ParseReply(request, &reply.msg); (err == nil) != reply.valid {
			t.Errorf("%s: got error %v, want valid %v", title, err, reply.valid)
		}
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
