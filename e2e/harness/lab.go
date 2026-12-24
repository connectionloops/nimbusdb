package harness

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/minio/madmin-go/v4"
)

// Images of the private labs. They match compose.yaml.
const (
	defaultServerImage  = "localhost/nimbusdb:dev"
	defaultNATSImage    = "docker.io/library/nats:2.14.11-alpine@sha256:072b45f71237871f0e79137aadfcf3bec7b43dec8419f8aa3318f54f9b78c055"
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
var labSlots = make(chan struct{}, 5)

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
	// proxy stands between new servers and the storage, or is nil when they talk to it directly.
	proxy *StorageProxy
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

	lab := &Lab{t: t, network: fmt.Sprintf("%s-%08x", containerLabel, rand.Uint32())}
	if _, err := runEngine("network", "create", "--label", containerLabel, lab.network); err != nil {
		t.Fatalf("create network: %v", err)
	}
	t.Cleanup(func() {
		if _, err := runEngine("network", "rm", lab.network); err != nil {
			t.Logf("network %s was left behind: %v", lab.network, err)
		}
	})
	natsPort, storagePort := freePort(t), freePort(t)
	login := access.Login
	if login != "" {
		login += "@"
	}
	lab.endpoints = Endpoints{
		NATSURL:       fmt.Sprintf("nats://%s127.0.0.1:%d", login, natsPort),
		NATSCreds:     access.Creds,
		SubjectPrefix: "nimbus",
		S3Endpoint:    fmt.Sprintf("127.0.0.1:%d", storagePort),
		S3AccessKey:   labAccessKey,
		S3SecretKey:   labSecretKey,
	}
	lab.NATS = startContainer(t, lab.network, natsSpec(access.Config, natsPort))
	lab.Storage = startContainer(t, lab.network, containerSpec{
		role: "storage", image: Setting("E2E_STORAGE_IMAGE", defaultStorageImage), args: []string{"server", storageDirectory},
		env: Env{"MINIO_ROOT_USER": labAccessKey, "MINIO_ROOT_PASSWORD": labSecretKey}, port: 9000, hostPort: storagePort,
	})
	lab.WaitForNATS()
	lab.WaitForStorage()
	return lab
}

// natsSpec describes a NATS container. The configuration travels in a variable and is written by the container itself,
// so that no host directory has to be shared.
func natsSpec(config string, hostPort int) containerSpec {
	return containerSpec{
		role: "nats", image: Setting("E2E_NATS_IMAGE", defaultNATSImage), entrypoint: "sh",
		args: []string{"-c", `[ -f /tmp/nats.conf ] || printf '%s' "$NATS_CONFIG" > /tmp/nats.conf; exec nats-server -c /tmp/nats.conf`},
		env:  Env{"NATS_CONFIG": config}, port: 4222, hostPort: hostPort,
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
	admin, err := madmin.NewWithOptions(l.endpoints.S3Endpoint, &madmin.Options{Creds: storageLogin(l.endpoints)})
	if err != nil {
		l.t.Fatalf("create storage admin client: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), storageTimeout)
	defer cancel()
	if err := admin.AddCannedPolicy(ctx, accessKey, []byte(policy)); err != nil {
		l.t.Fatalf("create storage policy: %v", err)
	}
	if err := admin.AddUser(ctx, accessKey, secretKey); err != nil {
		l.t.Fatalf("create storage user: %v", err)
	}
	request := madmin.PolicyAssociationReq{Policies: []string{accessKey}, User: accessKey}
	if _, err := admin.AttachPolicy(ctx, request); err != nil {
		l.t.Fatalf("attach storage policy: %v", err)
	}
}

// Server is one NimbusDb container.
type Server struct {
	*Container
	// HTTP talks to the health, readiness and metrics endpoints.
	HTTP *HTTP

	// endpoints is where the test process reaches this server.
	endpoints Endpoints
}

// StartServer starts a NimbusDb and waits until it is ready.
//
// params:
//   - settings: Environment variables on top of the addresses and credentials of the lab. An empty value removes a
//     variable that the lab would set.
//
// return:
//   - *Server: The running server.
func (l *Lab) StartServer(settings Env) *Server {
	l.t.Helper()
	server := l.LaunchServer(settings)
	server.WaitUntilReady()
	return server
}

// LaunchServer starts a NimbusDb without waiting, for tests about startup itself.
//
// params:
//   - settings: Environment variables on top of the addresses and credentials of the lab.
//   - args: Command line arguments of the server.
//
// return:
//   - *Server: The server, which may not be ready or may have exited already.
func (l *Lab) LaunchServer(settings Env, args ...string) *Server {
	l.t.Helper()
	return l.launch(settings, "", args)
}

// configFile is where LaunchServerWithFile puts the YAML file inside the container.
const configFile = "/nimbusdb-e2e.yml"

// LaunchServerWithFile starts a NimbusDb with a YAML configuration file and does not wait.
//
// params:
//   - yaml: The content of the file.
//   - settings: Environment variables on top of the addresses and credentials of the lab.
//
// return:
//   - *Server: The server, which may not be ready or may have exited already.
func (l *Lab) LaunchServerWithFile(yaml string, settings Env) *Server {
	l.t.Helper()
	return l.launch(settings, yaml, []string{"-config", configFile})
}

// launch runs one server container.
func (l *Lab) launch(settings Env, yaml string, args []string) *Server {
	l.t.Helper()
	env := Env{
		"NATS_URL":               "nats://nats:4222",
		"BLOB_ENDPOINT":          "storage:9000",
		"BLOB_ACCESS_KEY_ID":     labAccessKey,
		"BLOB_SECRET_ACCESS_KEY": labSecretKey,
		"HEALTH_PORT":            "8080",
	}
	// The same restrictions as in compose.yaml, plus a memory limit that turns unbounded growth into a crash.
	options := []string{"--read-only", "--cap-drop", "ALL", "--memory", Setting("E2E_SERVER_MEMORY", "1g")}
	if l.proxy != nil {
		env["BLOB_ENDPOINT"] = fmt.Sprintf("%s:%d", testHost, l.proxy.port)
		options = append(options, "--add-host", testHost+":host-gateway")
	}
	maps.Copy(env, settings)
	maps.DeleteFunc(env, func(_, value string) bool { return value == "" })
	port := freePort(l.t)
	server := &Server{
		Container: startContainer(l.t, l.network, containerSpec{
			role: "server", image: ServerImage(), args: args, env: env, port: 8080, hostPort: port, file: yaml,
			options: options,
		}),
		endpoints: l.endpoints,
	}
	server.endpoints.HTTPURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	if prefix := settings["NATS_SUBJECT_PREFIX"]; prefix != "" {
		server.endpoints.SubjectPrefix = prefix
	}
	server.HTTP = &HTTP{BaseURL: server.endpoints.HTTPURL, t: l.t}
	return server
}

// WaitUntilReady waits until /ready answers 200 and fails early when the process has exited.
func (s *Server) WaitUntilReady() {
	s.t.Helper()
	Eventually(s.t, startLimit, "the server is ready", func() error {
		if s.HTTP.IsReady() {
			return nil
		}
		if !s.IsRunning() {
			s.t.Fatalf("the server exited during startup")
		}
		return errors.New("/ready does not answer 200")
	})
}

// WaitUntilNotReady waits until /ready stops answering 200.
//
// params:
//   - limit: How long that may take.
func (s *Server) WaitUntilNotReady(limit time.Duration) {
	s.t.Helper()
	Eventually(s.t, limit, "the server is not ready", func() error {
		if s.HTTP.IsReady() {
			return errors.New("/ready still answers 200")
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

// ConnectFor opens a client for this server that reports to another test, usually a subtest.
//
// params:
//   - t: The test that owns the client.
//
// return:
//   - *DB: A client for the subject prefix and HTTP address of the server.
func (s *Server) ConnectFor(t testing.TB) *DB {
	t.Helper()
	return Connect(t, s.endpoints)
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
