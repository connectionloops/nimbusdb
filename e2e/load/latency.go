package load

import (
	"fmt"
	"math"
	"slices"
	"time"
)

// Latencies is a list of measured durations. Every value is kept, so percentiles are exact.
type Latencies []time.Duration

// Percentile returns the value that this share of all measurements does not exceed.
//
// params:
//   - percent: The percentile, from 0 to 100.
//
// return:
//   - time.Duration: The percentile, 0 when nothing was measured.
func (l Latencies) Percentile(percent float64) time.Duration {
	if len(l) == 0 {
		return 0
	}
	sorted := slices.Clone(l)
	slices.Sort(sorted)
	rank := int(math.Ceil(percent / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

// Summary formats the usual percentiles.
//
// return:
//   - string: For example "p50 1.2ms p99 8.4ms max 20ms".
func (l Latencies) Summary() string {
	return fmt.Sprintf("p50 %v p99 %v max %v", short(l.Percentile(50)), short(l.Percentile(99)), short(l.Percentile(100)))
}

// short rounds a duration for people.
func short(d time.Duration) time.Duration { return d.Round(10 * time.Microsecond) }
