//go:build integration

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// BenchmarkOnStepCompleted_LinearChain_Redis is #81's benchmark against
// the real RedisRunStore instead of the in-memory fake, since the fake
// can't show the JSON-blob cost that issue is about.
// Run: REDIS_URL=redis://localhost:6379 go test -tags integration -run '^$' -bench Redis ./...
func BenchmarkOnStepCompleted_LinearChain_Redis(b *testing.B) {
	for _, n := range []int{50, 100, 200, 400} {
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			store := newIntegrationRunStore(&testing.T{})
			for i := 0; i < b.N; i++ {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]string{"id": "job"})
				}))
				orchestrator := NewOrchestrator(store, NewQueueClient(server.URL), MapAgentRegistry{}, discardLogger)
				ctx := context.Background()
				run, err := orchestrator.CreateRun(ctx, AgentDefinition{Name: "bench_chain", Steps: linearChainSteps(n)}, "start")
				if err != nil {
					b.Fatal(err)
				}
				for j := 0; j < n; j++ {
					if err := orchestrator.OnStepCompleted(ctx, WebhookPayload{RunID: run.ID, StepID: fmt.Sprintf("step_%d", j), Output: "some step output of realistic size, a sentence or two of text"}); err != nil {
						b.Fatal(err)
					}
				}
				server.Close()
			}
		})
	}
}
