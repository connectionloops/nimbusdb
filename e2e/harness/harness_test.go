package harness

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	storage := lab.ConnectStorage()
	storage.Bucket = lab.NewBucket()
	storage.Put("a/b.txt", []byte("hello"))
	storage.Holds("a/b.txt", []byte("hello"))
	lab.NATS.Stop()
	lab.NATS.Start()
	lab.WaitForNATS()
	lab.Storage.Pause()
	lab.Storage.Unpause()
	lab.WaitForStorage()
	storage.Holds("a/b.txt", []byte("hello"))
}

// TestShardOf checks the shards of the tests against the reference library, because all requests depend on them.
func TestShardOf(t *testing.T) {
	for _, vector := range ShardVectors {
		if vector.Hash%16 != uint64(vector.Mod16) || vector.Hash%10 != uint64(vector.Mod10) || vector.Hash%256 != uint64(vector.Mod256) {
			t.Errorf("the vector of %q contradicts itself, it was copied wrongly", vector.Key)
		}
		for shards, want := range map[int]int{16: vector.Mod16, 10: vector.Mod10, 256: vector.Mod256} {
			for _, key := range []string{vector.Key, "/" + vector.Key} {
				if got := ShardOf(key, shards); got != want {
					t.Errorf("%q belongs to shard %d of %d, got %d", key, want, shards, got)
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
		used[db.ReadRequest(strconv.Itoa(i)).Subject] = true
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
		"another key":     {[]Option{With("partitionKey", "42")}, 1},
		"first of two":    {[]Option{Repeated("partitionKey", "42", "a")}, 1},
		"without a key":   {[]Option{Without("partitionKey")}, 5},
		"misspelled name": {[]Option{Renamed("partitionKey", "partitionkey")}, 5},
		"chosen shard":    {[]Option{OnShard(77)}, 77},
		"wrong shard":     {[]Option{OnWrongShard()}, 6},
	} {
		if msg := db.WriteRequest("visits/42", nil, test.options...); msg.Subject != db.ShardSubject(test.shard) {
			t.Errorf("%s: the request goes to %s, want shard %d", title, msg.Subject, test.shard)
		}
	}
	if key := db.KeyOn(3, "f"); ShardOf(key, db.Shards) != 3 {
		t.Errorf("%s does not belong to shard 3", key)
	}
}

// TestKeysOfARange covers the prefix of a client: it is in every request, behind the one slash that may come first, and the
// shard is that of the complete key. Options still send exactly what they say.
func TestKeysOfARange(t *testing.T) {
	db := &DB{Endpoints: Endpoints{SubjectPrefix: "p"}, Shards: 10, prefix: "range/"}
	for title, test := range map[string]struct {
		// msg is the request, and want the key in it.
		msg  *nats.Msg
		want string
	}{
		"write":        {db.WriteRequest("a", nil), "range/a"},
		"read":         {db.ReadRequest("/a"), "/range/a"},
		"line write":   {db.LineWriteRequest("a/b", nil), "range/a/b"},
		"line read":    {db.LineReadRequest(db.KeyOn(3, "f")), db.Key(db.KeyOn(3, "f"))},
		"by an option": {db.ReadRequest("a", With("partitionKey", "b")), "b"},
	} {
		if got := test.msg.Header["partitionKey"][0]; got != test.want || test.msg.Subject != db.ShardSubject(ShardOf(test.want, db.Shards)) {
			t.Errorf("%s: the key %q goes to %s, want %q on its own shard", title, got, test.msg.Subject, test.want)
		}
	}
	if shard := ShardOf(db.Key(db.KeyOn(3, "f")), db.Shards); shard != 3 {
		t.Errorf("a key for shard 3 belongs to shard %d", shard)
	}
}

// object is a message with an object of a line.
func object(position, body string) *nats.Msg {
	return &nats.Msg{Header: nats.Header{StatusHeader: {"200"}, PositionHeader: {position}}, Data: []byte(body)}
}

// last is the last message of a page.
func last(status, body string) *nats.Msg {
	return &nats.Msg{Header: nats.Header{StatusHeader: {status}}, Data: []byte(body)}
}

// TestPageRulesAreStrict feeds whole pages to the check that every line read passes. Those that break a rule must be refused,
// and valid ones that differ from what today's server sends must not.
func TestPageRulesAreStrict(t *testing.T) {
	const end, more = `{"error":"","status":200,"next":3,"end":true}`, `{"error":"","status":200,"next":3,"end":false}`
	const large = MaxPageBytes / 2
	for title, test := range map[string]struct {
		// from and limit are the headers of the request.
		from, limit int
		// messages are the answer.
		messages []*nats.Msg
		// good says whether every rule holds.
		good bool
	}{
		"to the end":                 {1, 1000, []*nats.Msg{object("1", "a"), object("2", ""), last("200", end)}, true},
		"to the limit":               {1, 2, []*nats.Msg{object("1", "a"), object("2", "b"), last("200", more)}, true},
		"other order and spaces":     {2, 9, []*nats.Msg{object("2", "a"), last("200", "{ \"end\": true, \"next\": 3,\n\"status\": 200, \"error\": \"\" }")}, true},
		"behind the end":             {9, 9, []*nats.Msg{last("200", end)}, true},
		"refused":                    {1, 9, []*nats.Msg{last("404", `{"error":"no such line","status":404}`)}, true},
		"failed in the middle":       {2, 9, []*nats.Msg{object("2", "a"), last("503", `{"error":"busy","status":503,"next":3,"end":false}`)}, true},
		"8 MiB reached":              {1, 9, []*nats.Msg{object("1", strings.Repeat("a", large)), object("2", strings.Repeat("a", large)), last("200", more)}, true},
		"8 MiB passed":               {1, 9, []*nats.Msg{object("1", strings.Repeat("a", large)), object("2", strings.Repeat("a", large)), object("3", "a")}, false},
		"gap":                        {1, 9, []*nats.Msg{object("1", "a"), object("3", "b")}, false},
		"repeated":                   {1, 9, []*nats.Msg{object("1", "a"), object("1", "a")}, false},
		"wrong start":                {2, 9, []*nats.Msg{object("1", "a")}, false},
		"more than the limit":        {1, 1, []*nats.Msg{object("1", "a"), object("2", "b")}, false},
		"wrong next":                 {1, 9, []*nats.Msg{object("1", "a"), last("200", end)}, false},
		"empty but not at the end":   {3, 9, []*nats.Msg{last("200", more)}, false},
		"next behind from":           {2, 9, []*nats.Msg{last("200", end)}, false},
		"without next":               {1, 9, []*nats.Msg{last("200", `{"error":"","status":200}`)}, false},
		"with a text":                {1, 9, []*nats.Msg{object("1", "a"), object("2", "a"), last("200", `{"error":"x","status":200,"next":3,"end":true}`)}, false},
		"end is no boolean":          {1, 9, []*nats.Msg{object("1", "a"), object("2", "a"), last("200", `{"error":"","status":200,"next":3,"end":"true"}`)}, false},
		"end is null":                {1, 9, []*nats.Msg{object("1", "a"), object("2", "a"), last("200", `{"error":"","status":200,"next":3,"end":null}`)}, false},
		"next is a text":             {1, 9, []*nats.Msg{object("1", "a"), object("2", "a"), last("200", `{"error":"","status":200,"next":"3","end":true}`)}, false},
		"unknown key":                {1, 9, []*nats.Msg{object("1", "a"), object("2", "a"), last("200", `{"error":"","status":200,"next":3,"end":true,"last":2}`)}, false},
		"refused with next":          {1, 9, []*nats.Msg{last("404", `{"error":"no such line","status":404,"next":1,"end":false}`)}, false},
		"failed later without next":  {1, 9, []*nats.Msg{object("1", "a"), last("503", `{"error":"busy","status":503}`)}, false},
		"failed at the end":          {2, 9, []*nats.Msg{object("2", "a"), last("503", `{"error":"busy","status":503,"next":3,"end":true}`)}, false},
		"failure without a text":     {2, 9, []*nats.Msg{object("2", "a"), last("503", `{"error":"","status":503,"next":3,"end":false}`)}, false},
		"failure leaks an address":   {2, 9, []*nats.Msg{object("2", "a"), last("503", `{"error":"at 10.0.0.1","status":503,"next":3,"end":false}`)}, false},
		"position with a zero":       {1, 9, []*nats.Msg{object("01", "a")}, false},
		"position 0":                 {1, 9, []*nats.Msg{object("0", "a")}, false},
		"object with another status": {1, 9, []*nats.Msg{{Header: nats.Header{StatusHeader: {"404"}, PositionHeader: {"1"}}}}, false},
		"object with a third header": {1, 9, []*nats.Msg{{Header: nats.Header{StatusHeader: {"200"}, PositionHeader: {"1"}, "x": {"y"}}}}, false},
		"object without a status":    {1, 9, []*nats.Msg{{Header: nats.Header{PositionHeader: {"1"}}}}, false},
	} {
		rules := NewPageRules((&DB{Shards: 1}).LineReadRequest("f", From(test.from), Limit(test.limit)))
		var err error
		for i, msg := range test.messages {
			var complete bool
			if _, complete, err = rules.Check(msg); err != nil {
				break
			}
			if isLast := msg.Header[PositionHeader] == nil; complete != isLast {
				t.Errorf("%s: message %d is judged to be the last one: %v", title, i+1, complete)
			}
		}
		if (err == nil) != test.good {
			t.Errorf("%s: judged as %v", title, err)
		}
	}
}

// TestLineWriteBodyIsStrict does the same for the answer to a line write.
func TestLineWriteBodyIsStrict(t *testing.T) {
	if position, err := ParseLineWriteBody([]byte(`{"error":"","status":200,"position":12}`)); position != 12 || err != nil {
		t.Errorf("a valid body gives %d and %v", position, err)
	}
	for _, body := range []string{
		``, `{"error":"","status":200}`, `{"error":"","status":200,"position":0}`, `{"error":"","status":200,"position":-1}`,
		`{"error":"","status":200,"position":"1"}`, `{"error":"","status":200,"position":1.0}`, `{"error":"","status":200,"position":null}`,
		`{"error":"x","status":200,"position":1}`, `{"error":"","status":201,"position":1}`, `{"error":"","status":200,"position":1,"end":true}`,
	} {
		if _, err := ParseLineWriteBody([]byte(body)); err == nil {
			t.Errorf("%s is accepted", body)
		}
	}
}

// TestLayout pins the paths of the documentation.
func TestLayout(t *testing.T) {
	for got, want := range map[string]string{
		Point("/a/b"): "a/b/0.bin", LineFile("a/b", 1): "a/b/0000000001.bin", LineFile("/a", 1234567890): "a/1234567890.bin", Manifest("a"): "a/manifest.json",
	} {
		if got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	if last, err := ParseManifest(ManifestContent(64)); last != 64 || err != nil {
		t.Errorf("the manifest of the tests is read as %d and %v", last, err)
	}
	for _, content := range []string{``, `{}`, `{"format":2,"last":64}`, `{"format":1}`, `{"format":1,"last":0}`, `{"format":1,"last":64,"x":1}`} {
		if _, err := ParseManifest([]byte(content)); err == nil {
			t.Errorf("the manifest %s is accepted", content)
		}
	}
}

// TestGateTreatsRequests sends requests through a gate to a storage that only counts them.
func TestGateTreatsRequests(t *testing.T) {
	stored := 0
	storage := func(answer http.ResponseWriter, _ *http.Request) { stored++; answer.WriteHeader(http.StatusOK) }
	gate := &Gate{passed: map[string]int{}}
	send := func(method, key string) int {
		answer := httptest.NewRecorder()
		gate.intercept(answer, httptest.NewRequest(method, "/bucket/"+key, strings.NewReader("body")), storage)
		return answer.Code
	}
	gate.Treat("PUT", "f/0*", 2, Answer(http.StatusTeapot, "x"))
	gate.Treat("PUT", "g", 1, Repeat())
	for i, step := range []struct {
		// method and key are the request.
		method, key string
		// status is the answer, and stored how many requests the storage has seen by then.
		status, stored int
	}{
		{"PUT", "f/1", http.StatusOK, 1}, {"GET", "f/01", http.StatusOK, 2},
		{"PUT", "f/01", http.StatusTeapot, 2}, {"PUT", "f/02", http.StatusTeapot, 2}, {"PUT", "f/03", http.StatusOK, 3},
		{"PUT", "g", http.StatusOK, 5}, {"PUT", "g", http.StatusOK, 6},
	} {
		if status := send(step.method, step.key); status != step.status || stored != step.stored {
			t.Errorf("step %d: status %d and %d requests at the storage, want %d and %d", i+1, status, stored, step.status, step.stored)
		}
	}
	if arrived, passed := gate.Arrived("PUT", "f/0*"), gate.Passed("PUT", "f/03"); arrived != 3 || passed != 1 {
		t.Errorf("%d requests have arrived and %d passed, want 3 and 1", arrived, passed)
	}
}
