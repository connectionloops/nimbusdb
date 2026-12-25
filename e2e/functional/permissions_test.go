package functional

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

// TestLeastNATSPermissions proves that NimbusDb needs exactly its documented subjects and queue groups, and publishes
// nothing but replies to inboxes. NATS itself enforces this. A server that could not hear all of its requests must not pretend
// to work, so with fewer permissions it does not start.
func TestLeastNATSPermissions(t *testing.T) {
	t.Parallel()
	// The passwords are the user names.
	allowed := map[string]string{
		"complete":  `"nimbus.config.getShardCount common_config_qg", "nimbus.shards.*.op shard-owners"`,
		"no-shards": `"nimbus.config.getShardCount"`,
		"no-config": `"nimbus.shards.*.op"`,
		"two-only":  `"nimbus.config.getShardCount", "nimbus.shards.0.op", "nimbus.shards.1.op"`,
	}
	users := "{ user: tester, password: tester }\n"
	for user, subscribe := range allowed {
		users += fmt.Sprintf(`{ user: %s, password: %s, permissions: {
			subscribe: { allow: [%s] }, publish: { allow: ["_INBOX.>"] } } }`+"\n", user, user, subscribe)
	}
	lab := harness.NewSecuredLab(t, harness.NATSAccess{
		Login: "tester:tester", Config: "port: 4222\nauthorization { users = [\n" + users + "] }\n",
	})
	login := func(user string) string { return fmt.Sprintf("nats://%s:%s@nats:4222", user, user) }

	server := lab.StartServer(harness.Env{"NATS_URL": login("complete")})
	db := server.Connect()
	bucket := db.NewBucket()
	for shard := range db.Shards {
		file := db.FileOn(shard, "f")
		db.Write(bucket, file, []byte("allowed")).IsAcknowledged()
		db.Read(bucket, file).Returns([]byte("allowed"))
		db.LineWrite(bucket, file, []byte("allowed")).IsStoredAt(1)
	}
	line := harness.NumberedObjects(1, harness.MaxPageObjects)
	db.Storage.PutLine(bucket, "longest-page", 1, line...)
	db.LineRead(bucket, "longest-page").Holds(line...)
	for _, user := range []string{"no-shards", "no-config", "two-only"} {
		t.Run(user, func(t *testing.T) {
			server.Refuses(t, harness.Launch{Env: harness.Env{"NATS_URL": login(user), "NATS_SUBJECT_PREFIX": "nimbus"}})
		})
	}
}

// TestReplySubjectOutsideTheInboxes sends requests whose reply subject is no inbox, among them one that is a request subject
// of the server itself. NATS must refuse the replies, so that no client can make the server publish wherever it likes. The
// server reports it, and nothing else suffers.
func TestReplySubjectOutsideTheInboxes(t *testing.T) {
	t.Parallel()
	lab := harness.NewSecuredLab(t, harness.NATSAccess{
		Login: "tester:tester",
		Config: `port: 4222
authorization { users = [ { user: tester, password: tester }, { user: server, password: server, permissions: {
	subscribe: "nimbus.>", publish: { allow: ["_INBOX.>"] } } } ] }
`,
	})
	db := lab.StartServer(harness.Env{"NATS_URL": "nats://server:server@nats:4222"}).Connect()
	bucket := db.NewBucket()
	db.LineWrite(bucket, "line", []byte("object")).IsStoredAt(1)

	const own, other = "nimbus.config.elsewhere", "elsewhere"
	var listeners []*nats.Subscription
	for _, subject := range []string{own, other} {
		listener, err := db.Conn.SubscribeSync(subject)
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, listener)
	}
	refusals := 0
	for _, reply := range []string{own, other} {
		for _, msg := range []*nats.Msg{
			db.WriteRequest(bucket, "point", []byte("stored")),
			db.ReadRequest(bucket, "point"),
			db.ReadRequest(bucket, "bad", harness.Without("type")),
			db.LineReadRequest(bucket, "line"),
			db.LineWriteRequest(bucket, "other line", []byte("stored")),
			{Subject: db.SubjectPrefix + ".config.getShardCount"},
		} {
			msg.Reply = reply
			if err := db.Conn.PublishMsg(msg); err != nil {
				t.Fatal(err)
			}
			refusals++
		}
		// A line read has two answers, the object and the last message.
		refusals++
	}
	db.HTTP.WaitForMetrics("the forbidden replies are counted", func(metrics harness.Metrics) error {
		if refused := metrics.Value(harness.ReplyPermissionErrors, nil); refused < float64(refusals) {
			return fmt.Errorf("%v permission errors, want %d", refused, refusals)
		}
		return nil
	})
	for _, listener := range listeners {
		// This message comes last, so everything that the server has sent would be here before it.
		if err := db.Conn.Publish(listener.Subject, []byte("from the test")); err != nil {
			t.Fatal(err)
		}
		if msg, err := listener.NextMsg(10 * time.Second); err != nil || string(msg.Data) != "from the test" {
			t.Errorf("%s got %+v (%v), want nothing from the server", listener.Subject, msg, err)
		}
	}
	// The requests themselves were carried out, and other clients get their answers.
	db.Read(bucket, "point").Returns([]byte("stored"))
	db.LineRead(bucket, "other line").Holds([]byte("stored"), []byte("stored")).EndsWith(3, true)
	if !db.HTTP.IsReady() {
		t.Error("the server is not ready after a forbidden reply")
	}
}

// TestOneInboxForManyRequests is a client that uses the same reply subject again and again. The NATS of the stack has the
// permissions that the documentation recommends. They must not count replies per subject, or later answers get lost.
func TestOneInboxForManyRequests(t *testing.T) {
	t.Parallel()
	const objects, pageSize, writes = 1100, 500, 1500
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	line := harness.NumberedObjects(1, objects)
	db.Storage.PutLine(bucket, "line", 1, line...)
	inbox := nats.NewInbox()
	replies, err := db.Conn.SubscribeSync(inbox)
	if err != nil {
		t.Fatal(err)
	}
	send := func(msg *nats.Msg) {
		msg.Reply = inbox
		if err := db.Conn.PublishMsg(msg); err != nil {
			t.Fatal(err)
		}
	}
	next := func(what string) *nats.Msg {
		reply, err := replies.NextMsg(20 * time.Second)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return reply
	}
	readLine := func() {
		var got [][]byte
		for end := false; !end; {
			request := db.LineReadRequest(bucket, "line", harness.From(len(got)+1), harness.Limit(pageSize))
			rules := harness.NewPageRules(request)
			send(request)
			for last := false; !last; {
				var message harness.LineMessage
				message, last, err = rules.Check(next(fmt.Sprintf("line read after %d objects", len(got))))
				if err != nil {
					t.Fatalf("after %d objects: %v", len(got), err)
				}
				if !last {
					got = append(got, message.Body)
					continue
				}
				if message.Status != harness.OK {
					t.Fatalf("a page ended with status %d: %s", message.Status, harness.Preview(message.Body))
				}
				end = message.End
			}
		}
		if !slices.EqualFunc(got, line, bytes.Equal) {
			t.Fatalf("the pages hold %d objects, and not the %d of the line in their order", len(got), len(line))
		}
	}

	readLine()
	for i := range writes {
		body := fmt.Appendf(nil, "write %d", i)
		send(db.WriteRequest(bucket, fmt.Sprintf("point-%d", i%100), body))
		reply := next(fmt.Sprintf("write %d", i))
		if err := harness.CheckWriteBody(reply.Data); err != nil || reply.Header.Get(harness.StatusHeader) != "200" {
			t.Fatalf("write %d: status %q, %v", i, reply.Header.Get(harness.StatusHeader), err)
		}
	}
	readLine()
}

// TestSpecialCharactersInTheNATSLogin uses a login that only works when the server decodes it, and only when a comma in
// it does not split the list of URLs. It also proves that the login stays out of whatever the server prints.
func TestSpecialCharactersInTheNATSLogin(t *testing.T) {
	t.Parallel()
	const user, password = "us/er@example", "p@ss:w/o?r#d,%41+zq7marker"
	const encoded = "us%2Fer%40example:p%40ss%3Aw%2Fo%3Fr%23d%2C%2541%2Bzq7marker"
	const wrong = "us%2Fer%40example:zq7marker"
	lab := harness.NewSecuredLab(t, harness.NATSAccess{
		Login:  "tester:tester",
		Config: fmt.Sprintf("port: 4222\nauthorization { users = [ { user: tester, password: tester }, { user: %q, password: %q } ] }\n", user, password),
	})
	server := lab.StartServer(harness.Env{"NATS_URL": "nats://" + encoded + "@nats:4222", "LOG_LEVEL": "trace"})
	db := server.Connect()
	db.Read(db.NewBucket(), "f").FailsWith(harness.NotFound)
	hidesSecrets(t, everythingPrinted(server), "zq7marker", user)
	if _, log := server.Printed(); !strings.Contains(log, "xxxxx@nats:4222") {
		t.Error("the log must show the URL of NATS with xxxxx in place of the login")
	}

	for title, urls := range map[string]string{
		"without a scheme":      encoded + "@nats:4222",
		"second in the list":    "nats://nats:1,nats://" + encoded + "@nats:4222",
		"first in the list":     "nats://" + encoded + "@nats:4222,nats://nats:1",
		"login for each server": "nats://nobody:nothing@nats:1,nats://" + encoded + "@nats:4222",
	} {
		t.Run(title, func(t *testing.T) { server.Accepts(t, harness.Launch{Env: harness.Env{"NATS_URL": urls}}) })
	}
	for title, urls := range map[string]string{
		"wrong password":           "nats://" + wrong + "@nats:4222",
		"unreachable":              "nats://" + encoded + "@nats:1",
		"not encoded":              "nats://" + user + ":" + password + "@nats:4222",
		"broken encoding":          "nats://user:zq7marker%zz@nats:4222",
		"second without a scheme":  "nats://nats:4222," + encoded + "@nats:4222",
		"nothing behind the login": "nats://" + encoded + "@",
	} {
		t.Run(title, func(t *testing.T) {
			ended := server.RunToEnd(t, harness.Launch{Env: harness.Env{"NATS_URL": urls, "LOG_LEVEL": "trace"}})
			if ended.Code != 1 {
				t.Errorf("exit code %d, want 1", ended.Code)
			}
			hidesSecrets(t, ended.Output(), "zq7marker")
		})
	}
}

// hidesSecrets asserts that none of the secrets is in what a server printed.
func hidesSecrets(t *testing.T, output string, secrets ...string) {
	t.Helper()
	if output == "" {
		t.Error("the server printed nothing at all, so this proves nothing")
	}
	for _, secret := range secrets {
		if at := strings.Index(output, secret); at >= 0 {
			t.Errorf("the server printed a secret: ...%s", output[max(0, at-100):min(len(output), at+len(secret))])
		}
	}
}

// everythingPrinted returns both streams of a running server.
func everythingPrinted(server *harness.Server) string {
	stdout, stderr := server.Printed()
	return stdout + stderr
}

// TestLog covers what the documentation promises about the log: it goes to stderr, as JSON because that is no terminal
// here, it shows the final configuration, and the storage key is not in it. Which messages a level shows is not
// documented.
func TestLog(t *testing.T) {
	t.Parallel()
	server := harness.CalmLab(t).StartServer(harness.Env{"LOG_LEVEL": "trace", "DB_REQUEST_TIMEOUT": "4m57s"})
	accessKey, secretKey := harness.StorageLogin()
	db := server.Connect()
	db.Read(db.NewBucket(), "f").FailsWith(harness.NotFound)
	stdout, stderr := server.Printed()
	hidesSecrets(t, stdout+stderr, accessKey, secretKey)
	for line := range strings.Lines(stderr) {
		if !json.Valid([]byte(line)) || line[0] != '{' {
			t.Errorf("the line %q on stderr is no JSON object", line)
		}
	}
	// Two values stand for the configuration: one from the variables of this test and a default.
	for _, value := range []string{"4m57s", "25s"} {
		if !strings.Contains(stderr, value) || strings.Contains(stdout, value) {
			t.Errorf("the log on stderr, and only that, must show the configuration with the value %s", value)
		}
	}

	ended := server.RunToEnd(t, harness.Launch{Env: harness.Env{"BLOB_SECRET_ACCESS_KEY": "zq7marker", "LOG_LEVEL": "trace"}})
	if ended.Code != 1 || ended.Stderr == "" {
		t.Errorf("exit code %d and %q on stderr with a wrong key, want 1 and a reason", ended.Code, ended.Stderr)
	}
	hidesSecrets(t, ended.Output(), accessKey, "zq7marker")
}

// TestNATSCredentials proves that NATS_CREDS takes the content of a creds file and nothing else, that it beats the
// configuration file, and that wrong ones fail startup.
func TestNATSCredentials(t *testing.T) {
	t.Parallel()
	access, serverCreds := natsWithJWT(t)
	lab := harness.NewSecuredLab(t, access)

	_, strangerCreds := natsWithJWT(t)
	indented := "nats:\n  creds: |\n    " + strings.ReplaceAll(strangerCreds, "\n", "\n    ") + "\n"
	server := lab.Launch(harness.Launch{
		Env: harness.Env{"NATS_CREDS": serverCreds, "LOG_LEVEL": "trace"},
		// Everybody may read this file, so only the rule can be the reason to refuse its path.
		Files: map[string]string{"valid.creds": serverCreds, "stranger.yml": indented},
	})
	server.WaitUntilReady()
	db := server.Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "f", []byte("signed in")).IsAcknowledged()
	db.Read(bucket, "f").Returns([]byte("signed in"))

	hidesSecrets(t, everythingPrinted(server), secretLines(serverCreds)...)

	stranger := []string{"-config", harness.FileDirectory + "/stranger.yml"}
	for title, launch := range map[string]harness.Launch{
		"none":                {Env: harness.Env{"NATS_CREDS": ""}},
		"foreign":             {Env: harness.Env{"NATS_CREDS": strangerCreds}},
		"foreign in the file": {Env: harness.Env{"NATS_CREDS": ""}, Args: stranger},
		"path":                {Env: harness.Env{"NATS_CREDS": harness.FileDirectory + "/valid.creds"}},
	} {
		t.Run(title, func(t *testing.T) {
			ended := server.RunToEnd(t, launch)
			if ended.Code != 1 {
				t.Errorf("exit code %d, want 1", ended.Code)
			}
			hidesSecrets(t, ended.Output(), secretLines(strangerCreds)...)
		})
	}
	t.Run("variable beats file", func(t *testing.T) {
		server.Accepts(t, harness.Launch{Env: harness.Env{"NATS_CREDS": serverCreds}, Args: stranger})
	})
}

// secretLines returns the token and the seed from the content of a creds file.
func secretLines(creds string) []string {
	var secrets []string
	for line := range strings.Lines(creds) {
		if line = strings.TrimSpace(line); len(line) > 40 && !strings.Contains(line, " ") {
			secrets = append(secrets, line)
		}
	}
	return secrets
}

// natsWithJWT builds a NATS configuration that trusts a new operator, and credentials for the test and the server.
func natsWithJWT(t *testing.T) (access harness.NATSAccess, serverCreds string) {
	t.Helper()
	check := func(err error) {
		if err != nil {
			t.Fatalf("prepare JWT authentication: %v", err)
		}
	}
	operator, err := nkeys.CreateOperator()
	check(err)
	operatorID, err := operator.PublicKey()
	check(err)
	operatorToken, err := jwt.NewOperatorClaims(operatorID).Encode(operator)
	check(err)
	account, err := nkeys.CreateAccount()
	check(err)
	accountID, err := account.PublicKey()
	check(err)
	accountToken, err := jwt.NewAccountClaims(accountID).Encode(operator)
	check(err)

	newUser := func() string {
		user, err := nkeys.CreateUser()
		check(err)
		userID, err := user.PublicKey()
		check(err)
		seed, err := user.Seed()
		check(err)
		token, err := jwt.NewUserClaims(userID).Encode(account)
		check(err)
		creds, err := jwt.FormatUserConfig(token, seed)
		check(err)
		return string(creds)
	}
	return harness.NATSAccess{
		Config: fmt.Sprintf("port: 4222\noperator: %s\nresolver: MEMORY\nresolver_preload: { %s: %s }\n",
			operatorToken, accountID, accountToken),
		Creds: newUser(),
	}, newUser()
}

// TestLeastStoragePermissions proves that a key without the right to list anything is enough to start
// and to tell missing objects from forbidden ones, and that a refusal by the storage reaches the client as 403, for
// writes, reads and whole buckets.
func TestLeastStoragePermissions(t *testing.T) {
	t.Parallel()
	lab := harness.CalmLab(t)
	lab.AddStorageUser("reader", "reader-secret", `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::nimbus-*/*"]}]}`)
	db := lab.StartServer(harness.Env{"BLOB_ACCESS_KEY_ID": "reader", "BLOB_SECRET_ACCESS_KEY": "reader-secret"}).Connect()
	bucket := db.NewBucket()
	db.Storage.Put(bucket, harness.Point("f"), []byte("readable"))
	before := db.HTTP.Metrics()

	db.Read(bucket, "f").Returns([]byte("readable"))
	db.Read(bucket, "missing").FailsWith(harness.NotFound)
	db.Write(bucket, "f", []byte("x")).FailsWith(harness.Forbidden)
	db.Write(bucket, "g", []byte("x"), harness.CreateOnly()).FailsWith(harness.Forbidden)
	db.Read("other-bucket", "f").FailsWith(harness.Forbidden)
	db.HTTP.WaitForMetrics("the storage results are counted", func(metrics harness.Metrics) error {
		denied := func(operation string) float64 {
			return metrics.Value(harness.StorageDuration, harness.Labels{"operation": operation, "result": "access_denied"})
		}
		if read, write, create := denied("read"), denied("write"), denied("write_if_absent"); read != 1 || write != 1 || create != 1 {
			return fmt.Errorf("access_denied is counted %v, %v and %v times, want once for each operation", read, write, create)
		}
		return nil
	})

	db.Storage.PutLine(bucket, "f", 1, []byte("readable"))
	db.LineRead(bucket, "f").Holds([]byte("readable")).EndsWith(2, true)
	db.LineRead("other-bucket", "f").FailsWith(harness.Forbidden, 0)
	db.LineWrite(bucket, "f", []byte("x")).FailsWith(harness.Forbidden)
	db.LineWrite("other-bucket", "f", []byte("x")).FailsWith(harness.Forbidden)
	db.Storage.HoldsLine(bucket, "f", []byte("readable"))
	db.Storage.Holds(bucket, harness.Point("f"), []byte("readable"))
	countsRequests(t, db, before, map[string]float64{"read 200": 1, "read 404": 1, "read 403": 1, "write 403": 2,
		"line_read 200": 1, "line_read 403": 1, "line_write 403": 2})
}
