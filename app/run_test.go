package app

import (
	"NimbusDb/version"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/rs/zerolog"
)

// goVersion returns the Go version the test binary was built with.
func goVersion() string {
	return runtime.Version()
}

// run calls Run with a banner and returns the exit code and what was printed to stdout.
func run(ctx context.Context, t *testing.T, args ...string) (int, string) {
	t.Helper()
	t.Cleanup(quietLog) // Run configures the global logger
	var stdout bytes.Buffer
	code := Run(ctx, args, "THE BANNER\n", &stdout)
	return code, stdout.String()
}

// setEnvironment points the configuration at the given servers through environment
// variables and returns the address the HTTP server will listen on. The port is picked
// the way the HTTP server binds it, on all interfaces, so that it is free for that.
func setEnvironment(t *testing.T, natsURL, blobEndpoint string) string {
	t.Helper()
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	address := listener.Addr().String()
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()

	t.Setenv("NATS_URL", natsURL)
	t.Setenv("BLOB_ENDPOINT", blobEndpoint)
	t.Setenv("BLOB_ACCESS_KEY_ID", "test-key")
	t.Setenv("BLOB_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("BLOB_BUCKET", "bucket")
	t.Setenv("HEALTH_PORT", fmt.Sprint(port))
	t.Setenv("SHARD_COUNT", "2")
	t.Setenv("LOG_LEVEL", "error")
	return address
}

func TestRun_Version(t *testing.T) {
	for _, flag := range []string{"--version", "-v"} {
		code, stdout := run(context.Background(), t, flag)
		if code != exitOK {
			t.Errorf("%s: exit code = %d, want %d", flag, code, exitOK)
		}
		if want := "NimbusDb version: " + version.GetFullVersion() + "\n"; stdout != want {
			t.Errorf("%s: stdout = %q, want %q", flag, stdout, want)
		}
	}
}

func TestRun_Help(t *testing.T) {
	code, stdout := run(context.Background(), t, "--help")
	if code != exitOK {
		t.Errorf("exit code = %d, want %d", code, exitOK)
	}
	if strings.Contains(stdout, "BANNER") {
		t.Error("the banner was printed for --help")
	}
}

func TestRun_FailsOnBadArguments(t *testing.T) {
	for _, args := range [][]string{{"--no-such-flag"}, {"--mode", "cluster"}, {"extra"}} {
		code, stdout := run(context.Background(), t, args...)
		if code != exitFailure || stdout != "" {
			t.Errorf("%v: exit code %d, stdout %q; want %d and no output", args, code, stdout, exitFailure)
		}
	}
}

func TestRun_RefusesDistributedMode(t *testing.T) {
	code, stdout := run(context.Background(), t, "--mode", "distributed")
	if code != exitFailure || stdout != "" {
		t.Errorf("exit code %d, stdout %q; want %d and no output", code, stdout, exitFailure)
	}
}

func TestRun_FailsOnMissingConfigFile(t *testing.T) {
	code, stdout := run(context.Background(), t, "--config", filepath.Join(t.TempDir(), "missing.yml"))
	if code != exitFailure {
		t.Errorf("exit code = %d, want %d", code, exitFailure)
	}
	if stdout != "THE BANNER\n" {
		t.Errorf("stdout = %q, want the banner", stdout)
	}
}

func TestRun_FailsWhenItCannotStart(t *testing.T) {
	fake := startS3(t)
	setEnvironment(t, "nats://127.0.0.1:1", fake.Endpoint()) // nothing listens on port 1

	code, _ := run(context.Background(), t)
	if code != exitFailure {
		t.Errorf("exit code = %d, want %d", code, exitFailure)
	}
}

// The log level of the configuration must take effect. Before the configuration is
// read Run logs at the default level, info.
func TestRun_UsesTheConfiguredLogLevel(t *testing.T) {
	fake := startS3(t)
	setEnvironment(t, "nats://127.0.0.1:1", fake.Endpoint()) // nothing listens on port 1
	t.Setenv("LOG_LEVEL", "error")

	run(context.Background(), t) // its cleanup restores the logger and the level of the tests

	if level := zerolog.GlobalLevel(); level != zerolog.ErrorLevel {
		t.Errorf("log level after Run with LOG_LEVEL=error = %v, want error", level)
	}
}

// The whole program: configuration from a file and the environment, serving, and a
// clean exit when asked to stop.
func TestRun_ServesUntilCancelled(t *testing.T) {
	natsServer := startNATS(t, 0, &natsserver.Options{})
	fake := startS3(t)
	address := setEnvironment(t, natsServer.ClientURL(), fake.Endpoint())
	configPath := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(configPath, []byte("nats:\n  subjectPrefix: fromfile\n"), 0o600); err != nil {
		t.Fatalf("failed to write the config file: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		code   int
		stdout string
	}
	done := make(chan result, 1)
	go func() {
		code, stdout := run(ctx, t, "--config", configPath, "--mode", "single")
		done <- result{code, stdout}
	}()

	eventually(t, "the program to become ready", func() bool {
		status, _ := httpGet(t, address, "/ready")
		return status == 200
	})
	msg := shardRequest("0", "visits/42", "data") // on shard 1 of the 2 shards of the file
	msg.Subject = "fromfile.shards.1.op"
	reply, err := connect(t, natsServer.ClientURL()).RequestMsg(msg, testWait)
	if err != nil || reply.Header.Get("nimbusStatus") != "200" {
		t.Fatalf("write: reply %v, error %v", reply, err)
	}

	cancel()
	got := receive(t, done, "Run to return")
	if got.code != exitOK {
		t.Errorf("exit code = %d, want %d", got.code, exitOK)
	}
	if got.stdout != "THE BANNER\n" {
		t.Errorf("stdout = %q, want the banner", got.stdout)
	}
}
