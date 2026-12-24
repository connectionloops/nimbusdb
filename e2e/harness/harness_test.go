package harness

import "testing"

// TestLabServesNATSAndStorage proves that a lab is usable before any server test relies on it.
func TestLabServesNATSAndStorage(t *testing.T) {
	lab := NewLab(t)
	storage := newStorage(t, lab.endpoints)
	bucket := storage.NewBucket()
	storage.Put(bucket, "a/b.txt", []byte("hello"))
	storage.Holds(bucket, "a/b.txt", []byte("hello"))
	lab.NATS.Stop()
	lab.NATS.Start()
	lab.WaitForNATS()
	lab.Storage.Pause()
	lab.Storage.Unpause()
	lab.WaitForStorage()
	storage.Holds(bucket, "a/b.txt", []byte("hello"))
}
