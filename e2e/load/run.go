package load

import (
	"sync"
	"sync/atomic"
	"time"
)

// maxOpen limits how many requests an open-loop run may have open, to protect the test process.
const maxOpen = 20_000

// Work performs one request and returns an error when it did not succeed. The number is different for each call.
type Work func(number int) error

// Measurement is the outcome of one load run.
type Measurement struct {
	// Elapsed is how long the run took, including the wait for the last replies.
	Elapsed time.Duration
	// Succeeded holds the latency of each successful request.
	Succeeded Latencies
	// Errors counts the failed requests by error text.
	Errors map[string]int
}

// recorder collects measurements from many goroutines.
type recorder struct {
	// mu guards the measurement.
	mu sync.Mutex
	// measurement is what has been recorded so far.
	measurement Measurement
}

// record books one request.
func (r *recorder) record(latency time.Duration, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.measurement.Errors[err.Error()]++
		return
	}
	r.measurement.Succeeded = append(r.measurement.Succeeded, latency)
}

// Closed keeps a fixed number of clients busy. Each sends its next request when the previous one is answered, so this
// finds the throughput at a given concurrency.
//
// params:
//   - work: The request to repeat.
//   - clients: How many clients run at the same time.
//   - duration: How long they start new requests.
//
// return:
//   - Measurement: Latencies and errors of all requests.
func Closed(work Work, clients int, duration time.Duration) Measurement {
	results := &recorder{measurement: Measurement{Errors: map[string]int{}}}
	var number atomic.Int64
	var running sync.WaitGroup
	started := time.Now()
	for range clients {
		running.Go(func() {
			for time.Since(started) < duration {
				sent := time.Now()
				err := work(int(number.Add(1)))
				results.record(time.Since(sent), err)
			}
		})
	}
	running.Wait()
	results.measurement.Elapsed = time.Since(started)
	return results.measurement
}

// Open sends requests at a fixed rate whether or not earlier ones are answered, like independent users do. Latency
// counts from the moment a request was due, so a stall also shows in the requests that had to wait behind it.
//
// params:
//   - work: The request to repeat.
//   - rate: Requests per second.
//   - duration: How long to send.
//
// return:
//   - Measurement: Latencies and errors of all requests.
func Open(work Work, rate float64, duration time.Duration) Measurement {
	results := &recorder{measurement: Measurement{Errors: map[string]int{}}}
	room := make(chan struct{}, maxOpen)
	var running sync.WaitGroup
	started := time.Now()
	for number := range int(rate * duration.Seconds()) {
		due := started.Add(time.Duration(float64(number) / rate * float64(time.Second)))
		time.Sleep(time.Until(due))
		room <- struct{}{}
		running.Go(func() {
			defer func() { <-room }()
			err := work(number)
			results.record(time.Since(due), err)
		})
	}
	running.Wait()
	results.measurement.Elapsed = time.Since(started)
	return results.measurement
}

// Failed returns the number of failed requests.
//
// return:
//   - int: The sum over all errors.
func (m Measurement) Failed() int {
	total := 0
	for _, count := range m.Errors {
		total += count
	}
	return total
}

// Throughput returns the successful requests per second.
//
// return:
//   - float64: Requests per second.
func (m Measurement) Throughput() float64 {
	return float64(len(m.Succeeded)) / m.Elapsed.Seconds()
}
