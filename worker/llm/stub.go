package llm

import (
	"context"
	"fmt"
	"time"
)

// StubClient is a Client that never touches the network: it answers
// deterministically after an optional fixed delay. It exists so the
// whole system (engine, queue, worker) can be run and benchmarked
// without an API key or a rate limit, with Latency standing in for how
// long a real provider would take.
type StubClient struct {
	// Latency is slept (respecting ctx cancellation) before every call.
	Latency time.Duration
}

func NewStubClient(latency time.Duration) *StubClient {
	return &StubClient{Latency: latency}
}

func (c *StubClient) wait(ctx context.Context) error {
	if c.Latency <= 0 {
		return nil
	}
	t := time.NewTimer(c.Latency)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Complete echoes a short, deterministic answer derived from the prompt.
func (c *StubClient) Complete(ctx context.Context, prompt string) (string, error) {
	if err := c.wait(ctx); err != nil {
		return "", err
	}
	const max = 40
	if len(prompt) > max {
		prompt = prompt[:max]
	}
	return fmt.Sprintf("stub completion for: %s", prompt), nil
}

// Decide prefers "done" when it's offered, so a supervisor loop under
// the stub terminates after one iteration; otherwise the first option.
func (c *StubClient) Decide(ctx context.Context, prompt string, options []string) (string, error) {
	if err := c.wait(ctx); err != nil {
		return "", err
	}
	if len(options) == 0 {
		return "", fmt.Errorf("stub: no options to choose from")
	}
	for _, opt := range options {
		if opt == "done" {
			return opt, nil
		}
	}
	return options[0], nil
}
