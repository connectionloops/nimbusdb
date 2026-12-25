package load

import (
	"errors"
	"fmt"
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

// TestLineLedgerJudgesLines writes five objects, of which the server has acknowledged some, and checks which lines may be the
// result.
func TestLineLedgerJudgesLines(t *testing.T) {
	const unanswered = 0
	for title, test := range map[string]struct {
		// said holds the positions in the replies to the writes, in the order of sending.
		said []int
		// line lists which write is at each position, and good says whether that is right.
		line []int
		good bool
	}{
		"all acknowledged":            {[]int{1, 2, 3}, []int{0, 1, 2}, true},
		"unanswered and stored":       {[]int{1, unanswered, 3}, []int{0, 1, 2}, true},
		"unanswered and not stored":   {[]int{1, unanswered, 2}, []int{0, 2}, true},
		"unanswered and stored later": {[]int{1, unanswered, 2}, []int{0, 2, 1}, true},
		"nothing at all":              {nil, nil, true},
		"lost at the end":             {[]int{1, 2, 3}, []int{0, 1}, false},
		"lost in the middle":          {[]int{1, 2, 3}, []int{0, 2}, false},
		"stored twice":                {[]int{1, 2, unanswered}, []int{0, 1, 1}, false},
		"unanswered and stored twice": {[]int{1, unanswered, 4}, []int{0, 1, 1, 2}, false},
		"other position":              {[]int{1, 3, 2}, []int{0, 1, 2}, false},
		"order of the replies":        {[]int{1, 3, 2}, []int{0, 2, 1}, false},
		"position given twice":        {[]int{1, 1}, []int{0, 1}, false},
		"more than was sent":          {[]int{1}, []int{0, 7}, false},
	} {
		ledger := NewLineLedger("bucket", 200)
		for _, position := range test.said {
			_, acknowledged := ledger.Write("line")
			time.Sleep(time.Microsecond)
			if position != unanswered {
				acknowledged(position)
			}
			time.Sleep(time.Microsecond)
		}
		var objects [][]byte
		for _, number := range test.line {
			objects = append(objects, numberedContent("line", number, 200))
		}
		if err := ledger.Judge("line", objects); (err == nil) != test.good {
			t.Errorf("%s: judged as %v", title, err)
		}
	}
	ledger := NewLineLedger("bucket", 200)
	body, _ := ledger.Write("line")
	for title, content := range map[string][]byte{
		"foreign": numberedContent("other", 0, 200), "cut": body[:100], "empty": {}, "longer": fmt.Append(body, "x"),
	} {
		if ledger.Judge("line", [][]byte{content}) == nil {
			t.Errorf("%s content is accepted", title)
		}
	}
}
