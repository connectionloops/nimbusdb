package harness

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// containerLabel marks everything the suite creates, so leftovers of a killed run are easy to find and remove.
const containerLabel = "nimbusdb-e2e"

// engine is the container command line: podman or docker. Both understand every command used here.
var engine = sync.OnceValue(func() string {
	if configured := Setting("E2E_CONTAINER_CLI", ""); configured != "" {
		return configured
	}
	if _, err := exec.LookPath("podman"); err == nil {
		return "podman"
	}
	return "docker"
})

// runEngine runs one container command and returns its trimmed output.
func runEngine(args ...string) (string, error) {
	output, err := exec.Command(engine(), args...).CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		return text, fmt.Errorf("%s %s: %w: %s", engine(), args[0], err, text)
	}
	return text, nil
}

// Container is one container that a test controls.
type Container struct {
	// Name is the unique name of the container.
	Name string

	// t is the test that owns the container.
	t testing.TB
}

// containerSpec describes a container before it runs.
type containerSpec struct {
	// role ends the container name and is its host name inside the lab network.
	role string
	// image is the image reference.
	image string
	// entrypoint replaces the entrypoint of the image when it is set.
	entrypoint string
	// args is the command.
	args []string
	// env holds the environment variables.
	env Env
	// port is the container port to publish.
	port int
	// hostPort is where the port is published on 127.0.0.1. It is fixed because docker would otherwise pick a new one
	// each time the container restarts.
	hostPort int
	// options are extra flags for the run command.
	options []string
	// file is copied to configFile before the container starts, unless it is empty.
	file string
}

// startContainer runs a container in a network and removes it when the test ends. When the test failed, the end of the
// container's log is printed first, for people to read; no assertion depends on it.
func startContainer(t testing.TB, network string, spec containerSpec) *Container {
	t.Helper()
	container := &Container{Name: fmt.Sprintf("%s-%s-%04x", network, spec.role, rand.Uint32N(1<<16)), t: t}
	args := []string{
		"create", "--name", container.Name, "--label", containerLabel,
		"--network", network, "--network-alias", spec.role,
		"--publish", fmt.Sprintf("127.0.0.1:%d:%d", spec.hostPort, spec.port),
	}
	args = append(args, spec.options...)
	for name, value := range spec.env {
		args = append(args, "--env", name+"="+value)
	}
	if spec.entrypoint != "" {
		args = append(args, "--entrypoint", spec.entrypoint)
	}
	args = append(append(args, spec.image), spec.args...)
	t.Cleanup(container.remove)
	if _, err := runEngine(args...); err != nil {
		t.Fatalf("create %s: %v", spec.role, err)
	}
	if spec.file != "" {
		container.copyIn(spec.file)
	}
	container.Start()
	return container
}

// copyIn places the configuration file in a container that has not started yet.
func (c *Container) copyIn(content string) {
	c.t.Helper()
	source := filepath.Join(c.t.TempDir(), "config.yml")
	// The server runs as another user, so everybody may read it.
	if err := os.WriteFile(source, []byte(content), 0o644); err != nil {
		c.t.Fatal(err)
	}
	if _, err := runEngine("cp", source, c.Name+":"+configFile); err != nil {
		c.t.Fatal(err)
	}
}

// Output returns what the program printed. Use it only for commands whose output is their result, such as --version.
//
// return:
//   - string: Standard output and standard error.
func (c *Container) Output() string { c.t.Helper(); return c.must("logs") }

// remove deletes the container and its anonymous volumes.
func (c *Container) remove() {
	if c.t.Failed() {
		if logs, err := runEngine("logs", "--tail", "40", c.Name); err == nil {
			c.t.Logf("last log lines of %s, to help you debug:\n%s", c.Name, logs)
		}
	}
	if _, err := runEngine("rm", "--force", "--volumes", "--time", "0", c.Name); err != nil {
		c.t.Logf("container %s was left behind: %v", c.Name, err)
	}
}

// must runs a container command that has to work for the test to make sense.
func (c *Container) must(args ...string) string {
	c.t.Helper()
	output, err := runEngine(append(args, c.Name)...)
	if err != nil {
		c.t.Fatal(err)
	}
	return output
}

// Stop shuts the container down, giving it two seconds before it is killed.
func (c *Container) Stop() { c.t.Helper(); c.must("stop", "--time", "2") }

// Start starts a stopped container again, with the same address and data.
func (c *Container) Start() { c.t.Helper(); c.must("start") }

// Pause freezes all processes. Connections stay open but nothing answers, like a hung machine.
func (c *Container) Pause() { c.t.Helper(); c.must("pause") }

// Unpause lets a paused container continue.
func (c *Container) Unpause() { c.t.Helper(); c.must("unpause") }

// Terminate sends SIGTERM and does not wait, which is how an orchestrator begins a shutdown.
func (c *Container) Terminate() { c.t.Helper(); c.must("kill", "--signal", "TERM") }

// Kill ends the process at once, without any chance to clean up.
func (c *Container) Kill() { c.t.Helper(); c.must("kill", "--signal", "KILL") }

// Exec runs a command inside the container.
//
// params:
//   - command: The program and its arguments.
//
// return:
//   - string: The combined output.
func (c *Container) Exec(command ...string) string {
	c.t.Helper()
	output, err := runEngine(append([]string{"exec", c.Name}, command...)...)
	if err != nil {
		c.t.Fatal(err)
	}
	return output
}

// IsRunning reports whether the main process is alive.
//
// return:
//   - bool: True while the container runs.
func (c *Container) IsRunning() bool {
	c.t.Helper()
	return c.must("inspect", "--format", "{{.State.Running}}") == "true"
}

// ExitCode waits until the process has ended by itself.
//
// params:
//   - limit: The longest time to wait before the test fails.
//
// return:
//   - int: The exit code.
func (c *Container) ExitCode(limit time.Duration) int {
	c.t.Helper()
	Eventually(c.t, limit, c.Name+" exits", func() error {
		if c.IsRunning() {
			return errors.New("it is still running")
		}
		return nil
	})
	code, err := strconv.Atoi(c.must("inspect", "--format", "{{.State.ExitCode}}"))
	if err != nil {
		c.t.Fatalf("exit code of %s: %v", c.Name, err)
	}
	return code
}

// ports remembers which host ports were handed out, so parallel tests never get the same one.
var ports sync.Map

// freePort picks an unused TCP port on the loopback interface.
func freePort(t testing.TB) int {
	t.Helper()
	for {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("find a free port: %v", err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		if _, taken := ports.LoadOrStore(port, true); !taken {
			return port
		}
	}
}

// Eventually repeats a check until it passes and fails the test when it does not pass in time.
//
// params:
//   - t: The running test.
//   - limit: How long the check may keep failing.
//   - what: What is awaited, for the failure message.
//   - check: Returns nil once the condition holds.
//
// return:
//   - time.Duration: How long it took.
func Eventually(t testing.TB, limit time.Duration, what string, check func() error) time.Duration {
	t.Helper()
	started := time.Now()
	for {
		err := check()
		if err == nil {
			return time.Since(started)
		}
		if time.Since(started) > limit {
			t.Fatalf("waited %v until %s: %v", limit, what, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
