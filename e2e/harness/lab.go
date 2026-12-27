package harness

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/madmin-go/v4"
)

// Images of the private labs. They match compose.yaml.
const (
	defaultServerImage  = "localhost/nimbusdb:dev"
	defaultNATSImage    = "docker.io/library/nats:2.15.4-alpine@sha256:fa092d225d8f01cf6a2e8dd0cb51f2dc9457a4cabc47996c18eb1c0bd79aa523"
	defaultStorageImage = "docker.io/cleanstart/minio:0.20260330.001845@sha256:0674b6aac05e5ea44992000213727ac822a1e9f379b7f9c49e5459908ea0f255"
)

// Credentials of the storage in a lab. They protect nothing.
const (
	labAccessKey = "lab-admin"
	labSecretKey = "lab-admin-secret"
)

// storageDirectory is the only directory in the storage image that its unprivileged user may write to.
const storageDirectory = "/home/clnstrt"

// startLimit bounds how long a container may take until it serves requests.
const startLimit = 60 * time.Second

// openNATS is the configuration of a NATS server without authentication.
const openNATS = "port: 4222\n"

// labSlots limits how many labs exist at the same time, so that parallel tests don't exhaust the container machine.
var labSlots = make(chan struct{}, 3)

// Env holds environment variables of a container.
type Env map[string]string

// Lab is a private NATS server and a private object storage in their own network. A test may stop, freeze or restart
// them without disturbing anything else.
type Lab struct {
	// NATS is the NATS container.
	NATS *Container
	// Storage is the object storage container.
	Storage *Container

	// t is the test that owns the lab.
	t testing.TB
	// network is the container network.
	network string
	// endpoints is where the test process reaches NATS and the storage.
	endpoints Endpoints
	// calm marks the lab that all tests share.
	calm bool
	// proxy stands between new servers and the storage, or is nil when they talk to it directly.
	proxy *StorageProxy
	// nats stands between new servers and NATS, or is nil when they talk to it directly.
	nats *NATSProxy
}

// NewLab starts a lab whose NATS server accepts everybody.
//
// params:
//   - t: The running test. Everything is removed when it ends.
//
// return:
//   - *Lab: The lab, with NATS and storage ready for use.
func NewLab(t testing.TB) *Lab {
	t.Helper()
	return NewSecuredLab(t, NATSAccess{Config: openNATS})
}

// NATSAccess describes a NATS server with authentication and how the test itself logs in.
type NATSAccess struct {
	// Config is the content of nats.conf. It must listen on port 4222.
	Config string
	// Login is "user:password" for the connections of the test, or empty.
	Login string
	// Creds is the content of a creds file for the connections of the test, or empty.
	Creds string
}

// NewSecuredLab starts a lab whose NATS server checks who connects.
//
// params:
//   - t: The running test. Everything is removed when it ends.
//   - access: The NATS configuration.
//
// return:
//   - *Lab: The lab, with NATS and storage ready for use.
func NewSecuredLab(t testing.TB, access NATSAccess) *Lab {
	t.Helper()
	requireContainers(t)
	labSlots <- struct{}{}
	t.Cleanup(func() { <-labSlots })
	return startLab(t, access)
}

// calm guards the lab that CalmLab hands out.
var calm struct {
	sync.Mutex
	// lab is nil before the first call.
	lab *Lab
	// tried is true after the first call. When that failed, no other test needs to try again.
	tried bool
}

// CalmLab returns a lab that all tests of a suite share, because starting one is slow. In return no test may stop,
// freeze or reconfigure its NATS or storage. Each server gets a subject prefix of its own unless a test chooses one, so
// tests don't meet. To make the storage hang for one server, use GateStorage.
//
// params:
//   - t: The running test. Servers that it starts are removed when it ends, the lab at the end of the suite.
//
// return:
//   - *Lab: The lab, bound to t.
func CalmLab(t testing.TB) *Lab {
	t.Helper()
	requireContainers(t)
	calm.Lock()
	defer calm.Unlock()
	if !calm.tried {
		calm.tried = true
		calm.lab = startLab(suiteTB{t}, NATSAccess{Config: openNATS})
		calm.lab.calm = true
	}
	if calm.lab == nil {
		t.Fatal("the shared lab did not start, see the first failure")
	}
	return calm.lab.For(t)
}

// startLab starts the network, NATS and the storage of a lab.
func startLab(t testing.TB, access NATSAccess) *Lab {
	t.Helper()
	lab := &Lab{t: t, network: fmt.Sprintf("%s-%08x", containerLabel, rand.Uint32())}
	if _, err := runEngine("network", "create", "--label", containerLabel, lab.network); err != nil {
		t.Fatalf("create network: %v", err)
	}
	t.Cleanup(func() {
		if _, err := runEngine("network", "rm", lab.network); err != nil {
			t.Logf("network %s was left behind: %v", lab.network, err)
		}
	})
	login := access.Login
	if login != "" {
		login += "@"
	}
	lab.NATS = startContainer(t, lab.network, natsSpec(access.Config))
	lab.Storage = startContainer(t, lab.network, containerSpec{
		role: "storage", image: Setting("E2E_STORAGE_IMAGE", defaultStorageImage), args: []string{"server", storageDirectory},
		// The web console listens on a random port. Now and then that port is taken, and MinIO exits.
		env:  Env{"MINIO_ROOT_USER": labAccessKey, "MINIO_ROOT_PASSWORD": labSecretKey, "MINIO_BROWSER": "off"},
		port: 9000,
	})
	lab.endpoints = Endpoints{
		NATSURL:       fmt.Sprintf("nats://%s127.0.0.1:%d", login, lab.NATS.HostPort),
		NATSCreds:     access.Creds,
		SubjectPrefix: "nimbus",
		S3Endpoint:    fmt.Sprintf("127.0.0.1:%d", lab.Storage.HostPort),
		S3AccessKey:   labAccessKey,
		S3SecretKey:   labSecretKey,
	}
	lab.WaitForNATS()
	lab.WaitForStorage()
	return lab
}

// natsSpec describes a NATS container. The configuration travels in a variable and is written by the container itself,
// so that no host directory has to be shared.
func natsSpec(config string) containerSpec {
	return containerSpec{
		role: "nats", image: Setting("E2E_NATS_IMAGE", defaultNATSImage), entrypoint: "sh",
		args: []string{"-c", `[ -f /tmp/nats.conf ] || printf '%s' "$NATS_CONFIG" > /tmp/nats.conf; exec nats-server -c /tmp/nats.conf`},
		env:  Env{"NATS_CONFIG": config}, port: 4222,
	}
}

// ReconfigureNATS replaces nats.conf and makes the running server load it.
//
// params:
//   - config: The new content of nats.conf.
func (l *Lab) ReconfigureNATS(config string) {
	l.t.Helper()
	l.NATS.Exec("sh", "-c", `printf '%s' "$1" > /tmp/nats.conf && kill -HUP 1`, "sh", config)
}

// WaitForNATS waits until the NATS server accepts the login of the test.
func (l *Lab) WaitForNATS() {
	l.t.Helper()
	Eventually(l.t, startLimit, "NATS accepts connections", func() error {
		conn, err := dial(l.endpoints)
		if err == nil {
			conn.Close()
		}
		return err
	})
}

// WaitForStorage waits until the object storage answers.
func (l *Lab) WaitForStorage() {
	l.t.Helper()
	client := newStorage(l.t, l.endpoints).Client
	Eventually(l.t, startLimit, "the storage answers", func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, err := client.ListBuckets(ctx)
		return err
	})
}

// AddStorageUser creates a storage key with a policy of its own. It uses the admin API over HTTP, because the storage
// image has neither a shell nor any tools.
//
// params:
//   - accessKey: The new access key.
//   - secretKey: The new secret key.
//   - policy: The policy document in JSON.
func (l *Lab) AddStorageUser(accessKey, secretKey, policy string) {
	l.t.Helper()
	l.SetStoragePolicy(accessKey, policy)
	admin := l.storageAdmin()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := admin.AddUser(ctx, accessKey, secretKey); err != nil {
		l.t.Fatalf("create storage user: %v", err)
	}
	request := madmin.PolicyAssociationReq{Policies: []string{accessKey}, User: accessKey}
	if _, err := admin.AttachPolicy(ctx, request); err != nil {
		l.t.Fatalf("attach storage policy: %v", err)
	}
}

// ObjectPolicy returns a policy that allows some actions on the objects of a bucket, and nothing else.
//
// params:
//   - bucket: The bucket.
//   - actions: What is allowed, such as s3:GetObject.
//
// return:
//   - string: The policy document in JSON.
func ObjectPolicy(bucket string, actions ...string) string {
	return fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["%s"],"Resource":["arn:aws:s3:::%s/*"]}]}`,
		strings.Join(actions, `","`), bucket)
}

// SetStoragePolicy replaces the policy of a storage key.
//
// params:
//   - accessKey: The access key, from AddStorageUser.
//   - policy: The new policy document in JSON. It holds from the next request on.
func (l *Lab) SetStoragePolicy(accessKey, policy string) {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := l.storageAdmin().AddCannedPolicy(ctx, accessKey, []byte(policy)); err != nil {
		l.t.Fatalf("set storage policy: %v", err)
	}
}

// storageAdmin returns a client for the admin API of the storage.
func (l *Lab) storageAdmin() *madmin.AdminClient {
	l.t.Helper()
	admin, err := madmin.NewWithOptions(l.endpoints.S3Endpoint, &madmin.Options{Creds: storageLogin(l.endpoints)})
	if err != nil {
		l.t.Fatalf("create storage admin client: %v", err)
	}
	return admin
}

// Server is one NimbusDb container.
type Server struct {
	*Container
	// HTTP talks to the health, readiness and metrics endpoints.
	HTTP *HTTP

	// endpoints is where the test process reaches this server.
	endpoints Endpoints
}

// Launch describes how to start a server.
type Launch struct {
	// Env holds environment variables on top of the addresses and credentials of the lab. An empty value removes a
	// variable that the lab would set.
	Env Env
	// Args are the command line arguments.
	Args []string
	// Files are placed in FileDirectory, by name. They do not add an argument.
	Files map[string]string
	// WorkDir is the working directory of the server, by default that of the image.
	WorkDir string
	// Memory is the memory limit of the container, such as "256m", by default that of all servers.
	Memory string
	// HTTPPort is where the settings above make the server listen for HTTP, by default 8080.
	HTTPPort int
}

// FileDirectory is where a server finds the files of its Launch.
const FileDirectory = "/nimbusdb-e2e"

// StartServer starts a NimbusDb and waits until it is ready.
//
// params:
//   - settings: Environment variables on top of those of the lab, see Launch.
//
// return:
//   - *Server: The running server.
func (l *Lab) StartServer(settings Env) *Server {
	l.t.Helper()
	server := l.Launch(Launch{Env: settings})
	if l.nats != nil {
		server.restartUntilReady()
	}
	server.WaitUntilReady()
	return server
}

// StartTwo starts two instances of one deployment: they have the same bucket and the same settings.
//
// params:
//   - settings: As for StartServer. In a calm lab each instance has a subject prefix of its own unless they set one, so a test
//     decides who gets a request.
//
// return:
//   - first, second: The running servers.
func (l *Lab) StartTwo(settings Env) (first, second *Server) {
	l.t.Helper()
	shared := Env{"BLOB_BUCKET": l.NewBucket()}
	maps.Copy(shared, settings)
	return l.StartServer(shared), l.StartServer(shared)
}

// restartUntilReady starts a server again whenever it ends before it was ready. A server gives up when NATS does not
// answer for some seconds, and on a busy machine the way from a container to the proxy on the host can be dead for so long.
// Whatever runs the server has to restart it then, so the harness does. It does not do so where the server talks to NATS
// directly: there nothing excuses a failed start.
func (s *Server) restartUntilReady() {
	s.t.Helper()
	eventually(s.t, startLimit, engineInterval, "the server is ready or has ended", func() error {
		if s.HTTP.IsReady() {
			return nil
		}
		if s.IsRunning() {
			return errors.New("neither")
		}
		s.t.Logf("the server ended during startup, probably because it did not reach the proxy. Starting it again")
		s.Start()
		return nil
	})
}

// Launch starts a NimbusDb and does not wait, for tests about startup itself.
//
// params:
//   - launch: The settings of the server.
//
// return:
//   - *Server: The server, which may not be ready or may have exited already.
func (l *Lab) Launch(launch Launch) *Server {
	l.t.Helper()
	port := cmp.Or(launch.HTTPPort, 8080)
	env := Env{
		"NATS_URL":               "nats://nats:4222",
		"BLOB_ENDPOINT":          l.StorageAddress(),
		"BLOB_ACCESS_KEY_ID":     labAccessKey,
		"BLOB_SECRET_ACCESS_KEY": labSecretKey,
		// By default the point cache stays empty for a minute. Tests of the cache should not have to wait.
		"DB_POINT_CACHE_DELAY": "0s",
	}
	// The same restrictions as in compose.yaml, plus a memory limit that turns unbounded growth into a crash.
	options := []string{"--read-only", "--cap-drop", "ALL", "--memory", cmp.Or(launch.Memory, Setting("E2E_SERVER_MEMORY", "1g"))}
	if l.nats != nil {
		env["NATS_URL"] = fmt.Sprintf("nats://%s:%d", testHost, l.nats.port)
	}
	if l.proxy != nil || l.nats != nil {
		options = append(options, "--add-host", testHost+":host-gateway")
	}
	if launch.WorkDir != "" {
		options = append(options, "--workdir", launch.WorkDir)
	}
	if l.calm {
		env["NATS_SUBJECT_PREFIX"] = uniquePrefix()
	}
	if _, chosen := launch.Env["BLOB_BUCKET"]; !chosen {
		env["BLOB_BUCKET"] = l.NewBucket()
	}
	maps.Copy(env, launch.Env)
	maps.DeleteFunc(env, func(_, value string) bool { return value == "" })
	server := &Server{
		Container: startContainer(l.t, l.network, containerSpec{
			role: "server", image: ServerImage(), args: launch.Args, env: env, port: port, files: launch.Files, options: options,
		}),
		endpoints: l.endpoints,
	}
	server.endpoints.Bucket = env["BLOB_BUCKET"]
	server.endpoints.HTTPURL = fmt.Sprintf("http://127.0.0.1:%d", server.HostPort)
	if prefix := env["NATS_SUBJECT_PREFIX"]; prefix != "" {
		server.endpoints.SubjectPrefix = prefix
	}
	server.HTTP = &HTTP{BaseURL: server.endpoints.HTTPURL, t: l.t}
	return server
}

// uniquePrefix returns a subject prefix that no other server uses.
func uniquePrefix() string { return fmt.Sprintf("server-%08x", rand.Uint32()) }

// WaitUntilReady waits until /ready answers 200 and fails early when the process has exited.
func (s *Server) WaitUntilReady() {
	s.t.Helper()
	asked := time.Now()
	Eventually(s.t, startLimit, "the server is ready", func() error {
		if s.HTTP.IsReady() {
			return nil
		}
		if time.Since(asked) > engineInterval {
			if !s.IsRunning() {
				s.t.Fatalf("the server exited during startup")
			}
			asked = time.Now()
		}
		return errors.New("/ready does not answer 200")
	})
}

// WaitUntilNotReady waits until /ready answers 503.
//
// params:
//   - limit: How long that may take.
func (s *Server) WaitUntilNotReady(limit time.Duration) {
	s.t.Helper()
	Eventually(s.t, limit, "/ready answers 503", func() error {
		if status := s.HTTP.Status("/ready"); status != http.StatusServiceUnavailable {
			return fmt.Errorf("it answers %d", status)
		}
		return nil
	})
}

// Connect opens a client for this server.
//
// return:
//   - *DB: A client for the subject prefix and HTTP address of the server.
func (s *Server) Connect() *DB {
	s.t.Helper()
	return Connect(s.t, s.endpoints)
}

// NewBucket creates an empty bucket, for tests that start several servers with the same one or break it. Every other server
// gets one of its own anyway.
//
// return:
//   - string: Its unique name. It is removed with its content when the test ends.
func (l *Lab) NewBucket() string {
	l.t.Helper()
	return l.ConnectStorage().newBucket()
}

// NewVersionedBucket creates a bucket that keeps every version, so a test can count how often an object was written.
//
// return:
//   - string: Its unique name. It is removed with its content when the test ends.
func (l *Lab) NewVersionedBucket() string {
	l.t.Helper()
	return l.ConnectStorage().newVersionedBucket()
}

// ConnectStorage opens a direct connection to the storage of the lab.
//
// return:
//   - *Storage: The connection, with administrator rights.
func (l *Lab) ConnectStorage() *Storage { return newStorage(l.t, l.endpoints) }

// StorageLogin returns the storage key that servers in labs use.
//
// return:
//   - accessKey: The access key.
//   - secretKey: The secret key.
func StorageLogin() (accessKey, secretKey string) { return labAccessKey, labSecretKey }

// StorageAddress returns where a server that starts now finds the storage, for tests that write it into a file.
//
// return:
//   - string: Host and port, those of the proxy if there is one.
func (l *Lab) StorageAddress() string {
	if l.proxy != nil {
		return fmt.Sprintf("%s:%d", testHost, l.proxy.port)
	}
	return "storage:9000"
}

// WithSettings tells the harness what it cannot know of a server that has its settings from a file.
//
// params:
//   - prefix: The subject prefix.
//   - bucket: The bucket.
//
// return:
//   - *Server: The same server.
func (s *Server) WithSettings(prefix, bucket string) *Server {
	s.endpoints.SubjectPrefix, s.endpoints.Bucket = prefix, bucket
	return s
}

// For returns a lab that reports to a subtest and removes the subtest's servers when that ends.
//
// params:
//   - t: The subtest.
//
// return:
//   - *Lab: The same NATS and storage, bound to t.
func (l *Lab) For(t testing.TB) *Lab {
	bound := *l
	bound.t = t
	return &bound
}

// ServerImage returns the image of the implementation under test.
//
// return:
//   - string: NIMBUS_IMAGE or the image that compose.yaml builds.
func ServerImage() string { return Setting("NIMBUS_IMAGE", defaultServerImage) }

// requireContainers skips a test when the person running the suite has said that there is no container engine.
func requireContainers(t testing.TB) {
	t.Helper()
	if Setting("E2E_CONTAINER_CLI", "") == "none" {
		t.Skip("E2E_CONTAINER_CLI=none: this test needs to start its own servers")
	}
}
