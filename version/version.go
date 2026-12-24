// Package version holds the build information of the binary.
package version

import (
	"fmt"
	"runtime"
)

// These variables are overwritten at build time with
// -ldflags "-X NimbusDb/version.Version=...", which works only for variables.
// Nothing changes them while the program runs.
var (
	// Version is the version of the application, set at build time
	Version = "dev"
	// Commit is the git commit SHA, set at build time
	Commit = "unknown"
	// BuildDate is the build date, set at build time
	BuildDate = "unknown"
	// GoVersion is the Go version used to build the application
	GoVersion = runtime.Version()
)

// GetVersion returns the version string.
//
// return:
//   - string: The version, for example "v1.4.0", or "dev" for a local build
func GetVersion() string {
	return Version
}

// GetFullVersion returns a detailed version string.
//
// return:
//   - string: Version, commit, build date and Go version in one line
func GetFullVersion() string {
	return fmt.Sprintf("%s (commit: %s, built: %s, go: %s)", Version, Commit, BuildDate, GoVersion)
}
