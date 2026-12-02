package llm

import (
	"context"
	"testing"
	"time"
)

// Compile-time proof every provider satisfies the interface.
var (
	_ Client = (*GroqClient)(nil)
	_ Client = (*StubClient)(nil)
)

func TestStubClient(t *testing.T) {
	c := NewStubClient(0)
	ctx := context.Background()

	if got, err := c.Complete(ctx, "hi"); err != nil || got != "stub completion for: hi" {
		t.Errorf("Complete = %q, %v", got, err)
	}
	if got, _ := c.Decide(ctx, "p", []string{"a", "done"}); got != "done" {
		t.Errorf("Decide should prefer done, got %q", got)
	}
	if got, _ := c.Decide(ctx, "p", []string{"a", "b"}); got != "a" {
		t.Errorf("Decide should fall back to first option, got %q", got)
	}
	if _, err := c.Decide(ctx, "p", nil); err == nil {
		t.Error("Decide with no options should error")
	}
}

func TestStubClient_LatencyHonorsContext(t *testing.T) {
	c := NewStubClient(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := c.Complete(ctx, "x"); err == nil {
		t.Fatal("expected context error")
	}
}

func TestNew(t *testing.T) {
	if c, err := New(Config{Provider: ProviderStub}); err != nil || c == nil {
		t.Errorf("stub: %v", err)
	}
	if _, err := New(Config{Provider: ProviderGroq}); err == nil {
		t.Error("groq without a key should error")
	}
	if c, err := New(Config{Provider: ProviderGroq, APIKey: "k", Model: "m"}); err != nil || c == nil {
		t.Errorf("groq: %v", err)
	}
	if _, err := New(Config{Provider: "nope"}); err == nil {
		t.Error("unknown provider should error")
	}
}
