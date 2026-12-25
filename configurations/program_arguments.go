package configurations

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

// ProgramArguments holds all command-line arguments for the application.
// These typically control the runtime behavior of the application.
// These values are specific to each node in a NimbusDb cluster.
type ProgramArguments struct {
	// Mode specifies the operation mode of the application.
	// Valid values: "single", "distributed"
	Mode string

	// ConfigPath is the path given with -config, or empty when the flag was not given.
	// Pass it to Load as it is: a given path must exist, the default one is optional.
	ConfigPath string

	// Help is true when the help message was asked for. ParseArguments has already printed it.
	Help bool

	// Version is true when the version information was asked for.
	Version bool
}

const (
	// ModeSingle represents single-node operation mode
	ModeSingle = "single"

	// ModeDistributed represents distributed operation mode
	ModeDistributed = "distributed"

	// DefaultMode is the default operation mode
	DefaultMode = ModeSingle

	// DefaultConfigPath is the configuration file used when no path is given
	DefaultConfigPath = ".config.yml"
)

// ParseArguments parses command-line arguments and returns a ProgramArguments struct.
// It validates all arguments and prints the help message to stdout if it was asked for.
//
// params:
//   - args: Command-line arguments without the program name (typically os.Args[1:]).
//
// return:
//   - *ProgramArguments: The parsed and validated arguments.
//   - error: An error if parsing or validation fails.
func ParseArguments(args []string) (*ProgramArguments, error) {
	parsedArgs := &ProgramArguments{}
	fs := flag.NewFlagSet("nimbusdb", flag.ContinueOnError)

	// An empty path would silently mean "not given", e.g. for -config "$UNSET_VARIABLE"
	setConfigPath := func(path string) error {
		if path == "" {
			return errors.New("the path must not be empty")
		}
		parsedArgs.ConfigPath = path
		return nil
	}

	fs.StringVar(&parsedArgs.Mode, "mode", DefaultMode, "Operation mode: single or distributed")
	fs.StringVar(&parsedArgs.Mode, "m", DefaultMode, "Shorthand for -mode")
	fs.Func("config", "Path to configuration YAML file (default "+DefaultConfigPath+", if it exists)", setConfigPath)
	fs.Func("c", "Shorthand for -config", setConfigPath)
	fs.BoolVar(&parsedArgs.Help, "help", false, "Display help message")
	fs.BoolVar(&parsedArgs.Help, "h", false, "Shorthand for -help")
	fs.BoolVar(&parsedArgs.Version, "version", false, "Display version information")
	fs.BoolVar(&parsedArgs.Version, "v", false, "Shorthand for -version")

	if err := fs.Parse(args); err != nil {
		return nil, fmt.Errorf("failed to parse arguments: %w", err)
	}
	if fs.NArg() > 0 {
		return nil, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err := parsedArgs.Validate(); err != nil {
		return nil, err
	}

	if parsedArgs.Help {
		fs.SetOutput(os.Stdout)
		fs.Usage()
	}
	return parsedArgs, nil
}

// Validate validates all fields in ProgramArguments.
//
// return:
//   - error: An error if validation fails, nil otherwise.
func (pa *ProgramArguments) Validate() error {
	switch pa.GetMode() {
	case ModeSingle, ModeDistributed:
		return nil
	default:
		return fmt.Errorf("invalid mode %q: must be %s or %s", pa.Mode, ModeSingle, ModeDistributed)
	}
}

// GetMode returns the normalized mode value (lowercase, trimmed).
//
// return:
//   - string: The normalized mode value.
func (pa *ProgramArguments) GetMode() string {
	return strings.ToLower(strings.TrimSpace(pa.Mode))
}
