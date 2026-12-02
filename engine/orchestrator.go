package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	uuid "github.com/google/uuid"
)

// ErrInvalidAgentDefinition wraps every error createRun returns from a
// failed validateAgentDefinition call, so a caller (the API handler,
// in particular) can tell "this agent is malformed" (the caller's
// mistake, worth a 400 with the real message) apart from a genuine
// internal failure (worth a 500 with a generic message) via errors.Is,
// without parsing error text (#54).
var ErrInvalidAgentDefinition = errors.New("invalid agent definition")

// ErrUnknownAgent is returned when a run names an agent the registry
// doesn't have, either directly (CreateRunByName) or via an agent_call
// step. Like ErrInvalidAgentDefinition it is the caller's mistake, so
// the API can surface the real message instead of a generic 500 (#77).
var ErrUnknownAgent = errors.New("unknown agent")

// ErrSpawnFailed wraps every agent_call failure that is a problem with
// the agent definitions themselves (an agent with no output_step, an
// output_step naming no real step) rather than an infrastructure error,
// for the same reason as ErrUnknownAgent (#77).
var ErrSpawnFailed = errors.New("cannot spawn child run")

type Orchestrator struct {
	store       RunStore
	queueClient *QueueClient
	agents      AgentRegistry
	logger      *slog.Logger

	// runLocks holds one mutex per run ID, serializing
	// OnStepCompleted per run. Process-local only.
	runLocksMu sync.Mutex
	runLocks   map[string]*sync.Mutex
}

func NewOrchestrator(store RunStore, queueClient *QueueClient, agents AgentRegistry, logger *slog.Logger) *Orchestrator {
	return &Orchestrator{
		store:       store,
		queueClient: queueClient,
		agents:      agents,
		logger:      logger,
		runLocks:    make(map[string]*sync.Mutex),
	}
}

// lockFor returns the mutex for runID, creating one on first use.
func (orchestrator *Orchestrator) lockFor(runID string) *sync.Mutex {
	orchestrator.runLocksMu.Lock()
	defer orchestrator.runLocksMu.Unlock()
	if orchestrator.runLocks[runID] == nil {
		orchestrator.runLocks[runID] = &sync.Mutex{}
	}
	return orchestrator.runLocks[runID]
}

// doneSet builds the "already completed or skipped" membership set
// canEnqueueStep needs, once, rather than every call rescanning
// run.CompletedSteps/run.SkippedSteps as linear slices (#11) - this is
// the same cost runIsComplete already pays on every call, computed
// here once and shared across every canEnqueueStep call in one
// resolveSteps pass instead of once per step.
func doneSet(run *Run) map[string]bool {
	done := make(map[string]bool, len(run.CompletedSteps)+len(run.SkippedSteps))
	for _, id := range run.CompletedSteps {
		done[id] = true
	}
	for _, id := range run.SkippedSteps {
		done[id] = true
	}
	return done
}

// canEnqueueStep reports whether step is ready to run: it has not
// already been enqueued, and every dependency in step.DependsOn has
// a recorded result in run. Takes a precomputed done set (see doneSet)
// instead of scanning run.CompletedSteps/run.SkippedSteps itself, so a
// caller resolving many steps in one pass (resolveSteps) builds that
// set once instead of paying the scan on every step.
//
// A supervisor's Options steps are deliberately re-run across loop
// iterations, but that repeat-enqueuing goes through
// enqueueOptionStep directly, not through this function - so this
// check staying strictly one-shot is correct: once an Options step
// finally settles (its supervisor stops), it must not be eligible for
// enqueuing again via the normal resolve loop below.
func canEnqueueStep(step StepDefinition, run *Run, done map[string]bool) bool {
	// Check if the step has already been enqueued in the run
	if _, exists := run.EnqueuedSteps[step.ID]; exists {
		return false
	}

	// Check if the step has already completed or been skipped (e.g.
	// the losing branch of a conditional). Conditionals resolve inline
	// and are never added to EnqueuedSteps, so without this check a
	// completed conditional would be re-evaluated forever.
	if done[step.ID] {
		return false
	}

	// Check if all dependencies of the step are completed
	for _, depID := range step.DependsOn {
		if _, completed := run.StepResults[depID]; !completed {
			return false // Dependency not completed
		}
	}

	return true // All dependencies are satisfied, can enqueue
}

// runIsComplete reports whether every step in run.Steps has reached a
// terminal state: completed, skipped, or (see #57) a supervisor's own
// option step, which by design never gets its own CompletedSteps entry
// - only the supervisor step itself does, once its loop actually stops
// (see canEnqueueStep's comment above). Counting option steps as their
// own separate thing that must also individually complete made the
// old len(CompletedSteps)+len(SkippedSteps)==len(Steps) check
// permanently unsatisfiable for any agent with a supervisor: the
// option step could never be added to CompletedSteps no matter how the
// run actually turned out, so the run stayed stuck at "in_progress"
// forever even once every step's real result was already in.
func runIsComplete(run *Run) bool {
	supervisorOptions := make(map[string]bool)
	for _, step := range run.Steps {
		if step.Type == StepTypeSupervisor {
			for _, opt := range step.Options {
				supervisorOptions[opt] = true
			}
		}
	}

	done := make(map[string]bool, len(run.CompletedSteps)+len(run.SkippedSteps))
	for _, id := range run.CompletedSteps {
		done[id] = true
	}
	for _, id := range run.SkippedSteps {
		done[id] = true
	}

	for _, step := range run.Steps {
		if supervisorOptions[step.ID] {
			continue
		}
		if !done[step.ID] {
			return false
		}
	}
	return true
}

// resolveTemplate substitutes {{user_input}}, {{step_id.output}}, and
// {{step_id.iteration}} placeholders in template with values from run.
//
// {{step_id.iteration}} resolves to run.SupervisorIterations[step_id]
// (0 before step_id's first decision, since that map only gains an
// entry once a decision is actually processed as an Options pick -
// added so a supervisor's own prompt can tell "is this my first
// decision" directly from run state, instead of the prompt text having
// to instruct the model to infer that itself (see #56). Iterates
// run.Steps rather than the (possibly not-yet-populated) map directly,
// so the placeholder still resolves correctly on a step's very first,
// pre-any-decision prompt.
func resolveTemplate(template string, run *Run) string {
	result := strings.ReplaceAll(template, "{{user_input}}", run.UserInput)
	for stepID, output := range run.StepResults {
		placeholder := fmt.Sprintf("{{%s.output}}", stepID)
		if strings.Contains(result, placeholder) {
			result = strings.ReplaceAll(result, placeholder, output)
		}
	}
	for _, step := range run.Steps {
		placeholder := fmt.Sprintf("{{%s.iteration}}", step.ID)
		if strings.Contains(result, placeholder) {
			result = strings.ReplaceAll(result, placeholder, strconv.Itoa(run.SupervisorIterations[step.ID]))
		}
	}
	return result
}

// resolveStepInput picks the right template field for step's type
// (PromptTemplate for llm_call and supervisor, InputTemplate otherwise)
// and resolves it via resolveTemplate.
func resolveStepInput(step StepDefinition, run *Run) string {
	template := step.InputTemplate
	if step.Type == StepTypeLLMCall || step.Type == StepTypeSupervisor {
		template = step.PromptTemplate
	}
	return resolveTemplate(template, run)
}

// CreateRun initializes a new Run instance based on the provided AgentDefinition and user input.
// It also sets the ID for the run
func (orchestrator *Orchestrator) CreateRun(ctx context.Context, definition AgentDefinition, userInput string) (*Run, error) {
	return orchestrator.createRun(ctx, definition, userInput, "", "")
}

// CreateRunByName resolves agentName via the orchestrator's
// AgentRegistry and creates a run for it, so a caller (e.g. the CLI)
// doesn't need its own access to agent definitions, only the engine
// needs to know how agents are loaded/stored.
func (orchestrator *Orchestrator) CreateRunByName(ctx context.Context, agentName, userInput string) (*Run, error) {
	if orchestrator.agents == nil {
		return nil, fmt.Errorf("no agent registry configured")
	}
	definition, ok := orchestrator.agents.Get(agentName)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownAgent, agentName)
	}
	return orchestrator.createRun(ctx, definition, userInput, "", "")
}

// buildDependentsIndex maps each step ID to the steps that list it in
// their own DependsOn, so resolveSteps can go directly from "step X
// just resolved" to "these are the only steps worth re-checking"
// instead of rescanning every step in the run (#11).
func buildDependentsIndex(steps []StepDefinition) map[string][]StepDefinition {
	index := make(map[string][]StepDefinition)
	for _, step := range steps {
		for _, dep := range step.DependsOn {
			index[dep] = append(index[dep], step)
		}
	}
	return index
}

// resolveSteps is createRun and finalizeStepCompletion's shared tail:
// enqueue every step of run that's now ready (or, for conditionals,
// resolve them inline), and keep going as resolving one step can
// unblock others.
//
// Before #11's fix this repeatedly rescanned the entirety of run.Steps
// until a full pass made no further progress - for a chain of n
// steps, each completion could require another full O(n) pass just to
// notice the one newly-ready step, making a whole run's total work
// O(n^2). This instead seeds a worklist with every step once, and
// when a step resolves, pushes only its direct dependents (via a
// dependents index built once up front) back onto the worklist,
// turning total work across a run into O(n + e) (n steps, e
// dependency edges) - each step is only ever re-checked when
// something it actually depends on changes, not on every pass.
func (orchestrator *Orchestrator) resolveSteps(ctx context.Context, run *Run) error {
	log := orchestrator.logger.With("run_id", run.ID)
	dependents := buildDependentsIndex(run.Steps)
	done := doneSet(run)

	worklist := make([]StepDefinition, len(run.Steps))
	copy(worklist, run.Steps)

	// queue appends step's direct dependents to worklist, so resolving
	// step is immediately followed by re-checking exactly the steps
	// that could now be newly ready - not the whole run.
	queue := func(stepID string) {
		worklist = append(worklist, dependents[stepID]...)
	}

	for len(worklist) > 0 {
		step := worklist[0]
		worklist = worklist[1:]

		if !canEnqueueStep(step, run, done) {
			continue
		}

		if step.Type == StepTypeConditional {
			result, err := evaluateCondition(step.Condition, run)
			if err != nil {
				log.Error("failed to evaluate condition", "step_id", step.ID, "error", err)
				return fmt.Errorf("failed to evaluate condition for step %s: %v", step.ID, err)
			}

			winner, loser := step.OnFalse, step.OnTrue
			if result {
				winner, loser = step.OnTrue, step.OnFalse
			}

			// winner may be "" if that branch intentionally does nothing
			run.StepResults[step.ID] = winner
			if err := orchestrator.addCompletedStep(ctx, run, step.ID); err != nil {
				log.Error("failed to persist condition completion", "step_id", step.ID, "error", err)
				return err
			}
			done[step.ID] = true
			log.Info("condition evaluated", "step_id", step.ID, "result", result, "winner", winner, "loser", loser)
			orchestrator.appendEvent(ctx, run, "condition_evaluated", step.ID, fmt.Sprintf("result=%v winner=%q loser=%q", result, winner, loser))
			queue(step.ID)

			if loser != "" {
				skipped := append([]string{loser}, findTransitiveDependents(loser, run.Steps)...)
				if err := orchestrator.addSkippedSteps(ctx, run, skipped); err != nil {
					log.Error("failed to persist skipped steps", "step_id", step.ID, "error", err)
					return err
				}
				for _, id := range skipped {
					done[id] = true
					queue(id)
				}
			}

			continue
		}

		if step.Type == StepTypeAgentCall {
			childRun, err := orchestrator.spawnChildRun(ctx, step, run)
			if err != nil {
				log.Error("failed to spawn child run", "step_id", step.ID, "error", err)
				return fmt.Errorf("failed to spawn child run for step %s: %w", step.ID, err)
			}
			run.EnqueuedSteps[step.ID] = "run:" + childRun.ID
			log.Info("child run spawned", "step_id", step.ID, "child_run_id", childRun.ID)
			orchestrator.appendEvent(ctx, run, "child_run_spawned", step.ID, "child_run_id="+childRun.ID)
			continue
		}

		if step.Type == StepTypeSupervisor {
			if err := orchestrator.enqueueSupervisorDecision(ctx, run, step); err != nil {
				log.Error("failed to enqueue supervisor decision", "step_id", step.ID, "error", err)
				return err
			}
			continue
		}

		// Enqueue the step and update the run's EnqueuedSteps map
		jobID, err := orchestrator.queueClient.Enqueue(
			ctx,
			step.Type,
			StepPayload{
				RunID:     run.ID,
				StepID:    step.ID,
				AgentName: run.AgentName,
				Tool:      step.Tool,
				Input:     resolveStepInput(step, run),
			}, 1) // TODO: Default priority set to 1
		if err != nil {
			log.Error("failed to enqueue step", "step_id", step.ID, "step_type", step.Type, "error", err)
			return fmt.Errorf("failed to enqueue step %s: %v", step.ID, err)
		}
		run.EnqueuedSteps[step.ID] = jobID
		log.Info("step enqueued", "step_id", step.ID, "step_type", step.Type, "job_id", jobID)
		orchestrator.appendEvent(ctx, run, "step_enqueued", step.ID, "job_id="+jobID)
	}

	return nil
}

// createRun is CreateRun's implementation, additionally accepting
// parentRunID/parentStepID so agent_call can spawn a child run that
// knows where to propagate its completion back to.
func (orchestrator *Orchestrator) createRun(ctx context.Context, definition AgentDefinition, userInput string, parentRunID, parentStepID string) (*Run, error) {
	if err := validateAgentDefinition(definition); err != nil {
		orchestrator.logger.Error("invalid agent definition", "agent_name", definition.Name, "error", err)
		return nil, fmt.Errorf("%w: %w", ErrInvalidAgentDefinition, err)
	}

	id, err := uuid.NewV7()
	if err != nil {
		return nil, err
	}
	log := orchestrator.logger.With("run_id", id.String(), "agent_name", definition.Name)
	log.Info("creating run", "parent_run_id", parentRunID, "parent_step_id", parentStepID)

	// Initialize the Run struct with the provided definition and user input
	run := &Run{
		ID:                     id.String(),
		AgentName:              definition.Name,
		UserInput:              userInput,
		Status:                 "in_progress", // Initial status set to in_progress
		Steps:                  definition.Steps,
		StepResults:            make(map[string]string),
		EnqueuedSteps:          make(map[string]string),
		CompletedSteps:         []string{},
		FailedSteps:            []string{},
		SkippedSteps:           []string{},
		ParentRunID:            parentRunID,
		ParentStepID:           parentStepID,
		SupervisorIterations:   make(map[string]int),
		ActiveSupervisorChoice: make(map[string]string),
		CreatedAt:              time.Now(),
		UpdatedAt:              time.Now(),
	}
	orchestrator.appendEvent(ctx, run, "run_created", "", "")

	// Enqueue the initial steps of the workflow that have no
	// dependencies (or, for conditionals, resolve them).
	if err := orchestrator.resolveSteps(ctx, run); err != nil {
		return nil, err
	}

	// save the run to the store
	if err := orchestrator.store.SaveRun(ctx, run); err != nil {
		log.Error("failed to save run", "error", err)
		return nil, fmt.Errorf("failed to save run: %v", err)
	}

	return run, nil
}

// spawnChildRun resolves step's Agent name via the registry and starts
// a child run for it, with parent.ID/step.ID as the child's
// ParentRunID/ParentStepID so its completion can propagate back.
func (orchestrator *Orchestrator) spawnChildRun(ctx context.Context, step StepDefinition, parent *Run) (*Run, error) {
	log := orchestrator.logger.With("run_id", parent.ID, "step_id", step.ID)

	if orchestrator.agents == nil {
		log.Error("agent_call failed: no agent registry configured")
		return nil, fmt.Errorf("no agent registry configured")
	}

	childDef, ok := orchestrator.agents.Get(step.Agent)
	if !ok {
		log.Error("agent_call failed: unknown agent", "agent_name", step.Agent)
		return nil, fmt.Errorf("%w %q", ErrUnknownAgent, step.Agent)
	}

	if childDef.OutputStep == "" {
		log.Error("agent_call failed: agent has no output_step set", "agent_name", step.Agent)
		return nil, fmt.Errorf("%w: agent %q has no output_step set, required to be called via agent_call", ErrSpawnFailed, step.Agent)
	}
	hasOutputStep := false
	for _, s := range childDef.Steps {
		if s.ID == childDef.OutputStep {
			hasOutputStep = true
			break
		}
	}
	if !hasOutputStep {
		log.Error("agent_call failed: output_step does not match any step ID", "agent_name", step.Agent, "output_step", childDef.OutputStep)
		return nil, fmt.Errorf("%w: agent %q's output_step %q does not match any step ID", ErrSpawnFailed, step.Agent, childDef.OutputStep)
	}

	return orchestrator.createRun(ctx, childDef, resolveStepInput(step, parent), parent.ID, step.ID)
}

// GetRun fetches a run's current state by ID.
func (orchestrator *Orchestrator) GetRun(ctx context.Context, runID string) (*Run, error) {
	return orchestrator.store.GetRun(ctx, runID)
}

// ListRuns lists top-level runs (see RunStore.ListRuns), filtered and
// paginated by opts (#53).
func (orchestrator *Orchestrator) ListRuns(ctx context.Context, opts ListRunsOptions) ([]*Run, error) {
	return orchestrator.store.ListRuns(ctx, opts)
}

func (orchestrator *Orchestrator) OnStepCompleted(ctx context.Context, payload WebhookPayload) error {
	log := orchestrator.logger.With("run_id", payload.RunID, "step_id", payload.StepID)
	log.Info("step completed", "output_preview", previewText(payload.Output))

	lock := orchestrator.lockFor(payload.RunID)
	lock.Lock()
	defer lock.Unlock()

	// Retrieve the run from the store
	run, err := orchestrator.store.GetRunState(ctx, payload.RunID)
	if err != nil {
		log.Error("failed to retrieve run", "error", err)
		return fmt.Errorf("failed to retrieve run: %v", err)
	}

	orchestrator.appendEvent(ctx, run, "step_completed", payload.StepID, previewText(payload.Output))

	// A supervisor step's own completion (its LLM decision came back
	// from the worker) is handled entirely separately: it doesn't
	// record a normal StepResults/CompletedSteps entry itself here,
	// since the loop may continue rather than actually finish.
	if step, ok := findStep(run.Steps, payload.StepID); ok && step.Type == StepTypeSupervisor {
		return orchestrator.handleSupervisorDecision(ctx, run, step, payload.Output)
	}

	// If the completing step is the option a still-looping supervisor
	// most recently chose, this isn't normal DAG progression — it's the
	// signal to re-invoke that supervisor for its next decision. Its
	// output is recorded (so {{step.output}} works for anything the
	// option step's own dependents might reference), but it's
	// deliberately not added to CompletedSteps: that stays reserved for
	// the supervisor step itself, once its loop actually ends, so the
	// run-completion count isn't thrown off by an option step that may
	// run several times.
	for supervisorID, chosen := range run.ActiveSupervisorChoice {
		if chosen != payload.StepID {
			continue
		}
		log.Info("option step completed, re-invoking supervisor", "supervisor_step_id", supervisorID)
		orchestrator.appendEvent(ctx, run, "option_step_completed", payload.StepID, "supervisor_step_id="+supervisorID)
		run.StepResults[payload.StepID] = payload.Output
		if err := orchestrator.store.SaveRun(ctx, run); err != nil {
			log.Error("failed to save updated run", "error", err)
			return fmt.Errorf("failed to save updated run: %v", err)
		}
		supervisorStep, ok := findStep(run.Steps, supervisorID)
		if !ok {
			log.Error("active supervisor step not found in run.Steps", "supervisor_step_id", supervisorID)
			return fmt.Errorf("active supervisor step %s not found in run.Steps", supervisorID)
		}
		return orchestrator.enqueueSupervisorDecision(ctx, run, supervisorStep)
	}

	run.StepResults[payload.StepID] = payload.Output
	if err := orchestrator.addCompletedStep(ctx, run, payload.StepID); err != nil {
		log.Error("failed to persist step completion", "error", err)
		return err
	}
	return orchestrator.finalizeStepCompletion(ctx, run)
}

// previewText truncates s for log output, so a long tool/LLM output
// doesn't dominate a log line.
func previewText(s string) string {
	const maxLen = 200
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// OnStepFailed marks a step as permanently failed (the worker calls
// this once the queue tells it retries are exhausted, see #37/#47) and
// fails the run outright: Status becomes "failed", a new terminal
// state distinct from "in_progress" - without this, a run with a dead
// step looked identical to one still working, since nothing ever told
// the engine the step was never coming back.
//
// If the failed step is a supervisor's own decision, or the option a
// supervisor is currently waiting on, that supervisor's loop is
// abandoned (its ActiveSupervisorChoice entry is cleared) rather than
// left dangling forever. No attempt is made to give the loop another
// chance - a supervisor-related failure just fails the run like any
// other step failing.
//
// If this run was spawned by an agent_call step, the failure
// propagates to the parent run's agent_call step too, the same way
// finalizeStepCompletion already propagates a successful completion -
// otherwise a failed child would strand its parent run forever, one
// level removed from the exact bug this method exists to fix.
func (orchestrator *Orchestrator) OnStepFailed(ctx context.Context, payload WebhookFailedPayload) error {
	log := orchestrator.logger.With("run_id", payload.RunID, "step_id", payload.StepID)
	log.Error("step permanently failed", "reason", payload.Reason)

	lock := orchestrator.lockFor(payload.RunID)
	lock.Lock()
	defer lock.Unlock()

	run, err := orchestrator.store.GetRunState(ctx, payload.RunID)
	if err != nil {
		log.Error("failed to retrieve run", "error", err)
		return fmt.Errorf("failed to retrieve run: %v", err)
	}

	// If the failed step is a supervisor's own decision, or the option
	// a supervisor is currently waiting on, that supervisor's loop
	// can't ever continue - clear it rather than leaving a dangling
	// entry pointing at a step that will never complete.
	delete(run.ActiveSupervisorChoice, payload.StepID)
	for supervisorID, chosen := range run.ActiveSupervisorChoice {
		if chosen == payload.StepID {
			delete(run.ActiveSupervisorChoice, supervisorID)
		}
	}

	run.FailedSteps = append(run.FailedSteps, payload.StepID)
	run.Status = "failed"
	run.UpdatedAt = time.Now()
	orchestrator.appendEvent(ctx, run, "step_failed", payload.StepID, payload.Reason)
	if run.ParentRunID != "" {
		orchestrator.appendEvent(ctx, run, "failure_propagated_to_parent", payload.StepID, "parent_run_id="+run.ParentRunID+" parent_step_id="+run.ParentStepID)
	}

	if err := orchestrator.store.SaveRun(ctx, run); err != nil {
		log.Error("failed to save updated run", "error", err)
		return fmt.Errorf("failed to save updated run: %v", err)
	}

	if run.ParentRunID != "" {
		log.Info("propagating failure to parent", "parent_run_id", run.ParentRunID, "parent_step_id", run.ParentStepID)
		return orchestrator.OnStepFailed(ctx, WebhookFailedPayload{
			RunID:  run.ParentRunID,
			StepID: run.ParentStepID,
			Reason: fmt.Sprintf("child run %s failed: %s", run.ID, payload.Reason),
		})
	}

	return nil
}

// finalizeStepCompletion runs the shared tail of a step's completion:
// resolving any newly-unblocked steps (or supervisor decisions,
// conditionals, agent_call spawns), recomputing run status, saving, and
// propagating completion to a parent run if this run is a child spawned
// via agent_call. Called both by OnStepCompleted's normal path and by
// handleSupervisorDecision once a supervisor loop actually stops.
func (orchestrator *Orchestrator) finalizeStepCompletion(ctx context.Context, run *Run) error {
	log := orchestrator.logger.With("run_id", run.ID)

	// Check if any dependent steps can now be enqueued or, for
	// conditionals, resolved.
	if err := orchestrator.resolveSteps(ctx, run); err != nil {
		return err
	}

	if runIsComplete(run) {
		run.Status = "completed"
	} else {
		run.Status = "in_progress"
	}

	run.UpdatedAt = time.Now()

	if run.Status == "completed" {
		log.Info("run completed")
		orchestrator.appendEvent(ctx, run, "run_completed", "", "")
	}

	// Save the updated run back to the store
	if err := orchestrator.store.SaveRun(ctx, run); err != nil {
		log.Error("failed to save updated run", "error", err)
		return fmt.Errorf("failed to save updated run: %v", err)
	}

	// If this run was spawned by an agent_call step and has now
	// completed, propagate its designated output step's result back to
	// unblock the parent run's ParentStepID. Uses this run's own
	// AgentDefinition.OutputStep, which was already validated to exist
	// in spawnChildRun before this run was created.
	if run.Status == "completed" && run.ParentRunID != "" {
		agentDef, ok := orchestrator.agents.Get(run.AgentName)
		if !ok {
			log.Error("failed to propagate child run completion: unknown agent", "agent_name", run.AgentName)
			return fmt.Errorf("failed to propagate child run %s completion: unknown agent %q", run.ID, run.AgentName)
		}
		log.Info("propagating child run completion to parent", "parent_run_id", run.ParentRunID, "parent_step_id", run.ParentStepID)
		return orchestrator.OnStepCompleted(ctx, WebhookPayload{
			RunID:  run.ParentRunID,
			StepID: run.ParentStepID,
			Output: resolveOutputStepResult(run, agentDef.OutputStep),
		})
	}

	return nil
}

// appendEvent records one entry in run.Events, in the order this is
// called. Call sites mirror this file's existing log.Info calls at the
// same transitions, not a separately tracked set of moments.
func (orchestrator *Orchestrator) appendEvent(ctx context.Context, run *Run, eventType, stepID, detail string) {
	event := RunEvent{
		Timestamp: time.Now(),
		Type:      eventType,
		StepID:    stepID,
		Detail:    detail,
	}
	run.Events = append(run.Events, event)

	// Written directly to the store, not as part of run's own
	// SaveRun - Events is append-only by nature, so persisting one new
	// entry here as its own RunStore.AppendEvent call means SaveRun
	// never needs to re-marshal the whole, ever-growing Events slice
	// on every call (#81). A failure here is logged, not returned or
	// retried: a run's correctness never depends on its event log, and
	// returning an error from every one of appendEvent's many call
	// sites would mean threading this historically-non-failing call
	// into error paths that currently have none, for a purely
	// observability feature.
	if err := orchestrator.store.AppendEvent(ctx, run.ID, event); err != nil {
		orchestrator.logger.Error("failed to persist run event", "run_id", run.ID, "event_type", eventType, "error", err)
	}
}

// addCompletedStep mirrors appendEvent's pattern for run.CompletedSteps
// (#81): mutate the in-memory slice, then persist just the one new
// addition via RunStore.AppendCompletedStep rather than letting
// SaveRun re-marshal the whole, ever-growing slice.
//
// Unlike appendEvent, a failure here is returned, not just logged:
// CompletedSteps/SkippedSteps are functional state, not observability
// history - doneSet (and canEnqueueStep/runIsComplete through it) read
// them to decide what may still run and whether a run is finished. If
// this persist silently failed, SaveRun's blob omits the slice
// entirely (see storage.go's SaveRun), so the next GetRun - possibly
// from a different process entirely - would reconstruct a run that
// has forgotten this step ever completed, able to re-enqueue it or
// leave the run stuck indefinitely. A run's correctness does depend on
// this being durably persisted, so a failed append has to fail the
// step completion that triggered it, the same way a failed SaveRun
// already does everywhere else in this file.
func (orchestrator *Orchestrator) addCompletedStep(ctx context.Context, run *Run, stepID string) error {
	run.CompletedSteps = append(run.CompletedSteps, stepID)
	if err := orchestrator.store.AppendCompletedStep(ctx, run.ID, stepID); err != nil {
		return fmt.Errorf("failed to persist completed step %s: %w", stepID, err)
	}
	return nil
}

// addSkippedSteps is addCompletedStep's equivalent for
// run.SkippedSteps, taking several step IDs at once since a
// conditional's losing branch skips itself plus every step
// transitively depending on it in a single addition. Same
// error-propagation reasoning as addCompletedStep.
func (orchestrator *Orchestrator) addSkippedSteps(ctx context.Context, run *Run, stepIDs []string) error {
	run.SkippedSteps = append(run.SkippedSteps, stepIDs...)
	if err := orchestrator.store.AppendSkippedSteps(ctx, run.ID, stepIDs); err != nil {
		return fmt.Errorf("failed to persist skipped steps %v: %w", stepIDs, err)
	}
	return nil
}

// resolveOutputStepResult returns the real output an agent's
// OutputStep should propagate. For most step types this is just
// run.StepResults[stepID] directly. A conditional is the one
// exception: its own StepResults entry holds the winning branch's
// step ID (set where the conditional is resolved), not that branch's
// actual output, the same way a supervisor's entry holds whichever
// option last ran rather than the supervisor step's own identity. This
// follows that indirection, recursing in case the winning branch is
// itself another conditional.
func resolveOutputStepResult(run *Run, stepID string) string {
	step, ok := findStep(run.Steps, stepID)
	if ok && step.Type == StepTypeConditional {
		winner := run.StepResults[stepID]
		if winner == "" {
			return ""
		}
		return resolveOutputStepResult(run, winner)
	}
	return run.StepResults[stepID]
}

// findStep returns the step with the given ID from steps, if present.
func findStep(steps []StepDefinition, stepID string) (StepDefinition, bool) {
	for _, step := range steps {
		if step.ID == stepID {
			return step, true
		}
	}
	return StepDefinition{}, false
}

// enqueueSupervisorDecision enqueues a queue job for supervisorStep,
// reusing the same llm_call-shaped execution path in the worker (its
// PromptTemplate is resolved and sent as Input). The worker's response
// comes back through the normal webhook path, where OnStepCompleted
// recognizes it as a supervisor step and routes to
// handleSupervisorDecision instead of normal DAG progression.
//
// If supervisorStep.FirstIterationStep is set and no decision has been
// made for it yet (SupervisorIterations has no entry), the LLM call is
// skipped entirely for this one iteration: FirstIterationStep is
// enqueued directly, the same way an LLM-chosen option would be (see
// #56) - no model round trip needed to arrive at a fixed first move.
func (orchestrator *Orchestrator) enqueueSupervisorDecision(ctx context.Context, run *Run, supervisorStep StepDefinition) error {
	log := orchestrator.logger.With("run_id", run.ID, "step_id", supervisorStep.ID)

	if supervisorStep.FirstIterationStep != "" {
		if _, decided := run.SupervisorIterations[supervisorStep.ID]; !decided {
			optionStep, ok := findStep(run.Steps, supervisorStep.FirstIterationStep)
			if !ok {
				log.Error("first_iteration_step is not a step in this run", "first_iteration_step", supervisorStep.FirstIterationStep)
				return fmt.Errorf("supervisor step %s: first_iteration_step %q is not a step in this run", supervisorStep.ID, supervisorStep.FirstIterationStep)
			}
			run.SupervisorIterations[supervisorStep.ID]++
			run.ActiveSupervisorChoice[supervisorStep.ID] = supervisorStep.FirstIterationStep
			// Mark the supervisor step itself as "enqueued" too (no LLM
			// job actually backs this entry), so canEnqueueStep doesn't
			// see it as still pending and re-run this branch on the next
			// pass through the resolve loop.
			run.EnqueuedSteps[supervisorStep.ID] = "auto:" + supervisorStep.FirstIterationStep
			if err := orchestrator.store.SaveRun(ctx, run); err != nil {
				log.Error("failed to save updated run", "error", err)
				return fmt.Errorf("failed to save updated run: %v", err)
			}
			log.Info("first iteration step auto-picked, skipping LLM decision", "first_iteration_step", supervisorStep.FirstIterationStep)
			orchestrator.appendEvent(ctx, run, "supervisor_first_iteration_auto_picked", supervisorStep.ID, "first_iteration_step="+supervisorStep.FirstIterationStep)
			return orchestrator.enqueueOptionStep(ctx, run, optionStep)
		}
	}

	jobID, err := orchestrator.queueClient.Enqueue(
		ctx,
		supervisorStep.Type,
		StepPayload{
			RunID:     run.ID,
			StepID:    supervisorStep.ID,
			AgentName: run.AgentName,
			Tool:      supervisorStep.Tool,
			Options:   supervisorStep.Options,
			Input:     resolveStepInput(supervisorStep, run),
		}, 1)
	if err != nil {
		log.Error("failed to enqueue supervisor decision", "error", err)
		return fmt.Errorf("failed to enqueue supervisor decision for step %s: %v", supervisorStep.ID, err)
	}
	run.EnqueuedSteps[supervisorStep.ID] = jobID
	log.Info("supervisor decision requested", "iteration", run.SupervisorIterations[supervisorStep.ID], "job_id", jobID)
	orchestrator.appendEvent(ctx, run, "supervisor_decision_requested", supervisorStep.ID, fmt.Sprintf("iteration=%d job_id=%s", run.SupervisorIterations[supervisorStep.ID], jobID))
	return orchestrator.store.SaveRun(ctx, run)
}

// handleSupervisorDecision processes a supervisor step's LLM decision
// (decision is the worker's raw output for that step): it must exactly
// match SupervisorDoneSignal or one of supervisorStep.Options.
//
//   - An Options match, with fewer than MaxSupervisorIterations already
//     used, enqueues that option step and records it as the supervisor's
//     active choice, awaiting its completion to loop again.
//   - An Options match at the iteration cap is treated the same as a
//     "done" signal instead of enqueuing a 6th option, using the most
//     recently completed option's output as the result (#26/#16 scoping:
//     the cap is a ceiling on option executions, not decisions).
//   - SupervisorDoneSignal before any option has run is an error: there
//     is no prior option output to use as the supervisor's result, and
//     it most likely means the prompt isn't instructing the model
//     correctly.
func (orchestrator *Orchestrator) handleSupervisorDecision(ctx context.Context, run *Run, supervisorStep StepDefinition, decision string) error {
	log := orchestrator.logger.With("run_id", run.ID, "step_id", supervisorStep.ID)
	decision = strings.TrimSpace(decision)
	log.Info("supervisor decision received", "decision", decision)
	orchestrator.appendEvent(ctx, run, "supervisor_decision_received", supervisorStep.ID, "decision="+decision)

	isOption := false
	for _, opt := range supervisorStep.Options {
		if decision == opt {
			isOption = true
			break
		}
	}

	if !isOption && decision != SupervisorDoneSignal {
		log.Error("supervisor decision did not match any valid option", "decision", decision, "options", supervisorStep.Options)
		return fmt.Errorf("supervisor step %s: LLM output %q did not match \"%s\" or any of %v",
			supervisorStep.ID, decision, SupervisorDoneSignal, supervisorStep.Options)
	}

	atCap := run.SupervisorIterations[supervisorStep.ID] >= MaxSupervisorIterations
	if isOption && !atCap {
		run.SupervisorIterations[supervisorStep.ID]++
		run.ActiveSupervisorChoice[supervisorStep.ID] = decision
		if err := orchestrator.store.SaveRun(ctx, run); err != nil {
			log.Error("failed to save updated run", "error", err)
			return fmt.Errorf("failed to save updated run: %v", err)
		}

		optionStep, ok := findStep(run.Steps, decision)
		if !ok {
			log.Error("chosen option is not a step in this run", "decision", decision)
			return fmt.Errorf("supervisor step %s: chosen option %q is not a step in this run", supervisorStep.ID, decision)
		}
		return orchestrator.enqueueOptionStep(ctx, run, optionStep)
	}

	// Stopping: either the LLM said "done", or an Options pick hit the
	// iteration cap and is being force-stopped instead of enqueued.
	if run.SupervisorIterations[supervisorStep.ID] == 0 {
		log.Error("supervisor said done before any option ran")
		return fmt.Errorf("supervisor step %s: got %q before any option ran; the prompt must have the model pick an option first",
			supervisorStep.ID, SupervisorDoneSignal)
	}

	lastChoice := run.ActiveSupervisorChoice[supervisorStep.ID]
	delete(run.ActiveSupervisorChoice, supervisorStep.ID)

	run.StepResults[supervisorStep.ID] = run.StepResults[lastChoice]
	if err := orchestrator.addCompletedStep(ctx, run, supervisorStep.ID); err != nil {
		log.Error("failed to persist supervisor loop completion", "error", err)
		return err
	}
	log.Info("supervisor loop stopped", "reason", supervisorStopReason(atCap, decision), "iterations", run.SupervisorIterations[supervisorStep.ID], "last_choice", lastChoice)
	orchestrator.appendEvent(ctx, run, "supervisor_loop_stopped", supervisorStep.ID, fmt.Sprintf("reason=%s iterations=%d last_choice=%s", supervisorStopReason(atCap, decision), run.SupervisorIterations[supervisorStep.ID], lastChoice))
	return orchestrator.finalizeStepCompletion(ctx, run)
}

func supervisorStopReason(atCap bool, decision string) string {
	if atCap {
		return "iteration_cap"
	}
	return decision // "done"
}

// enqueueOptionStep enqueues optionStep the way a normal step is
// enqueued, bypassing the queueClient's job-type dispatch quirks by
// reusing the same shape as the main resolve loops in
// createRun/OnStepCompleted.
func (orchestrator *Orchestrator) enqueueOptionStep(ctx context.Context, run *Run, optionStep StepDefinition) error {
	log := orchestrator.logger.With("run_id", run.ID, "step_id", optionStep.ID)

	if optionStep.Type == StepTypeAgentCall {
		childRun, err := orchestrator.spawnChildRun(ctx, optionStep, run)
		if err != nil {
			log.Error("failed to spawn child run for option step", "error", err)
			return fmt.Errorf("failed to spawn child run for option step %s: %w", optionStep.ID, err)
		}
		run.EnqueuedSteps[optionStep.ID] = "run:" + childRun.ID
		log.Info("option step spawned a child run", "child_run_id", childRun.ID)
		orchestrator.appendEvent(ctx, run, "option_step_child_run_spawned", optionStep.ID, "child_run_id="+childRun.ID)
		return orchestrator.store.SaveRun(ctx, run)
	}

	jobID, err := orchestrator.queueClient.Enqueue(
		ctx,
		optionStep.Type,
		StepPayload{
			RunID:     run.ID,
			StepID:    optionStep.ID,
			AgentName: run.AgentName,
			Tool:      optionStep.Tool,
			Input:     resolveStepInput(optionStep, run),
		}, 1)
	if err != nil {
		log.Error("failed to enqueue option step", "step_type", optionStep.Type, "error", err)
		return fmt.Errorf("failed to enqueue option step %s: %v", optionStep.ID, err)
	}
	run.EnqueuedSteps[optionStep.ID] = jobID
	log.Info("option step enqueued", "step_type", optionStep.Type, "job_id", jobID)
	orchestrator.appendEvent(ctx, run, "option_step_enqueued", optionStep.ID, "job_id="+jobID)
	return orchestrator.store.SaveRun(ctx, run)
}

// evaluateCondition resolves condition's template placeholders and
// evaluates a single ==, !=, or contains comparison, e.g.
// "{{step_1.output}} == success" or "{{step_1.output}} contains success".
// Values are compared as bare, unquoted strings and quotes are treated as literal characters, not stripped.
//
// == and != require an exact match, which is reliable for tool_call
// output but brittle against free-form llm_call output (e.g. an LLM
// saying "Yes, that worked." instead of "success"). contains checks
// for a substring instead. Prefer instructing the llm_call's prompt to
// answer in a fixed vocabulary (e.g. "respond with exactly one word:
// success or failure") over relying on contains, since contains still
// only matches phrasing that happens to include the target word.
func evaluateCondition(condition string, run *Run) (bool, error) {
	// Find the operator and split into operands *before* resolving template
	// placeholders, so an operator-like substring inside a resolved value
	// (e.g. llm_call output containing "!=" or "contains") can never be
	// mistaken for the condition's actual operator (#30).
	var rawLeft, rawRight string
	var op string
	if idx := strings.Index(condition, "=="); idx != -1 {
		op, rawLeft, rawRight = "==", condition[:idx], condition[idx+len("=="):]
	} else if idx := strings.Index(condition, "!="); idx != -1 {
		op, rawLeft, rawRight = "!=", condition[:idx], condition[idx+len("!="):]
	} else if idx := strings.Index(condition, " contains "); idx != -1 {
		op, rawLeft, rawRight = "contains", condition[:idx], condition[idx+len(" contains "):]
	} else {
		return false, fmt.Errorf("unsupported condition format: %s", condition)
	}

	left := strings.TrimSpace(resolveTemplate(rawLeft, run))
	right := strings.TrimSpace(resolveTemplate(rawRight, run))

	switch op {
	case "==":
		return left == right, nil
	case "!=":
		return left != right, nil
	default: // contains
		return strings.Contains(left, right), nil
	}
}

// findTransitiveDependents returns a list of step IDs that are
// transitively dependent on the given stepID. It repeatedly scans
// steps, growing the skipped set until a full pass finds nothing new
// Currently O(N^2) but N is expected to be small.
func findTransitiveDependents(stepID string, steps []StepDefinition) []string {
	skipped := map[string]bool{stepID: true}
	for {
		changed := false
		for _, step := range steps {
			if skipped[step.ID] {
				continue
			}
			for _, dep := range step.DependsOn {
				if skipped[dep] {
					skipped[step.ID] = true
					changed = true
					break
				}
			}
		}
		if !changed {
			break
		}
	}

	delete(skipped, stepID)
	result := make([]string, 0, len(skipped))
	for id := range skipped {
		result = append(result, id)
	}
	return result
}
