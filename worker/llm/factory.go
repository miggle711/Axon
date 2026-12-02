package llm

import (
	"fmt"
	"net/http"
	"time"
)

// Provider names accepted by New.
const (
	ProviderGroq = "groq"
	ProviderStub = "stub"
)

// Config selects and configures a provider. Fields a provider doesn't
// use are ignored.
type Config struct {
	Provider    string
	APIKey      string        // groq
	Model       string        // groq
	HTTPClient  *http.Client  // groq
	StubLatency time.Duration // stub
}

// New builds the Client for cfg.Provider. A provider that needs
// credentials and has none returns an error, so the caller decides
// whether that is fatal or just disables llm steps.
func New(cfg Config) (Client, error) {
	switch cfg.Provider {
	case ProviderGroq, "":
		if cfg.APIKey == "" {
			return nil, fmt.Errorf("groq: API key not set")
		}
		return NewGroqClient(cfg.APIKey, cfg.Model, cfg.HTTPClient), nil
	case ProviderStub:
		return NewStubClient(cfg.StubLatency), nil
	default:
		return nil, fmt.Errorf("unknown LLM provider %q (want %q or %q)", cfg.Provider, ProviderGroq, ProviderStub)
	}
}
