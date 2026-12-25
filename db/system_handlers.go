package db

import (
	"NimbusDb/metrics"

	"github.com/nats-io/nats.go"
)

// getShardCount handles requests for the current shard count.
// It responds with the shard count from the configuration.
// The answer never changes while the process runs, so it is encoded once in NewServer.
func (s *Server) getShardCount(msg *nats.Msg) {
	req := request{msg: msg, operation: metrics.OperationGetShardCount, received: s.now()}
	s.reply(req, response{status: SuccessCode, body: s.shardCountBody})
}
