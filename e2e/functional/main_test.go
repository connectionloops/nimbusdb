// Package functional checks every operation, status code and header rule of the wire contract, one at a time.
//
// Tests that only talk to NimbusDb use the shared stack. Tests that need their own configuration, or that stop or
// freeze something, start a private lab.
package functional

import (
	"testing"

	"nimbusdb-e2e/harness"
)

// TestMain refuses to start without a stack and a server image.
func TestMain(m *testing.M) {
	harness.RunSuite(m, harness.SharedStackIsUp, harness.ServerImageExists)
}
