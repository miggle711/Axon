package engine

import "time"

// StepType represents the type of a step in the workflow
// Better to use a named type for clarity instead of magic strings
type StepType string

const (
	StepTypeToolCall    StepType = "tool_call"
	StepTypeLLMCall     StepType = "llm_call"
	StepTypeConditional StepType = "conditional"
	StepTypeAgentCall   StepType = "agent_call"
	StepTypeSupervisor  StepType = "supervisor"
)

// SupervisorDoneSignal is the reserved value a supervisor step's
// PromptTemplate must instruct its LLM to answer with in order to stop
// looping, as opposed to answering with one of the step's Options.
const SupervisorDoneSignal = "done"

// MaxSupervisorIterations caps how many Options a single supervisor
// step may choose across its loop before being force-stopped.
const MaxSupervisorIterations = 5

// a single step in the workflow
type StepDefinition struct {
	// Core fields
	ID        string   `json:"id"`
	Type      StepType `json:"type"`       // tool_call, llm_call, conditional, agent_call, supervisor
	DependsOn []string `json:"depends_on"` // list of step IDs this step depends on

	// tool calls and llm calls
	Tool           string `json:"tool,omitempty"`           // for tool calls
	InputTemplate  string `json:"input_template,omitempty"` // for tool input
	Agent          string `json:"agent,omitempty"`          // for agent calls
	PromptTemplate string `json:"prompt_template,omitempty"`

	// Conditional routing
	Condition string `json:"condition,omitempty"` // condition to evaluate
	OnTrue    string `json:"on_true,omitempty"`   // step ID if condition is true
	OnFalse   string `json:"on_false,omitempty"`  // step ID if condition is false

	// Supervisor routing
	Options []string `json:"options,omitempty"` // step IDs the supervisor can choose

	// FirstIterationStep, if set, names one of Options to run
	// automatically on this supervisor's first iteration, skipping the
	// LLM decision call for that one iteration. Lets a supervisor whose
	// first move is always the same option skip asking the model to
	// pick it (see #56): no LLM round trip to get wrong, and the
	// prompt_template no longer has to instruct the model on what to
	// say the first time it's asked.
	FirstIterationStep string `json:"first_iteration_step,omitempty"`
}

// the agent blueprint
type AgentDefinition struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Steps       []StepDefinition `json:"steps"`

	// OutputStep names the step whose result becomes this agent's
	// output when it's spawned as a child run via an agent_call step.
	// Only required for agents used as sub-agents.
	OutputStep string `json:"output_step,omitempty"`
}

// the execution state of a workflow run (session)
type Run struct {
	// persisted is storage bookkeeping (what RedisRunStore already has
	// for this Run), never serialized; see persistedState.
	persisted *persistedState

	ID        string `json:"id"`
	AgentName string `json:"agent_name"`
	UserInput string `json:"user_input"`
	Status    string `json:"status"` // pending, in_progress, completed, failed

	Steps []StepDefinition `json:"steps"` // snapshot of the agent's steps at run creation

	StepResults   map[string]string `json:"step_results"`   // step_id > output
	EnqueuedSteps map[string]string `json:"enqueued_steps"` // step_id > job_id or "run:<child_run_id>"

	CompletedSteps []string `json:"completed_steps"`
	FailedSteps    []string `json:"failed_steps"`
	SkippedSteps   []string `json:"skipped_steps"`

	ParentRunID  string `json:"parent_run_id"`  // empty if this is a top-level run
	ParentStepID string `json:"parent_step_id"` // the agent_call step that created this child

	SupervisorIterations map[string]int `json:"supervisor_iterations"` // supervisor_id → iteration count (max 5)

	// ActiveSupervisorChoice tracks, for each currently-looping
	// supervisor step, which Options step it most recently chose and is
	// waiting on. Cleared for a supervisor once it stops (LLM says
	// "done", or the iteration cap is hit). Lets OnStepCompleted tell
	// an option step's completion apart from a normal step's: if the
	// completing step ID is some supervisor's active choice, control
	// returns to that supervisor for its next decision instead of
	// following normal DAG progression.
	ActiveSupervisorChoice map[string]string `json:"active_supervisor_choice"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Events is an append-only record of this run's meaningful
	// transitions, in the order they happened (#38). A Run's other
	// fields are a snapshot of current state; nothing on them says
	// whether step_a finished before or after step_b, or how long
	// anything took - which matters for debugging a race or a stuck
	// run, not just reading its final outcome. Appended at the same
	// points orchestrator.go already logs via slog, not tracked
	// separately, so the event log can't drift from what the code
	// actually does. Persisted the same way as every other Run field,
	// no separate store (see #38's own open question on this).
	Events []RunEvent `json:"events"`
}

// RunEvent is one entry in Run.Events.
type RunEvent struct {
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`
	StepID    string    `json:"step_id,omitempty"`
	Detail    string    `json:"detail,omitempty"`
}

// StepPayload represents the data payload for a single step in the workflow
type StepPayload struct {
	RunID     string   `json:"run_id"`
	StepID    string   `json:"step_id"`
	AgentName string   `json:"agent_name"`
	Tool      string   `json:"tool,omitempty"`    // which tool to dispatch to, for tool_call steps
	Options   []string `json:"options,omitempty"` // the valid choices (excluding "done"), for supervisor steps
	Input     string   `json:"input"`
}

// WebhookPayload (what workers POST back):
type WebhookPayload struct {
	RunID  string `json:"run_id"`
	StepID string `json:"step_id"`
	Output string `json:"output"`
}

// WebhookFailedPayload is what the worker POSTs to /webhook/failed once
// the queue tells it a job has permanently failed (retries exhausted,
// see #37/#47) rather than another retry being on the way.
type WebhookFailedPayload struct {
	RunID  string `json:"run_id"`
	StepID string `json:"step_id"`
	Reason string `json:"reason"`
}
