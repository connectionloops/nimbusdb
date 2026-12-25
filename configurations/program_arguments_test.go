package configurations

import (
	"os"
	"strings"
	"testing"
)

// TestParseArguments checks every flag in its long and short form.
func TestParseArguments(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want ProgramArguments
	}{
		{"nil", nil, ProgramArguments{Mode: "single"}},
		{"none", []string{}, ProgramArguments{Mode: "single"}},
		{"mode", []string{"-mode", "distributed"}, ProgramArguments{Mode: "distributed"}},
		{"mode with two dashes", []string{"--mode", "distributed"}, ProgramArguments{Mode: "distributed"}},
		{"m", []string{"-m", "distributed"}, ProgramArguments{Mode: "distributed"}},
		{"config", []string{"-config", "a.yml"}, ProgramArguments{Mode: "single", ConfigPath: "a.yml"}},
		{"c", []string{"-c", "a.yml"}, ProgramArguments{Mode: "single", ConfigPath: "a.yml"}},
		{"default config given explicitly", []string{"-config", DefaultConfigPath},
			ProgramArguments{Mode: "single", ConfigPath: DefaultConfigPath}},
		{"version", []string{"--version"}, ProgramArguments{Mode: "single", Version: true}},
		{"v", []string{"-v"}, ProgramArguments{Mode: "single", Version: true}},
		{"several", []string{"-m=single", "-c=a.yml", "-v"},
			ProgramArguments{Mode: "single", ConfigPath: "a.yml", Version: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseArguments(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if *got != tt.want {
				t.Errorf("got %+v, want %+v", *got, tt.want)
			}
		})
	}
}

// TestParseArguments_Help checks that the help message lists the flags on stdout.
func TestParseArguments_Help(t *testing.T) {
	for _, flagName := range []string{"-help", "-h"} {
		t.Run(flagName, func(t *testing.T) {
			stdout := redirectStdout(t)
			got, err := ParseArguments([]string{flagName})
			if err != nil {
				t.Fatal(err)
			}
			if !got.Help {
				t.Error("Help = false")
			}
			printed, err := os.ReadFile(stdout)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"-mode", "-config", DefaultConfigPath, "-version"} {
				if !strings.Contains(string(printed), want) {
					t.Errorf("help message %q does not contain %q", printed, want)
				}
			}
		})
	}
}

// redirectStdout points os.Stdout to a file until the test ends and returns the path of the file.
func redirectStdout(t *testing.T) string {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	t.Cleanup(func() {
		os.Stdout = stdout
		_ = file.Close()
	})
	os.Stdout = file
	return file.Name()
}

// TestParseArguments_Invalid checks arguments that must be refused.
func TestParseArguments_Invalid(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"unknown mode", []string{"-mode", "cluster"}, `invalid mode "cluster"`},
		{"empty mode", []string{"-mode", ""}, "invalid mode"},
		{"empty config path", []string{"-config", ""}, "must not be empty"},
		{"unknown flag", []string{"-port", "1"}, "-port"},
		{"flag without value", []string{"-config"}, "needs an argument"},
		{"argument without dashes", []string{"mode=distributed"}, `unexpected argument "mode=distributed"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redirectStderr(t) // the flag package prints the usage there
			_, err := ParseArguments(tt.args)
			requireError(t, err, tt.want)
		})
	}
}

// TestProgramArguments_GetMode checks that case and surrounding spaces do not matter.
func TestProgramArguments_GetMode(t *testing.T) {
	for input, want := range map[string]string{
		"single":        ModeSingle,
		"SINGLE":        ModeSingle,
		" Distributed ": ModeDistributed,
	} {
		arguments := ProgramArguments{Mode: input}
		if got := arguments.GetMode(); got != want {
			t.Errorf("GetMode() for %q = %q, want %q", input, got, want)
		}
		if err := arguments.Validate(); err != nil {
			t.Errorf("Validate() for %q: %v", input, err)
		}
	}
}
