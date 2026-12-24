package main

import (
	"os"
	"strings"
	"testing"
)

// TestMain_ExitsWithTheCodeOfRun runs main with arguments that end at once: an unknown
// flag fails, --version succeeds. Serving is tested in package app.
func TestMain_ExitsWithTheCodeOfRun(t *testing.T) {
	originalArgs, originalExit := os.Args, exit
	defer func() { os.Args, exit = originalArgs, originalExit }()

	for argument, want := range map[string]int{"--version": 0, "--no-such-flag": 1} {
		code := -1
		exit = func(c int) { code = c }
		os.Args = []string{"nimbusdb", argument}

		main()

		if code != want {
			t.Errorf("nimbusdb %s exited with %d, want %d", argument, code, want)
		}
	}
}

func TestBannerIsEmbedded(t *testing.T) {
	if strings.TrimSpace(banner) == "" {
		t.Error("the banner is empty")
	}
}
