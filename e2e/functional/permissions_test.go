package functional

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"nimbusdb-e2e/harness"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
)

// natsWithServerPermissions returns a NATS configuration in which the user "server" has only the given subscribe
// permissions and may publish nothing but replies. The user "tester" may do everything.
func natsWithServerPermissions(subscribe string) harness.NATSAccess {
	return harness.NATSAccess{
		Login: "tester:tester",
		Config: fmt.Sprintf(`port: 4222
authorization { users = [
  { user: tester, password: tester }
  { user: server, password: server, permissions: {
      subscribe: { allow: [%s] }, publish: { deny: ">" }, allow_responses: { max: 1, ttl: "1m" } } }
] }`, subscribe),
	}
}

// asServerUser makes NimbusDb log in as the restricted user.
var asServerUser = harness.Env{"NATS_URL": "nats://server:server@nats:4222"}

// TestLeastNATSPermissions proves that NimbusDb needs exactly its documented subjects and queue groups, and publishes
// one reply per request and nothing else. NATS itself enforces this.
func TestLeastNATSPermissions(t *testing.T) {
	t.Parallel()
	lab := harness.NewSecuredLab(t, natsWithServerPermissions(
		`"nimbus.config.getShardCount common_config_qg", "nimbus.shards.*.op shard-owners"`))
	db := lab.StartServer(asServerUser).Connect()
	bucket := db.NewBucket()
	for shard := range db.Shards {
		db.Write(bucket, "f", []byte("allowed"), harness.OnShard(shard)).Succeeds()
		db.Read(bucket, "f", harness.OnShard(shard)).Returns([]byte("allowed"))
	}
}

// TestDeniedSubscriptionFailsStartup proves that a server that could not hear its requests does not pretend to work.
func TestDeniedSubscriptionFailsStartup(t *testing.T) {
	t.Parallel()
	for title, allowed := range map[string]string{
		"no shard subjects":   `"nimbus.config.getShardCount"`,
		"no config subject":   `"nimbus.shards.*.op"`,
		"one shard is denied": `"nimbus.config.getShardCount", "nimbus.shards.0.op", "nimbus.shards.1.op"`,
	} {
		t.Run(title, func(t *testing.T) {
			t.Parallel()
			lab := harness.NewSecuredLab(t, natsWithServerPermissions(allowed))
			if code := lab.LaunchServer(asServerUser).ExitCode(30 * time.Second); code == 0 {
				t.Error("the server ended with exit code 0, want a failure")
			}
		})
	}
}

// TestNATSCredentials proves that NATS_CREDS takes the content of a creds file, and that wrong ones fail startup.
func TestNATSCredentials(t *testing.T) {
	t.Parallel()
	access, serverCreds := natsWithJWT(t)
	lab := harness.NewSecuredLab(t, access)

	db := lab.StartServer(harness.Env{"NATS_CREDS": serverCreds}).Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "f", []byte("signed in")).Succeeds()
	db.Read(bucket, "f").Returns([]byte("signed in"))

	_, strangerCreds := natsWithJWT(t)
	for title, creds := range map[string]string{"no": "", "foreign": strangerCreds} {
		if code := lab.LaunchServer(harness.Env{"NATS_CREDS": creds}).ExitCode(30 * time.Second); code == 0 {
			t.Errorf("with %s credentials the server ended with exit code 0, want a failure", title)
		}
	}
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
	lab := harness.NewLab(t)
	lab.AddStorageUser("reader", "reader-secret", `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":["s3:GetObject"],"Resource":["arn:aws:s3:::nimbus-*/*"]}]}`)
	db := lab.StartServer(harness.Env{"BLOB_ACCESS_KEY_ID": "reader", "BLOB_SECRET_ACCESS_KEY": "reader-secret"}).Connect()
	bucket := db.NewBucket()
	db.Storage.Put(bucket, "f", []byte("readable"))

	db.Read(bucket, "f").Returns([]byte("readable"))
	db.Read(bucket, "missing").FailsWith(harness.NotFound)
	db.Write(bucket, "f", []byte("x")).FailsWith(harness.Forbidden)
	db.Write(bucket, "g", []byte("x"), harness.CreateOnly()).FailsWith(harness.Forbidden)
	db.Read("other-bucket", "f").FailsWith(harness.Forbidden)
	db.Storage.Holds(bucket, "f", []byte("readable"))
	harness.Eventually(t, 2*time.Second, "all refusals are counted", func() error {
		metrics := db.HTTP.Metrics()
		answered := metrics.Value(requests, harness.Labels{"status": "403"})
		if denied := metrics.Value(storageDuration, harness.Labels{"result": "access_denied"}); answered != 3 || denied != 3 {
			return fmt.Errorf("counted %v replies with 403 and %v storage results access_denied, want 3 each", answered, denied)
		}
		return nil
	})
}

// TestUnexpectedStorageAnswer covers 500: the storage refuses with a code that NimbusDb cannot know.
func TestUnexpectedStorageAnswer(t *testing.T) {
	t.Parallel()
	lab := harness.NewLab(t)
	lab.ProxyStorage(func(answer http.ResponseWriter, request *http.Request, forward http.HandlerFunc) {
		if !strings.HasSuffix(request.URL.Path, "/strange") {
			forward(answer, request)
			return
		}
		answer.Header().Set("Content-Type", "application/xml")
		answer.WriteHeader(http.StatusTeapot)
		_, _ = answer.Write([]byte("<Error><Code>E2EStrange</Code><Message>see http://storage:9000</Message></Error>"))
	})
	db := lab.StartServer(nil).Connect()
	bucket := db.NewBucket()
	db.Write(bucket, "normal", []byte("x")).Succeeds()
	db.Read(bucket, "strange").FailsWith(harness.InternalError)
	db.Write(bucket, "strange", []byte("x")).FailsWith(harness.InternalError)
	harness.Eventually(t, 2*time.Second, "both errors are counted", func() error {
		if count := db.HTTP.Metrics().Value(storageDuration, harness.Labels{"result": "error"}); count != 2 {
			return fmt.Errorf("counted %v storage results error, want 2", count)
		}
		return nil
	})
}
