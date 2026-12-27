package harness

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// firstExtraPort is where the HTTP ports of extra processes begin. All processes of a container share its ports.
const firstExtraPort = 20000

// extraPorts counts the ports that were handed out.
var extraPorts atomic.Int32

// serverCommand returns the program that the server image starts.
var serverCommand = sync.OnceValues(func() ([]string, error) {
	output, err := runEngine("image", "inspect", "--format", "{{json .Config.Entrypoint}}", ServerImage())
	if err != nil {
		return nil, err
	}
	var command []string
	if err := json.Unmarshal([]byte(output), &command); err != nil || len(command) == 0 {
		return nil, errors.New("the server image needs an entrypoint, it has " + output)
	}
	return command, nil
})

// process builds the command that runs the server a second time inside the container of this one. That takes a fraction
// of the time of a new container, so tests can afford to try every setting. Name and address of everything are those of
// the lab; only the subject prefix and the HTTP port differ, so that the two servers don't meet.
//
// params:
//   - ctx: Ends the command, but not the server.
//   - launch: The settings of the server.
//   - options: Flags for the exec command of the engine.
//
// return:
//   - command: The command, not started yet.
//   - prefix: The subject prefix of the server.
func (s *Server) process(ctx context.Context, launch Launch, options ...string) (command *exec.Cmd, prefix string) {
	s.t.Helper()
	program, err := serverCommand()
	if err != nil {
		s.t.Fatal(err)
	}
	env := Env{
		"NATS_SUBJECT_PREFIX": uniquePrefix(),
		"HEALTH_PORT":         strconv.Itoa(firstExtraPort + int(extraPorts.Add(1))),
	}
	// An empty value stays in the environment here, which counts as unset too.
	maps.Copy(env, launch.Env)
	args := append([]string{"exec"}, options...)
	for name, value := range env {
		args = append(args, "--env", name+"="+value)
	}
	if launch.WorkDir != "" {
		args = append(args, "--workdir", launch.WorkDir)
	}
	args = append(append(append(args, s.Name), program...), launch.Args...)
	return exec.CommandContext(ctx, engine(), args...), env["NATS_SUBJECT_PREFIX"]
}

// Ended is what is left of a server that has ended.
type Ended struct {
	// Code is the exit code.
	Code int
	// Stdout and Stderr are what it printed.
	Stdout, Stderr string
}

// Output returns everything that the server printed.
//
// return:
//   - string: Standard output followed by standard error.
func (e Ended) Output() string { return e.Stdout + e.Stderr }

// RunToEnd runs the server a second time and waits until it ends by itself.
//
// params:
//   - t: The running test.
//   - launch: Its settings. Files and HTTPPort have no effect; HEALTH_PORT must be free if it is set.
//
// return:
//   - Ended: The exit code and the output.
func (s *Server) RunToEnd(t testing.TB, launch Launch) Ended {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), startLimit)
	defer cancel()
	command, _ := s.process(ctx, launch)
	var stdout, stderr strings.Builder
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	ended := Ended{Stdout: stdout.String(), Stderr: stderr.String()}
	var exited *exec.ExitError
	switch {
	case ctx.Err() != nil:
		t.Fatalf("the server is still running after %v", startLimit)
	case strings.Contains(ended.Stderr, "Error response from daemon"), strings.Contains(ended.Stderr, "OCI runtime"):
		t.Fatalf("the container engine could not run the server: %s", ended.Stderr)
	case err != nil && !errors.As(err, &exited):
		t.Fatalf("run the server: %v", err)
	}
	ended.Code = command.ProcessState.ExitCode()
	return ended
}

// Refuses asserts that the server does not start with the given settings and ends with exit code 1.
//
// params:
//   - t: The running test.
//   - launch: The settings, as for RunToEnd.
func (s *Server) Refuses(t testing.TB, launch Launch) {
	t.Helper()
	if ended := s.RunToEnd(t, launch); ended.Code != 1 {
		t.Errorf("the server ended with exit code %d, want 1", ended.Code)
	}
}

// Accepts asserts that the server starts with the given settings and answers requests. It keeps running until its container
// ends. Nobody listens to its output: a command that stays connected for that would have to be killed in the end, and it is up
// to the engine what then becomes of its side of the connection.
//
// params:
//   - t: The running test.
//   - launch: The settings, as for RunToEnd.
//
// return:
//   - *DB: A client for the new server. Its HTTP field must not be used, because the port is not published.
func (s *Server) Accepts(t testing.TB, launch Launch) *DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), engineLimit)
	defer cancel()
	// The server has a bucket of its own, like every other one, unless the test chooses one.
	endpoints := s.endpoints
	if bucket, chosen := launch.Env["BLOB_BUCKET"]; chosen {
		endpoints.Bucket = bucket
	} else {
		endpoints.Bucket = newStorage(t, endpoints).newBucket()
	}
	command, prefix := s.process(ctx, launch, "--detach", "--env", "BLOB_BUCKET="+endpoints.Bucket)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("run the server: %v: %s", err, output)
	}

	endpoints.SubjectPrefix = prefix
	conn := Dial(t, endpoints)
	Eventually(t, startLimit, "the server answers", func() error {
		_, err := conn.Request(prefix+".config.getShardCount", nil, time.Second)
		return err
	})
	return Connect(t, endpoints)
}
