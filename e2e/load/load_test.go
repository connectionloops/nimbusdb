package load

import (
	"errors"
	"slices"
	"testing"
	"time"

	"nimbusdb-e2e/harness"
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

// TestLedgerJudgesContent goes through every outcome of two or three writes and checks which contents are possible then.
func TestLedgerJudgesContent(t *testing.T) {
	const file = "folder/file"
	const ok, busy, silence = harness.OK, harness.Busy, 0
	for title, test := range map[string]struct {
		// replies are the outcomes of the writes, in order.
		replies []int
		// timeout is that of the ledger. With 0 a refused write may still arrive.
		timeout time.Duration
		// possible lists the writes that the object may hold.
		possible []int
		// missing says whether the object may not exist.
		missing bool
	}{
		"both acknowledged":          {[]int{ok, ok}, time.Minute, []int{1}, false},
		"the last one refused":       {[]int{ok, busy}, time.Minute, []int{0, 1}, false},
		"the last one unanswered":    {[]int{ok, silence}, time.Minute, []int{0, 1}, false},
		"the first one refused":      {[]int{busy, ok}, time.Minute, []int{1}, false},
		"the first one timed out":    {[]int{busy, ok}, 0, []int{0, 1}, false},
		"the first one unanswered":   {[]int{silence, ok}, time.Minute, []int{0, 1}, false},
		"refused between two others": {[]int{ok, busy, ok}, time.Minute, []int{2}, false},
		"none acknowledged":          {[]int{busy, silence}, time.Minute, []int{0, 1}, true},
	} {
		ledger := NewLedger("bucket", 200, test.timeout)
		var bodies [][]byte
		for _, status := range test.replies {
			body, answered := ledger.Write(file)
			bodies = append(bodies, body)
			if status != silence {
				answered(status)
			}
		}
		check := ledger.Read(file)
		for number, body := range bodies {
			if err := check(ok, body); (err == nil) != slices.Contains(test.possible, number) {
				t.Errorf("%s: write %d is judged as %v, possible are %v", title, number, err, test.possible)
			}
		}
		if err := check(harness.NotFound, nil); (err == nil) != test.missing {
			t.Errorf("%s: a missing object is judged as %v, possible %v", title, err, test.missing)
		}
	}
}

// TestLedgerFindsForeignAndDamagedContent feeds contents that no write of the object had.
func TestLedgerFindsForeignAndDamagedContent(t *testing.T) {
	ledger := NewLedger("bucket", 200, time.Minute)
	first, _ := ledger.Write("a")
	early := ledger.Read("a")
	second, _ := ledger.Write("a")
	other, _ := ledger.Write("b")
	damaged := slices.Clone(first)
	damaged[100]++
	for title, content := range map[string][]byte{
		"empty": nil, "foreign": other, "damaged": damaged, "cut": first[:150], "longer": append(slices.Clone(first), 'x'), "too new": second,
	} {
		if err := early(harness.OK, content); err == nil {
			t.Errorf("%s content is accepted", title)
		}
	}
	if err := early(harness.OK, first); err != nil {
		t.Errorf("the right content is refused: %v", err)
	}
}
