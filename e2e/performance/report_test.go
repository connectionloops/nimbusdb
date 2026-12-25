package performance

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	"nimbusdb-e2e/harness"
	"nimbusdb-e2e/load"
)

// report is the JSON file of one run.
type report struct {
	// StartedAt is when the run began.
	StartedAt time.Time `json:"startedAt"`
	// Client describes the machine that generated the load. Numbers from different machines cannot be compared.
	Client machine `json:"client"`
	// ServerImage is the implementation under test, as far as the suite knows.
	ServerImage string `json:"serverImage"`
	// Settings is what the run was configured to do.
	Settings settings `json:"settings"`
	// Results has one entry per scenario and target.
	Results []result `json:"results"`
	// Overhead compares NimbusDb with the storage alone.
	Overhead []overhead `json:"overhead"`
}

// machine describes where the load came from.
type machine struct {
	// OS is the operating system.
	OS string `json:"os"`
	// Arch is the processor architecture.
	Arch string `json:"arch"`
	// CPUs is the number of logical processors.
	CPUs int `json:"cpus"`
}

// result is the outcome of one scenario against one target.
type result struct {
	// Scenario names the kind of load.
	Scenario string `json:"scenario"`
	// Target is nimbusdb or storage.
	Target string `json:"target"`
	// Succeeded is the number of successful requests.
	Succeeded int `json:"succeeded"`
	// Failed is the number of other requests.
	Failed int `json:"failed"`
	// RefusedPercent is the share of all requests that were answered with 503. They are part of Failed.
	RefusedPercent float64 `json:"refusedPercent"`
	// MayRefuse says that a 503 is a finding of this scenario and no failure of the run.
	MayRefuse bool `json:"mayRefuse,omitempty"`
	// Errors counts the failures by reason.
	Errors map[string]int `json:"errors,omitempty"`
	// Throughput is successful requests per second.
	Throughput float64 `json:"throughputPerSecond"`
	// P50, P95, P99 and Max are latencies of the successful requests in milliseconds. Read them together with Failed:
	// failures are not in them.
	P50 float64 `json:"p50Ms"`
	P95 float64 `json:"p95Ms"`
	P99 float64 `json:"p99Ms"`
	Max float64 `json:"maxMs"`
}

// overhead is what NimbusDb adds to the storage in one scenario.
type overhead struct {
	// Scenario names the kind of load.
	Scenario string `json:"scenario"`
	// AddedP50 and AddedP99 are the extra latency in milliseconds.
	AddedP50 float64 `json:"addedP50Ms"`
	AddedP99 float64 `json:"addedP99Ms"`
	// ThroughputRatio is the throughput of NimbusDb divided by that of the storage. It is missing for the open loop, where
	// both get the same number of requests.
	ThroughputRatio float64 `json:"throughputRatio,omitempty"`
}

// newResult turns a measurement into a line of the report.
func newResult(scenario, target string, m load.Measurement) result {
	milliseconds := func(percent float64) float64 {
		return float64(m.Succeeded.Percentile(percent).Microseconds()) / 1000
	}
	// A run without any request has no share.
	requests := max(1, len(m.Succeeded)+m.Failed())
	return result{
		Scenario: scenario, Target: target, Succeeded: len(m.Succeeded), Failed: m.Failed(), Errors: m.Errors,
		RefusedPercent: 100 * float64(m.Errors[refusal]) / float64(requests),
		Throughput:     m.Throughput(), P50: milliseconds(50), P95: milliseconds(95), P99: milliseconds(99), Max: milliseconds(100),
	}
}

// compare computes the overhead for every scenario that ran against both targets.
func compare(results []result) []overhead {
	baseline := map[string]result{}
	for _, r := range results {
		if r.Target == "storage" {
			baseline[r.Scenario] = r
		}
	}
	var all []overhead
	for _, r := range results {
		storage, known := baseline[r.Scenario]
		if r.Target == "storage" || !known || storage.Throughput == 0 {
			continue
		}
		added := overhead{Scenario: r.Scenario, AddedP50: r.P50 - storage.P50, AddedP99: r.P99 - storage.P99}
		if r.Scenario != openLoop {
			added.ThroughputRatio = r.Throughput / storage.Throughput
		}
		all = append(all, added)
	}
	return all
}

// publish writes the JSON file and logs the same numbers as a table.
func publish(t *testing.T, started time.Time, s settings, results []result) {
	t.Helper()
	full := report{
		StartedAt: started.UTC(), Client: machine{runtime.GOOS, runtime.GOARCH, runtime.NumCPU()},
		ServerImage: harness.ServerImage(), Settings: s, Results: results, Overhead: compare(results),
	}
	content, err := json.MarshalIndent(full, "", "  ")
	if err != nil {
		t.Fatalf("encode report: %v", err)
	}
	path := harness.Setting("E2E_PERF_REPORT", filepath.Join("..", "reports", "performance.json"))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("create report directory: %v", err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("write report: %v", err)
	}

	var table strings.Builder
	writer := tabwriter.NewWriter(&table, 0, 0, 2, ' ', tabwriter.AlignRight)
	line := func(format string, values ...any) { _, _ = fmt.Fprintf(writer, format+"\t\n", values...) }
	line("scenario\ttarget\treq/s\tp50 ms\tp95 ms\tp99 ms\tfailed\t503 %%\tmax ms")
	for _, r := range results {
		line("%s\t%s\t%.0f\t%.2f\t%.2f\t%.2f\t%d\t%.1f\t%.2f", r.Scenario, r.Target, r.Throughput, r.P50, r.P95, r.P99, r.Failed, r.RefusedPercent, r.Max)
	}
	for _, o := range full.Overhead {
		ratio := ""
		if o.ThroughputRatio > 0 {
			ratio = fmt.Sprintf("×%.2f", o.ThroughputRatio)
		}
		line("%s\toverhead\t%s\t%+.2f\t\t%+.2f\t\t\t", o.Scenario, ratio, o.AddedP50, o.AddedP99)
	}
	_ = writer.Flush()
	absolute, _ := filepath.Abs(path)
	t.Logf("%d byte objects, %d clients, %.0f%% reads, %v per run\n%s\nreport: %s",
		s.ObjectSize, s.Clients, 100*s.ReadShare, s.Duration, table.String(), absolute)
	for _, r := range results {
		for _, reason := range slices.Sorted(maps.Keys(r.Errors)) {
			t.Logf("%s on %s: %d × %s", r.Scenario, r.Target, r.Errors[reason], reason)
		}
	}
}
