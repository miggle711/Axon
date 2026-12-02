package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	engine "axon-engine"
)

// discardLogger silences log output for tests that don't assert on it.
var discardLogger = slog.New(slog.DiscardHandler)

type fakeRunStore struct {
	runs map[string]*engine.Run
}

func newFakeRunStore() *fakeRunStore {
	return &fakeRunStore{runs: make(map[string]*engine.Run)}
}

func (s *fakeRunStore) SaveRun(ctx context.Context, run *engine.Run) error {
	s.runs[run.ID] = run
	return nil
}

func (s *fakeRunStore) GetRun(ctx context.Context, runID string) (*engine.Run, error) {
	return s.runs[runID], nil
}

func (s *fakeRunStore) GetRunState(ctx context.Context, runID string) (*engine.Run, error) {
	return s.GetRun(ctx, runID)
}

func (s *fakeRunStore) AppendEvent(ctx context.Context, runID string, event engine.RunEvent) error {
	if run, ok := s.runs[runID]; ok {
		run.Events = append(run.Events, event)
	}
	return nil
}

func (s *fakeRunStore) AppendCompletedStep(ctx context.Context, runID, stepID string) error {
	if run, ok := s.runs[runID]; ok {
		run.CompletedSteps = append(run.CompletedSteps, stepID)
	}
	return nil
}

func (s *fakeRunStore) AppendSkippedSteps(ctx context.Context, runID string, stepIDs []string) error {
	if run, ok := s.runs[runID]; ok {
		run.SkippedSteps = append(run.SkippedSteps, stepIDs...)
	}
	return nil
}

func (s *fakeRunStore) ListRuns(ctx context.Context, opts engine.ListRunsOptions) ([]*engine.Run, error) {
	var matched []*engine.Run
	for _, run := range s.runs {
		if run.ParentRunID != "" {
			continue
		}
		if opts.AgentName != "" && run.AgentName != opts.AgentName {
			continue
		}
		if opts.Status != "" && run.Status != opts.Status {
			continue
		}
		matched = append(matched, run)
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].CreatedAt.After(matched[j].CreatedAt)
	})
	return matched, nil
}

func newFakeQueueServer(t *testing.T) *httptest.Server {
	t.Helper()
	counter := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counter++
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "job-" + string(rune('0'+counter))})
	}))
}

func newTestServer(t *testing.T, agents engine.AgentRegistry) *Server {
	t.Helper()
	queueServer := newFakeQueueServer(t)
	t.Cleanup(queueServer.Close)

	orchestrator := engine.NewOrchestrator(newFakeRunStore(), engine.NewQueueClient(queueServer.URL), agents, discardLogger)
	return NewServer(orchestrator)
}

func doRequest(t *testing.T, server *Server, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	return w
}

func TestCreateRunHandler_ByAgentName(t *testing.T) {
	def := engine.AgentDefinition{
		Name:  "greeter",
		Steps: []engine.StepDefinition{{ID: "greet", Type: engine.StepTypeToolCall, Tool: "echo", InputTemplate: "hi", DependsOn: []string{}}},
	}
	server := newTestServer(t, engine.MapAgentRegistry{"greeter": def})

	body, _ := json.Marshal(map[string]string{"agent_name": "greeter", "input": "world"})
	w := doRequest(t, server, http.MethodPost, "/runs", body)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var run engine.Run
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if run.AgentName != "greeter" {
		t.Errorf("expected AgentName 'greeter', got %q", run.AgentName)
	}
}

func TestCreateRunHandler_ByInlineDefinition(t *testing.T) {
	server := newTestServer(t, engine.MapAgentRegistry{})

	body, _ := json.Marshal(map[string]interface{}{
		"definition": engine.AgentDefinition{
			Name:  "inline_agent",
			Steps: []engine.StepDefinition{{ID: "s1", Type: engine.StepTypeToolCall, Tool: "echo", InputTemplate: "x", DependsOn: []string{}}},
		},
		"input": "hello",
	})
	w := doRequest(t, server, http.MethodPost, "/runs", body)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var run engine.Run
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if run.AgentName != "inline_agent" {
		t.Errorf("expected AgentName 'inline_agent', got %q", run.AgentName)
	}
}

func TestCreateRunHandler_RejectsNeitherFieldSet(t *testing.T) {
	server := newTestServer(t, engine.MapAgentRegistry{})

	body, _ := json.Marshal(map[string]string{"input": "hello"})
	w := doRequest(t, server, http.MethodPost, "/runs", body)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when neither agent_name nor definition is set, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateRunHandler_RejectsBothFieldsSet(t *testing.T) {
	server := newTestServer(t, engine.MapAgentRegistry{})

	body, _ := json.Marshal(map[string]interface{}{
		"agent_name": "greeter",
		"definition": engine.AgentDefinition{Name: "x", Steps: []engine.StepDefinition{}},
		"input":      "hello",
	})
	w := doRequest(t, server, http.MethodPost, "/runs", body)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when both agent_name and definition are set, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateRunHandler_UnknownAgentName(t *testing.T) {
	server := newTestServer(t, engine.MapAgentRegistry{})

	body, _ := json.Marshal(map[string]string{"agent_name": "does_not_exist", "input": "hello"})
	w := doRequest(t, server, http.MethodPost, "/runs", body)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an unknown agent name, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "does_not_exist") {
		t.Errorf("expected the response to name the missing agent, got: %s", w.Body.String())
	}
}

// TestCreateRunHandler_AgentCallToUnknownAgent covers #77: the
// definition is valid, but its agent_call names an agent nobody
// registered. That used to be a generic 500 with the real reason only
// in the engine's log.
func TestCreateRunHandler_AgentCallToUnknownAgent(t *testing.T) {
	def := engine.AgentDefinition{
		Name: "caller",
		Steps: []engine.StepDefinition{
			{ID: "call", Type: engine.StepTypeAgentCall, Agent: "ghost", InputTemplate: "x", DependsOn: []string{}},
		},
	}
	server := newTestServer(t, engine.MapAgentRegistry{"caller": def})

	body, _ := json.Marshal(map[string]string{"agent_name": "caller", "input": "hello"})
	w := doRequest(t, server, http.MethodPost, "/runs", body)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "ghost") {
		t.Errorf("expected the response to name the missing agent, got: %s", w.Body.String())
	}
}

// TestCreateRunHandler_InvalidDefinitionReturns400WithDetail covers
// #54: a malformed agent definition used to come back as a generic
// 500, giving whoever's authoring the agent no way to see what was
// actually wrong short of reading the engine's own server log. Now it
// should be a 400 carrying validateAgentDefinition's real message
// (collected across every problem found, not just the first).
func TestCreateRunHandler_InvalidDefinitionReturns400WithDetail(t *testing.T) {
	server := newTestServer(t, engine.MapAgentRegistry{})

	body, _ := json.Marshal(map[string]interface{}{
		"definition": engine.AgentDefinition{
			Name: "broken_agent",
			Steps: []engine.StepDefinition{
				{ID: "step_1", Type: engine.StepTypeToolCall, DependsOn: []string{"missing_dep"}},
			},
		},
		"input": "hello",
	})
	w := doRequest(t, server, http.MethodPost, "/runs", body)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an invalid agent definition, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "missing_dep") {
		t.Errorf("expected the response body to include validateAgentDefinition's real message, got: %s", w.Body.String())
	}
}

func TestWebhookFailedHandler_MarksRunFailed(t *testing.T) {
	def := engine.AgentDefinition{
		Name:  "test_agent",
		Steps: []engine.StepDefinition{{ID: "step_1", Type: engine.StepTypeToolCall, Tool: "echo", InputTemplate: "x", DependsOn: []string{}}},
	}
	server := newTestServer(t, engine.MapAgentRegistry{"test_agent": def})

	createBody, _ := json.Marshal(map[string]string{"agent_name": "test_agent", "input": "hello"})
	createResp := doRequest(t, server, http.MethodPost, "/runs", createBody)
	var run engine.Run
	if err := json.Unmarshal(createResp.Body.Bytes(), &run); err != nil {
		t.Fatalf("failed to decode create response: %v", err)
	}

	failBody, _ := json.Marshal(map[string]string{"run_id": run.ID, "step_id": "step_1", "reason": "rate limited"})
	w := doRequest(t, server, http.MethodPost, "/webhook/failed", failBody)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	getResp := doRequest(t, server, http.MethodGet, "/runs/"+run.ID, nil)
	var updatedRun engine.Run
	if err := json.Unmarshal(getResp.Body.Bytes(), &updatedRun); err != nil {
		t.Fatalf("failed to decode get response: %v", err)
	}
	if updatedRun.Status != "failed" {
		t.Errorf("expected Status 'failed', got %q", updatedRun.Status)
	}
}

func TestWebhookFailedHandler_RejectsMissingFields(t *testing.T) {
	server := newTestServer(t, engine.MapAgentRegistry{})

	body, _ := json.Marshal(map[string]string{"run_id": "some-run", "step_id": "some-step"}) // missing reason
	w := doRequest(t, server, http.MethodPost, "/webhook/failed", body)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when reason is missing, got %d: %s", w.Code, w.Body.String())
	}
}

// TestListRunsHandler_QueryParams covers #53's GET /runs endpoint:
// agent_name and status filters are parsed from query params and
// passed through to the orchestrator/store.
func TestListRunsHandler_QueryParams(t *testing.T) {
	def := engine.AgentDefinition{
		Name:  "greeter",
		Steps: []engine.StepDefinition{{ID: "greet", Type: engine.StepTypeToolCall, Tool: "echo", InputTemplate: "hi", DependsOn: []string{}}},
	}
	server := newTestServer(t, engine.MapAgentRegistry{"greeter": def})

	createBody, _ := json.Marshal(map[string]string{"agent_name": "greeter", "input": "world"})
	doRequest(t, server, http.MethodPost, "/runs", createBody)
	doRequest(t, server, http.MethodPost, "/runs", createBody)

	w := doRequest(t, server, http.MethodGet, "/runs?agent_name=greeter", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var runs []engine.Run
	if err := json.Unmarshal(w.Body.Bytes(), &runs); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("expected 2 runs for agent_name=greeter, got %d", len(runs))
	}

	w = doRequest(t, server, http.MethodGet, "/runs?agent_name=does_not_exist", nil)
	if err := json.Unmarshal(w.Body.Bytes(), &runs); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if len(runs) != 0 {
		t.Errorf("expected 0 runs for an agent_name with no matching runs, got %d", len(runs))
	}
}
