package harness

import (
	"context"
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

// engine is the container command line: docker or podman, chosen like in the Makefile. Both understand every command and
// flag used here; keep it that way.
var engine = sync.OnceValue(func() string {
	if configured := Setting("E2E_CONTAINER_CLI", ""); configured != "" {
		return configured
	}
	if _, err := exec.LookPath("docker"); err == nil {
		return "docker"
	}
	return "podman"
})

// engineLimit bounds every container command, also one that has to download an image first. An engine that no longer answers
// must fail the test and not collect more and more commands that wait for it.
const engineLimit = 3 * time.Minute

// engineInterval is the pause between two questions to the engine about the same container. Each is a program of its own and a
// new connection to the engine, so tests that wait must not ask as often as they ask the server.
const engineInterval = 500 * time.Millisecond

// runEngine runs one container command and returns its trimmed output.
func runEngine(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), engineLimit)
	defer cancel()
	output, err := exec.CommandContext(ctx, engine(), args...).CombinedOutput()
	text := strings.TrimSpace(string(output))
	if ctx.Err() != nil {
		return text, fmt.Errorf("%s %s: no answer within %v", engine(), args[0], engineLimit)
	}
	if err != nil {
		return text, fmt.Errorf("%s %s: %w: %s", engine(), args[0], err, text)
	}
	return text, nil
}

// Container is one container that a test controls.
type Container struct {
	// Name is the unique name of the container.
	Name string
	// HostPort is where the published port is reachable on 127.0.0.1. It stays the same across restarts.
	HostPort int

	// t is the test that owns the container.
	t testing.TB
	// paused is true between Pause and Unpause.
	paused bool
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
	// options are extra flags for the run command.
	options []string
	// files are placed in FileDirectory before the container starts, by name.
	files map[string]string
}

// startAttempts is how often a container is tried when somebody else takes the chosen port first.
const startAttempts = 5

// startContainer runs a container in a network and removes it when the test ends. When the test failed, the end of the
// container's log is printed first, for people to read; no assertion depends on it.
func startContainer(t testing.TB, network string, spec containerSpec) *Container {
	t.Helper()
	for attempt := 1; ; attempt++ {
		container := &Container{
			Name:     fmt.Sprintf("%s-%s-%04x", network, spec.role, rand.Uint32N(1<<16)),
			HostPort: freePort(t),
			t:        t,
		}
		err := container.run(network, spec)
		if err == nil {
			t.Cleanup(container.remove)
			return container
		}
		container.remove()
		if attempt == startAttempts || !portWasTaken(err) {
			t.Fatalf("start %s: %v", spec.role, err)
		}
	}
}

// run creates and starts the container. The host port is fixed because docker would otherwise pick a new one each time
// the container restarts.
func (c *Container) run(network string, spec containerSpec) error {
	args := []string{
		"create", "--name", c.Name, "--label", containerLabel,
		"--network", network, "--network-alias", spec.role,
		"--publish", fmt.Sprintf("127.0.0.1:%d:%d", c.HostPort, spec.port),
	}
	args = append(args, spec.options...)
	for name, value := range spec.env {
		args = append(args, "--env", name+"="+value)
	}
	if spec.entrypoint != "" {
		args = append(args, "--entrypoint", spec.entrypoint)
	}
	if len(spec.files) > 0 {
		// Docker copies nothing into a read-only container, except into a volume.
		args = append(args, "--volume", FileDirectory)
	}
	args = append(append(args, spec.image), spec.args...)
	if _, err := runEngine(args...); err != nil {
		return err
	}
	if len(spec.files) > 0 {
		if err := c.copyIn(spec.files); err != nil {
			return err
		}
	}
	_, err := runEngine("start", c.Name)
	return err
}

// copyIn places files in a container that has not started yet.
func (c *Container) copyIn(files map[string]string) error {
	source, err := os.MkdirTemp("", containerLabel)
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(source) }()
	for name, content := range files {
		// The server runs as another user, so everybody may read them.
		if err := os.WriteFile(filepath.Join(source, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	// The dot means the content of the directory, not the directory itself.
	_, err = runEngine("cp", source+"/.", c.Name+":"+FileDirectory)
	return err
}

// portWasTaken reports whether a container could not start because its host port is in use. Docker and podman word it
// differently.
func portWasTaken(err error) bool {
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "already in use") || strings.Contains(text, "already allocated") ||
		strings.Contains(text, "proxy already running")
}

// Printed returns what the program has printed so far. The wording of a log is not part of the contract. The tests look
// only for what the documentation promises: which stream it goes to, that it is JSON, and what must not be in it.
//
// return:
//   - stdout: The standard output.
//   - stderr: The standard error.
func (c *Container) Printed() (stdout, stderr string) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), engineLimit)
	defer cancel()
	command := exec.CommandContext(ctx, engine(), "logs", c.Name)
	var out, err strings.Builder
	command.Stdout, command.Stderr = &out, &err
	if failure := command.Run(); failure != nil {
		c.t.Fatalf("read the output of %s: %v", c.Name, failure)
	}
	return out.String(), err.String()
}

// remove deletes the container and its anonymous volumes. It is killed first, because podman would otherwise wait for a
// clean shutdown and docker has no flag to say how long. A paused container has to continue before it can die.
func (c *Container) remove() {
	if c.t.Failed() {
		if logs, err := runEngine("logs", "--tail", "40", c.Name); err == nil {
			c.t.Logf("last log lines of %s, to help you debug:\n%s", c.Name, logs)
		}
	}
	if c.paused {
		_, _ = runEngine("unpause", c.Name)
	}
	// This fails when it has already ended, which is fine.
	_, _ = runEngine("kill", c.Name)
	if _, err := runEngine("rm", "--force", "--volumes", c.Name); err != nil {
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
func (c *Container) Stop() { c.t.Helper(); c.must("stop", "-t", "2") }

// Start starts a stopped container again, with the same address and data. The old port may need a moment to be free.
func (c *Container) Start() {
	c.t.Helper()
	Eventually(c.t, 10*time.Second, c.Name+" starts", func() error {
		_, err := runEngine("start", c.Name)
		if err != nil && !portWasTaken(err) {
			c.t.Fatal(err)
		}
		return err
	})
}

// Pause freezes all processes. Connections stay open but nothing answers, like a hung machine.
func (c *Container) Pause() { c.t.Helper(); c.paused = true; c.must("pause") }

// Unpause lets a paused container continue.
func (c *Container) Unpause() { c.t.Helper(); c.must("unpause"); c.paused = false }

// Terminate sends SIGTERM and does not wait, which is how an orchestrator begins a shutdown.
func (c *Container) Terminate() { c.t.Helper(); c.Signal("TERM") }

// Kill ends the process at once, without any chance to clean up.
func (c *Container) Kill() { c.t.Helper(); c.Signal("KILL") }

// Signal sends a signal to the main process and does not wait for what it does.
//
// params:
//   - name: The signal without SIG, for example INT.
func (c *Container) Signal(name string) { c.t.Helper(); c.must("kill", "--signal", name) }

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
	eventually(c.t, limit, engineInterval, c.Name+" exits", func() error {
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

// ports remembers which host ports were handed out, so parallel tests of this process never get the same one.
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
	return eventually(t, limit, 50*time.Millisecond, what, check)
}

// eventually is Eventually with a pause of the caller's choice between two checks.
func eventually(t testing.TB, limit, pause time.Duration, what string, check func() error) time.Duration {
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
		time.Sleep(pause)
	}
}
