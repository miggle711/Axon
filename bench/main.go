// Command bench measures end-to-end throughput of a running Axon stack:
// it submits N runs at once and times how long until every one has
// completed. It deliberately speaks only HTTP to the engine, so it
// measures the real path (engine -> queue -> worker -> webhook), and
// knows nothing about how many workers are running; bench/run.sh
// varies that.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

// workload is a 3-step pipeline: tool -> llm -> tool. The llm step is
// where a real provider's latency lives (the worker's stub provider
// simulates it with -stub-latency).
const workload = `{
  "name": "bench_pipeline",
  "steps": [
    {"id": "a", "type": "tool_call", "tool": "echo", "input_template": "{{user_input}}", "depends_on": []},
    {"id": "b", "type": "llm_call", "prompt_template": "summarize {{a.output}}", "depends_on": ["a"]},
    {"id": "c", "type": "tool_call", "tool": "echo", "input_template": "{{b.output}}", "depends_on": ["b"]}
  ]
}`

type result struct {
	Runs       int     `json:"runs"`
	ElapsedSec float64 `json:"elapsed_sec"`
	RunsPerSec float64 `json:"runs_per_sec"`
	P50Sec     float64 `json:"p50_sec"`
	P95Sec     float64 `json:"p95_sec"`
	Failed     int     `json:"failed"`
}

func main() {
	engine := flag.String("engine", "http://localhost:8000", "engine base URL")
	n := flag.Int("n", 40, "number of concurrent runs")
	timeout := flag.Duration("timeout", 3*time.Minute, "give up after this long")
	flag.Parse()

	var def json.RawMessage = json.RawMessage(workload)
	client := &http.Client{Timeout: 10 * time.Second}

	type tracked struct {
		id    string
		start time.Time
	}
	var mu sync.Mutex
	var runs []tracked
	var wg sync.WaitGroup
	begin := time.Now()
	for i := 0; i < *n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{"definition": def, "input": fmt.Sprintf("job %d", i)})
			start := time.Now()
			resp, err := client.Post(*engine+"/runs", "application/json", bytes.NewReader(body))
			if err != nil {
				fatal("submit: %v", err)
			}
			defer resp.Body.Close()
			var r struct{ ID string }
			if resp.StatusCode != http.StatusCreated || json.NewDecoder(resp.Body).Decode(&r) != nil {
				fatal("submit: status %d", resp.StatusCode)
			}
			mu.Lock()
			runs = append(runs, tracked{r.ID, start})
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	var latencies []float64
	failed := 0
	pending := runs
	for len(pending) > 0 {
		if time.Since(begin) > *timeout {
			fatal("timed out with %d runs unfinished", len(pending))
		}
		var still []tracked
		for _, t := range pending {
			resp, err := client.Get(*engine + "/runs/" + t.id)
			if err != nil {
				fatal("poll: %v", err)
			}
			var r struct{ Status string }
			_ = json.NewDecoder(resp.Body).Decode(&r)
			resp.Body.Close()
			switch r.Status {
			case "completed":
				latencies = append(latencies, time.Since(t.start).Seconds())
			case "failed":
				failed++
			default:
				still = append(still, t)
			}
		}
		pending = still
		time.Sleep(25 * time.Millisecond)
	}

	elapsed := time.Since(begin).Seconds()
	sort.Float64s(latencies)
	pct := func(p float64) float64 {
		if len(latencies) == 0 {
			return 0
		}
		return latencies[int(float64(len(latencies)-1)*p)]
	}
	out, _ := json.Marshal(result{
		Runs: *n, ElapsedSec: elapsed, RunsPerSec: float64(*n-failed) / elapsed,
		P50Sec: pct(0.50), P95Sec: pct(0.95), Failed: failed,
	})
	fmt.Println(string(out))
}

func fatal(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "bench: "+f+"\n", a...)
	os.Exit(1)
}
