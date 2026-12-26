package functional

import (
	"fmt"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
)

// TestBinaryFidelity writes and reads bodies from nothing to the largest that fits one NATS message.
func TestBinaryFidelity(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	largest := db.LargestWrite(bucket, "largest")

	for _, size := range []int{0, 1, 2, 255, 256, 4095, 4096, 4097, 65535, 65536, 65537, largest / 2, largest - 1, largest} {
		t.Run(fmt.Sprintf("%d bytes", size), func(t *testing.T) {
			db := db.For(t)
			body := harness.RandomBytes(size)
			db.Write(bucket, "largest", body).IsAcknowledged()
			db.Read(bucket, "largest").Returns(body)
			db.Storage.Holds(bucket, harness.Point("largest"), body)
		})
	}
	t.Run("every byte value", func(t *testing.T) {
		db := db.For(t)
		body := make([]byte, 256)
		for i := range body {
			body[i] = byte(i)
		}
		db.Write(bucket, "bytes", body, harness.CreateOnly()).IsAcknowledged()
		db.Read(bucket, "bytes").Returns(body)
	})
}

// TestObjectsTooLargeForOneReply covers 413. Such objects can only come from somebody who writes to the storage directly.
func TestObjectsTooLargeForOneReply(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	limit := int(db.Conn.MaxPayload())

	for _, size := range []int{limit, limit + 1, 20 * limit} {
		db.Storage.Put(bucket, harness.Point("big"), make([]byte, size))
		db.Read(bucket, "big").FailsWith(harness.TooLarge)
	}
	db.Write(bucket, "big", []byte("small again")).IsAcknowledged()
	db.Read(bucket, "big").Returns([]byte("small again"))
}

// TestSizesAroundTheReplyLimit walks byte by byte to the documented limit, max_payload minus 31 bytes for the reply
// header. Every object up to it must be returned, every larger one refused.
func TestSizesAroundTheReplyLimit(t *testing.T) {
	t.Parallel()
	db := harness.OpenShared(t)
	bucket := db.NewBucket()
	limit := int(db.Conn.MaxPayload()) - 31

	for size := limit - 5; size <= limit+5; size++ {
		body := harness.RandomBytes(size)
		// Each size has a name of its own, because the server may remember what it has read.
		file := fmt.Sprint(size)
		db.Storage.Put(bucket, harness.Point(file), body)
		if reply := db.Read(bucket, file); size <= limit {
			reply.Returns(body)
		} else {
			reply.FailsWith(harness.TooLarge)
		}
	}
}

// TestTheReplyLimitFollowsNATS repeats the walk at another max_payload, and once more after NATS came back with a lower
// one. Objects that could be read before are too large then, also those that the server has in its cache.
func TestTheReplyLimitFollowsNATS(t *testing.T) {
	t.Parallel()
	const before, after = 100_000, 50_000
	config := func(maxPayload int) string { return fmt.Sprintf("port: 4222\nmax_payload: %d\n", maxPayload) }
	lab := harness.NewSecuredLab(t, harness.NATSAccess{Config: config(before)})
	server := lab.StartServer(nil)
	db := server.Connect()
	bucket := db.NewBucket()
	line := [][]byte{[]byte("small"), harness.RandomBytes(before - harness.LineWriteReserve), harness.RandomBytes(after - harness.LineWriteReserve)}
	for i, body := range line {
		db.LineWrite(bucket, "line", body).IsStoredAt(i + 1)
	}
	db.LineWrite(bucket, "line", make([]byte, before-harness.LineWriteReserve+1)).FailsWith(harness.TooLarge)
	db.LineRead(bucket, "line").Holds(line...).EndsWith(4, true)
	bodies := map[int][]byte{}
	for _, limit := range []int{before - 31, after - 31} {
		for size := limit - 1; size <= limit+1; size++ {
			bodies[size] = harness.RandomBytes(size)
			db.Storage.Put(bucket, harness.Point(fmt.Sprint(size)), bodies[size])
		}
	}
	check := func(limit int) {
		for size, body := range bodies {
			if reply := db.Read(bucket, fmt.Sprint(size)); size <= limit {
				reply.Returns(body)
			} else {
				reply.FailsWith(harness.TooLarge)
			}
		}
	}
	check(before - 31)

	lab.ReconfigureNATS(config(after))
	lab.NATS.Stop()
	server.WaitUntilNotReady(20 * time.Second)
	lab.NATS.Start()
	server.WaitUntilReady()
	check(after - 31)
	db.LineRead(bucket, "line").Holds(line[0]).FailsWith(harness.TooLarge, 2)
	db.LineRead(bucket, "line", harness.From(2)).Holds().FailsWith(harness.TooLarge, 0)
	db.LineRead(bucket, "line", harness.From(3)).Holds(line[2]).EndsWith(4, true)
	db.LineWrite(bucket, "line", make([]byte, after-harness.LineWriteReserve+1)).FailsWith(harness.TooLarge)
	db.LineWrite(bucket, "line", line[2]).IsStoredAt(4)
}
