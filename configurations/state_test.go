package configurations

import (
	"slices"
	"testing"
)

// TestState_KeepsItsOwnCopy checks that neither the input nor a returned slice gives access to the state.
func TestState_KeepsItsOwnCopy(t *testing.T) {
	input := []uint16{1, 2, 3}
	state := NewState(input)

	input[0] = 99
	state.GetShardIDs()[1] = 99

	if got := state.GetShardIDs(); !slices.Equal(got, []uint16{1, 2, 3}) {
		t.Errorf("GetShardIDs() = %v, want [1 2 3]", got)
	}
}

// TestState_WithoutShards checks an empty and a nil state.
func TestState_WithoutShards(t *testing.T) {
	if got := NewState([]uint16{}).GetShardIDs(); len(got) != 0 {
		t.Errorf("empty state returned %v", got)
	}
	var state *State
	if got := state.GetShardIDs(); got != nil {
		t.Errorf("nil state returned %v", got)
	}
}
