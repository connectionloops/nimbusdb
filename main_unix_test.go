//go:build unix

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// signalChildVariable marks the test process that plays the signalled server.
const signalChildVariable = "NIMBUSDB_TEST_SIGNAL_CHILD"

// The first SIGTERM only asks for a shutdown, the second one must end the process the
// default way. The test runs itself as a child process, which sends itself the signals.
func TestShutdownContext_SecondSignalEndsTheProcess(t *testing.T) {
	if os.Getenv(signalChildVariable) != "" {
		signalMyselfUntilDead(t)
		return
	}

	child := exec.Command(os.Args[0], "-test.run=^TestShutdownContext_SecondSignalEndsTheProcess$")
	child.Env = append(os.Environ(), signalChildVariable+"=1")
	output, err := child.CombinedOutput()

	var exitError *exec.ExitError
	if !errors.As(err, &exitError) {
		t.Fatalf("the child ended with %v, want death by SIGTERM. Output:\n%s", err, output)
	}
	status, ok := exitError.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGTERM {
		t.Fatalf("the child ended with %v, want death by SIGTERM. Output:\n%s", err, output)
	}
}

// signalMyselfUntilDead is the child process. It survives the first SIGTERM, which ends
// the context, and returns only if later ones do not end the process either.
func signalMyselfUntilDead(t *testing.T) {
	ctx, stop := shutdownContext()
	defer stop()

	sendSIGTERM(t)
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the first SIGTERM did not end the context")
	}

	// The default handling comes back shortly after the context has ended
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		sendSIGTERM(t)
		time.Sleep(10 * time.Millisecond)
	}
	t.Log("still alive after repeated SIGTERM")
}

// sendSIGTERM sends SIGTERM to this process.
func sendSIGTERM(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("kill failed: %v", err)
	}
}
