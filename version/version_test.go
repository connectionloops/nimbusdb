package version

import (
	"runtime"
	"testing"
)

func TestGetVersion(t *testing.T) {
	if got := GetVersion(); got != Version {
		t.Errorf("GetVersion() = %q, want %q", got, Version)
	}
}

func TestGetFullVersion(t *testing.T) {
	want := "dev (commit: unknown, built: unknown, go: " + runtime.Version() + ")"
	if got := GetFullVersion(); got != want {
		t.Errorf("GetFullVersion() = %q, want %q", got, want)
	}
}
