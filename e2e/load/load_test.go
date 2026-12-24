package load

import (
	"errors"
	"testing"
	"time"
)

// TestPercentiles pins the definition of a percentile, because every threshold depends on it.
func TestPercentiles(t *testing.T) {
	var latencies Latencies
	for i := 100; i >= 1; i-- {
		latencies = append(latencies, time.Duration(i))
	}
	for percent, want := range map[float64]time.Duration{0: 1, 1: 1, 50: 50, 95: 95, 99: 99, 99.5: 100, 100: 100} {
		if got := latencies.Percentile(percent); got != want {
			t.Errorf("p%v is %d, want %d", percent, got, want)
		}
	}
	if got := Latencies(nil).Percentile(99); got != 0 {
		t.Errorf("p99 of nothing is %d, want 0", got)
	}
}

// TestClosedCountsEverything checks that each request is booked once, as a success or as an error.
func TestClosedCountsEverything(t *testing.T) {
	result := Closed(func(number int) error {
		time.Sleep(time.Millisecond)
		if number%2 == 0 {
			return errors.New("even")
		}
		return nil
	}, 4, 50*time.Millisecond)
	if ok, failed := len(result.Succeeded), result.Failed(); ok == 0 || ok-failed > 4 || failed-ok > 4 {
		t.Errorf("%d successes and %d errors, want about the same number", ok, failed)
	}
}

// TestOpenChargesStallsToTheRequestsBehindThem checks that latency starts when a request was due. Measuring from the
// moment it was really sent would hide every stall of the sender.
func TestOpenChargesStallsToTheRequestsBehindThem(t *testing.T) {
	const rate, requests = 1000, 100
	result := Open(func(int) error { time.Sleep(20 * time.Millisecond); return nil }, rate, requests*time.Second/rate)
	if len(result.Succeeded) != requests {
		t.Fatalf("%d requests, want %d", len(result.Succeeded), requests)
	}
	if fastest := result.Succeeded.Percentile(0); fastest < 20*time.Millisecond {
		t.Errorf("the fastest request took %v although each one takes 20ms", fastest)
	}
}
