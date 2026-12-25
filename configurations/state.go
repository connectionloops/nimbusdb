package configurations

import "slices"

// State represents the state of this node.
type State struct {
	// shardIDs lists the shards this node serves.
	shardIDs []uint16
}

// NewState creates a new State instance with a copy of the given shard IDs, so that
// later changes to the slice do not affect the state.
//
// params:
//   - shardIDs: The list of shard IDs assigned to this node
//
// return:
//   - *State: A new State instance
func NewState(shardIDs []uint16) *State {
	return &State{shardIDs: slices.Clone(shardIDs)}
}

// GetShardIDs returns a copy of the shard IDs assigned to this node, so that callers
// cannot change the state.
//
// return:
//   - []uint16: A copy of the shard IDs list. Nil if the state is nil.
func (s *State) GetShardIDs() []uint16 {
	if s == nil {
		return nil
	}
	return slices.Clone(s.shardIDs)
}
