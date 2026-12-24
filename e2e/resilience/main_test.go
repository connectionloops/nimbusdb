// Package resilience breaks NATS, the object storage and NimbusDb itself, and checks that clients get honest answers
// meanwhile and that everything works again without any manual step.
//
// Every test has a private lab, so the shared stack is neither needed nor touched.
package resilience

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// recovery is how long NimbusDb may take to work again once its surroundings do.
const recovery = 30 * time.Second

// TestMain refuses to start without a server image.
func TestMain(m *testing.M) {
	harness.RunSuite(m, harness.ServerImageExists)
}

// worksOnEveryShard asserts that writes and reads succeed on all shards, so no subscription was left behind.
func worksOnEveryShard(t *testing.T, db *harness.DB, bucket string) {
	t.Helper()
	for shard := range db.Shards {
		file := fmt.Sprintf("check-%d", shard)
		body := harness.RandomBytes(100)
		db.Write(bucket, file, body, harness.OnShard(shard)).IsAcknowledged()
		db.Read(bucket, file, harness.OnShard(shard)).Returns(body)
	}
	if count := db.ShardCount(); count != db.Shards {
		t.Errorf("the server reports %d shards, before it was %d", count, db.Shards)
	}
}

// writesSucceedAgain waits until a write is acknowledged.
func writesSucceedAgain(t *testing.T, db *harness.DB, bucket string) {
	t.Helper()
	took := harness.Eventually(t, recovery, "writes succeed again", func() error {
		reply := db.Write(bucket, "recovery", []byte("x"))
		if reply.Err != nil || reply.Status != harness.OK {
			return errors.Join(fmt.Errorf("status %d", reply.Status), reply.Err)
		}
		return nil
	})
	t.Logf("recovered after %v", took.Round(time.Millisecond))
}
