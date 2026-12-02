package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

// RunStore handles persistence for Run state.
type RunStore interface {
	SaveRun(ctx context.Context, run *Run) error
	GetRun(ctx context.Context, runID string) (*Run, error)

	// GetRunState is GetRun without Events. The webhook hot path
	// (OnStepCompleted/OnStepFailed) never reads the event log, only
	// appends to it via AppendEvent, so fetching and JSON-decoding all
	// n events on each of a run's n completions was O(n^2) work for
	// nothing (#81). The returned Run's Events is empty, not the real
	// history: callers must not SaveRun-then-trust it as complete.
	GetRunState(ctx context.Context, runID string) (*Run, error)

	// ListRuns returns top-level runs (ParentRunID == "", i.e. not a
	// child run spawned via agent_call - see #53) newest first,
	// optionally filtered by opts, paginated via opts.Limit/opts.Offset.
	ListRuns(ctx context.Context, opts ListRunsOptions) ([]*Run, error)

	// AppendEvent persists one new RunEvent for runID, in addition to
	// (not instead of) it living in that Run's own in-memory Events
	// slice. Events is append-only by nature, so writing each entry
	// here as it happens means SaveRun never needs to re-marshal the
	// whole, ever-growing Events slice on every call (#81) - a run
	// with n events would otherwise pay O(n) cost on every single
	// SaveRun just to re-persist event history nothing about that call
	// actually changed.
	AppendEvent(ctx context.Context, runID string, event RunEvent) error

	// AppendCompletedStep and AppendSkippedSteps are CompletedSteps/
	// SkippedSteps's equivalent of AppendEvent: both fields only ever
	// grow by appending (nothing ever removes an entry - see
	// doneSet's callers), so persisting each addition directly here
	// means SaveRun never needs to re-marshal either ever-growing
	// slice on every call, the same reasoning and the same #81 this
	// entry documents for Events.
	AppendCompletedStep(ctx context.Context, runID, stepID string) error
	AppendSkippedSteps(ctx context.Context, runID string, stepIDs []string) error
}

// ListRunsOptions filters and paginates a ListRuns call. AgentName and
// Status are ANDed together when both are set; either left as "" means
// "don't filter on this field". Limit defaults to 20 and is capped at
// 100 if given as 0 or above the cap, so a caller can't accidentally
// request an unbounded scan.
type ListRunsOptions struct {
	AgentName string
	Status    string
	Limit     int
	Offset    int
}

const (
	defaultListRunsLimit = 20
	maxListRunsLimit     = 100
)

type RedisRunStore struct {
	client *redis.Client
	steps  *stepsCache
}

// persistedState records what a Run already has in Redis as of the
// last GetRun/SaveRun that touched it, so the next SaveRun can write
// only the difference instead of re-sending everything (#81). It hangs
// off the Run itself (unexported, so never serialized) because the
// orchestrator already carries one *Run from its GetRunState to its
// SaveRun. A Run with no persistedState (freshly created in memory)
// is simply treated as having nothing persisted yet.
type persistedState struct {
	stepsWritten bool
	results      map[string]string // StepResults entries already in the hash
	enqueued     map[string]string // EnqueuedSteps entries already in the hash
}

// stepsCache holds decoded Steps by run ID. Steps is written once at
// run creation and never changes (see SaveRun), so a cached copy can
// never go stale, and every webhook for a run would otherwise re-GET
// and re-decode the full step list. Bounded so a long-lived engine
// doesn't accumulate every run it ever saw; when full the oldest
// insertion is dropped. Cached slices are shared between callers and
// must be treated as read-only (the orchestrator never mutates Steps).
type stepsCache struct {
	mu    sync.Mutex
	max   int
	m     map[string][]StepDefinition
	order []string
}

func newStepsCache(max int) *stepsCache {
	return &stepsCache{max: max, m: make(map[string][]StepDefinition, max)}
}

func (c *stepsCache) get(runID string) ([]StepDefinition, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	steps, ok := c.m[runID]
	return steps, ok
}

func (c *stepsCache) put(runID string, steps []StepDefinition) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[runID]; !ok {
		if len(c.order) >= c.max {
			delete(c.m, c.order[0])
			c.order = c.order[1:]
		}
		c.order = append(c.order, runID)
	}
	c.m[runID] = steps
}

const stepsCacheSize = 1024

func NewRedisRunStore(redisURL string) (*RedisRunStore, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, err
	}
	client := redis.NewClient(opts)
	return &RedisRunStore{client: client, steps: newStepsCache(stepsCacheSize)}, nil
}

// SaveRun persists run and keeps three sorted-set indexes in sync so
// ListRuns never needs a KEYS scan (an anti-pattern in production
// Redis - O(N) and blocks the server): runs:by_time (every top-level
// run, for the unfiltered/default list), runs:by_agent:<agent_name>,
// and runs:by_status:<status>. Child runs (ParentRunID != "", spawned
// via agent_call) are persisted the same way but deliberately excluded
// from every index - "browse my runs" almost always means the
// top-level thing someone kicked off, not every internal sub-run an
// agent_call happened to spawn (#53).
//
// A run's Status can change across its lifetime (in_progress ->
// completed/failed), so every SaveRun call removes the run from all
// three possible status sets before adding it to the current one -
// cheap (ZREM is a no-op if the member isn't in that set) and always
// correct regardless of what the previous status was, without an
// extra read to find out.
//
// Six fields are deliberately excluded from this call's own blob
// (#81), each for its own reason rather than one general "trim the
// blob" pass:
//
//   - Steps is set once in CreateRun and never mutated again for the
//     life of a run, so it is written once (SetNX, and only on the
//     first SaveRun of a Run that hasn't loaded it from Redis) and
//     read back through a small in-process cache, never re-marshaled
//     or re-decoded per call.
//   - Events, CompletedSteps, and SkippedSteps each only ever grow by
//     appending (nothing ever removes an entry from any of the
//     three), and each entry is already persisted the instant it's
//     created, via AppendEvent/AppendCompletedStep/AppendSkippedSteps
//     (called from orchestrator.go) - so re-marshaling the whole,
//     ever-growing slice here on every call would re-persist history
//     this call never touched.
//   - StepResults and EnqueuedSteps are only ever added to or
//     overwritten, never removed, so they are stored as Redis hashes
//     and each SaveRun HSETs just the entries that are new or changed
//     since the Run was loaded (see persistedState), instead of
//     JSON-encoding every entry on every call.
//
// All of these costs were real and measured: see
// BenchmarkOnStepCompleted_LinearChain_Redis in
// redis_bench_integration_test.go. What remains per completion is
// reading the run's state back (raw hash/list reads, no JSON), which
// is linear in run size but with a small constant.
func (s *RedisRunStore) SaveRun(ctx context.Context, run *Run) error {
	blob := *run // shallow copy: slices/maps still point at run's own backing data, fine since nothing here mutates them
	blob.Steps = nil
	blob.Events = nil
	blob.CompletedSteps = nil
	blob.SkippedSteps = nil
	blob.StepResults = nil
	blob.EnqueuedSteps = nil

	data, err := json.Marshal(&blob)
	if err != nil {
		return err
	}

	state := run.persisted
	if state == nil {
		state = &persistedState{results: map[string]string{}, enqueued: map[string]string{}}
	}

	pipe := s.client.TxPipeline()
	pipe.Set(ctx, runKey(run.ID), data, 0)

	// Steps never changes after creation, so it is marshaled and sent
	// once, not on every call.
	if !state.stepsWritten {
		stepsData, err := json.Marshal(run.Steps)
		if err != nil {
			return err
		}
		pipe.SetNX(ctx, runStepsKey(run.ID), stepsData, 0)
	}

	// StepResults and EnqueuedSteps live in hashes and only entries
	// that are new or changed since this Run was loaded are written.
	resultsDelta := diffMap(run.StepResults, state.results)
	if len(resultsDelta) > 0 {
		pipe.HSet(ctx, runResultsKey(run.ID), resultsDelta)
	}
	enqueuedDelta := diffMap(run.EnqueuedSteps, state.enqueued)
	if len(enqueuedDelta) > 0 {
		pipe.HSet(ctx, runEnqueuedKey(run.ID), enqueuedDelta)
	}

	if run.ParentRunID == "" {
		score := float64(run.CreatedAt.UnixNano())
		pipe.ZAdd(ctx, runsByTimeKey(), redis.Z{Score: score, Member: run.ID})
		pipe.ZAdd(ctx, runsByAgentKey(run.AgentName), redis.Z{Score: score, Member: run.ID})

		for _, status := range []string{"in_progress", "completed", "failed"} {
			pipe.ZRem(ctx, runsByStatusKey(status), run.ID)
		}
		pipe.ZAdd(ctx, runsByStatusKey(run.Status), redis.Z{Score: score, Member: run.ID})
	}

	if _, err := pipe.Exec(ctx); err != nil {
		return err
	}

	// Only now that the write succeeded does the baseline advance, so a
	// failed SaveRun is retried with the same delta.
	for k, v := range resultsDelta {
		state.results[k] = v.(string)
	}
	for k, v := range enqueuedDelta {
		state.enqueued[k] = v.(string)
	}
	if !state.stepsWritten {
		state.stepsWritten = true
		s.steps.put(run.ID, run.Steps)
	}
	run.persisted = state
	return nil
}

// diffMap returns the entries of current that are missing from, or
// differ in, persisted, as the field/value pairs HSET wants. Entries
// are never removed from either map anywhere in the orchestrator, so
// there is no deletion half.
func diffMap(current, persisted map[string]string) map[string]interface{} {
	var delta map[string]interface{}
	for k, v := range current {
		if old, ok := persisted[k]; !ok || old != v {
			if delta == nil {
				delta = make(map[string]interface{})
			}
			delta[k] = v
		}
	}
	return delta
}

// BackfillIndexes populates runs:by_time, runs:by_agent:* and
// runs:by_status:* for runs saved before those indexes existed, which
// are otherwise reachable via GET /runs/:id but invisible to ListRuns
// (#65). It SCANs (never KEYS, which blocks Redis) for run:<id> keys,
// skips the auxiliary keys (run:<id>:steps, :events, ...), applies the
// same top-level-only rule SaveRun does, and ZADDs each run with the
// same score SaveRun would have used. ZADD is idempotent, so this is
// safe to run on every startup and to run concurrently with live
// traffic; it only ever adds entries for a run's *current* status, so
// a run SaveRun is mid-way through updating can't be left in two sets
// (SaveRun's own ZREM-then-ZADD runs in one transaction). Returns how
// many runs were indexed.
func (s *RedisRunStore) BackfillIndexes(ctx context.Context) (int, error) {
	indexed := 0
	var cursor uint64
	for {
		keys, next, err := s.client.Scan(ctx, cursor, "run:*", 500).Result()
		if err != nil {
			return indexed, err
		}
		for _, key := range keys {
			// run:<id> has exactly one colon; run:<id>:steps etc. have two.
			if strings.Count(key, ":") != 1 {
				continue
			}
			data, err := s.client.Get(ctx, key).Bytes()
			if err == redis.Nil {
				continue // expired/deleted between SCAN and GET
			}
			if err != nil {
				return indexed, err
			}
			var run Run
			if err := json.Unmarshal(data, &run); err != nil {
				return indexed, fmt.Errorf("backfill: %s: %w", key, err)
			}
			if run.ParentRunID != "" || run.ID == "" {
				continue
			}
			score := float64(run.CreatedAt.UnixNano())
			pipe := s.client.TxPipeline()
			pipe.ZAdd(ctx, runsByTimeKey(), redis.Z{Score: score, Member: run.ID})
			pipe.ZAdd(ctx, runsByAgentKey(run.AgentName), redis.Z{Score: score, Member: run.ID})
			pipe.ZAdd(ctx, runsByStatusKey(run.Status), redis.Z{Score: score, Member: run.ID})
			if _, err := pipe.Exec(ctx); err != nil {
				return indexed, err
			}
			indexed++
		}
		cursor = next
		if cursor == 0 {
			return indexed, nil
		}
	}
}

// AppendEvent pushes one new RunEvent onto runID's event list (see
// RunStore's doc comment for why this is separate from SaveRun). A
// Redis list, via RPUSH, is the natural fit: Events is append-only and
// always read in the order it was written, exactly what a list gives
// for O(1) per append instead of rewriting the whole history.
func (s *RedisRunStore) AppendEvent(ctx context.Context, runID string, event RunEvent) error {
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	return s.client.RPush(ctx, runEventsKey(runID), data).Err()
}

// AppendCompletedStep pushes one new step ID onto runID's completed
// list, the same RPUSH-based pattern as AppendEvent, for the same
// reason (see RunStore's doc comment).
func (s *RedisRunStore) AppendCompletedStep(ctx context.Context, runID, stepID string) error {
	return s.client.RPush(ctx, runCompletedStepsKey(runID), stepID).Err()
}

// AppendSkippedSteps pushes one or more new step IDs onto runID's
// skipped list in one call, since a conditional's losing branch can
// skip several steps at once (the branch itself plus every step
// transitively depending on it).
func (s *RedisRunStore) AppendSkippedSteps(ctx context.Context, runID string, stepIDs []string) error {
	if len(stepIDs) == 0 {
		return nil
	}
	args := make([]interface{}, len(stepIDs))
	for i, id := range stepIDs {
		args[i] = id
	}
	return s.client.RPush(ctx, runSkippedStepsKey(runID), args...).Err()
}

func (s *RedisRunStore) GetRun(ctx context.Context, runID string) (*Run, error) {
	return s.getRun(ctx, runID, true)
}

func (s *RedisRunStore) GetRunState(ctx context.Context, runID string) (*Run, error) {
	return s.getRun(ctx, runID, false)
}

func (s *RedisRunStore) getRun(ctx context.Context, runID string, withEvents bool) (*Run, error) {
	pipe := s.client.Pipeline()
	blobCmd := pipe.Get(ctx, runKey(runID))
	cachedSteps, stepsCached := s.steps.get(runID)
	var stepsCmd *redis.StringCmd
	if !stepsCached {
		stepsCmd = pipe.Get(ctx, runStepsKey(runID))
	}
	resultsCmd := pipe.HGetAll(ctx, runResultsKey(runID))
	enqueuedCmd := pipe.HGetAll(ctx, runEnqueuedKey(runID))
	var eventsCmd *redis.StringSliceCmd
	if withEvents {
		eventsCmd = pipe.LRange(ctx, runEventsKey(runID), 0, -1)
	}
	completedCmd := pipe.LRange(ctx, runCompletedStepsKey(runID), 0, -1)
	skippedCmd := pipe.LRange(ctx, runSkippedStepsKey(runID), 0, -1)
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, err
	}

	data, err := blobCmd.Bytes()
	if err == redis.Nil {
		return nil, nil // run not found
	}
	if err != nil {
		return nil, err
	}

	var run Run
	if err := json.Unmarshal(data, &run); err != nil {
		return nil, err
	}

	stepsWritten := false
	if stepsCached {
		run.Steps = cachedSteps
		stepsWritten = true
	} else if stepsData, err := stepsCmd.Bytes(); err == nil {
		if err := json.Unmarshal(stepsData, &run.Steps); err != nil {
			return nil, err
		}
		stepsWritten = true
		s.steps.put(runID, run.Steps)
	} else if err != redis.Nil {
		return nil, err
	}

	// StepResults/EnqueuedSteps: the hashes are the source of truth. A
	// run saved before they existed still has its entries in the blob
	// (json.Unmarshal above populated them); those are kept, but are
	// deliberately NOT recorded as persisted below, so the next SaveRun
	// sees them as new and migrates them into the hashes instead of
	// dropping them when the blob stops carrying these fields.
	hashResults, err := resultsCmd.Result()
	if err != nil && err != redis.Nil {
		return nil, err
	}
	hashEnqueued, err := enqueuedCmd.Result()
	if err != nil && err != redis.Nil {
		return nil, err
	}
	if run.StepResults == nil {
		run.StepResults = make(map[string]string, len(hashResults))
	}
	for k, v := range hashResults {
		run.StepResults[k] = v
	}
	if run.EnqueuedSteps == nil {
		run.EnqueuedSteps = make(map[string]string, len(hashEnqueued))
	}
	for k, v := range hashEnqueued {
		run.EnqueuedSteps[k] = v
	}
	run.persisted = &persistedState{stepsWritten: stepsWritten, results: hashResults, enqueued: hashEnqueued}

	run.Events = []RunEvent{}
	if withEvents {
		eventsData, err := eventsCmd.Result()
		if err != nil && err != redis.Nil {
			return nil, err
		}
		run.Events = make([]RunEvent, 0, len(eventsData))
		for _, raw := range eventsData {
			var event RunEvent
			if err := json.Unmarshal([]byte(raw), &event); err != nil {
				return nil, err
			}
			run.Events = append(run.Events, event)
		}
	}

	// A run saved before this split still has its real CompletedSteps/
	// SkippedSteps in the blob itself (json.Unmarshal above already
	// populated run.CompletedSteps/run.SkippedSteps from it), and has
	// no :completed_steps/:skipped_steps list key at all yet. Only
	// overwrite with the list's contents when it actually has entries,
	// so a legacy run's history is read from the blob instead of being
	// silently replaced by an empty list the first time it's fetched
	// under the new format - the list is the source of truth once a
	// run actually uses it (SaveRun excludes both fields from every
	// run's blob going forward, old or new, so a run that completes
	// even one more step after this deploys starts accumulating in the
	// list, same as it always did for Events).
	if completedSteps, err := completedCmd.Result(); err != nil && err != redis.Nil {
		return nil, err
	} else if len(completedSteps) > 0 {
		run.CompletedSteps = completedSteps
	}
	if skippedSteps, err := skippedCmd.Result(); err != nil && err != redis.Nil {
		return nil, err
	} else if len(skippedSteps) > 0 {
		run.SkippedSteps = skippedSteps
	}

	return &run, nil
}

// ListRuns picks the narrowest available index for opts (agent+status
// filtered runs use ZINTERSTORE against a temporary key so both
// filters apply together, agent-only or status-only use their
// dedicated set directly, no filter falls back to runs:by_time), then
// paginates it newest-first via ZREVRANGE.
func (s *RedisRunStore) ListRuns(ctx context.Context, opts ListRunsOptions) ([]*Run, error) {
	limit := opts.Limit
	if limit <= 0 || limit > maxListRunsLimit {
		limit = defaultListRunsLimit
	}

	key := runsByTimeKey()
	switch {
	case opts.AgentName != "" && opts.Status != "":
		// A key shared across every caller filtering on the same
		// agent+status would let two concurrent requests overwrite or
		// delete each other's ZINTERSTORE result mid-read - suffixing
		// with a fresh UUID per call keeps this request's temporary
		// key unique regardless of what anyone else is doing
		// concurrently. A short TTL is a backstop in case the deferred
		// Del below never runs (e.g. the process is killed), not the
		// actual isolation mechanism.
		key = "runs:tmp:by_agent_status:" + uuid.NewString()
		pipe := s.client.TxPipeline()
		pipe.ZInterStore(ctx, key, &redis.ZStore{
			Keys: []string{runsByAgentKey(opts.AgentName), runsByStatusKey(opts.Status)},
		})
		pipe.Expire(ctx, key, 30*time.Second)
		if _, err := pipe.Exec(ctx); err != nil {
			return nil, err
		}
		defer s.client.Del(ctx, key)
	case opts.AgentName != "":
		key = runsByAgentKey(opts.AgentName)
	case opts.Status != "":
		key = runsByStatusKey(opts.Status)
	}

	start := int64(opts.Offset)
	if start < 0 {
		start = 0 // a client-supplied negative offset would otherwise count from the end in ZRANGE instead of clamping to the first page
	}
	stop := start + int64(limit) - 1
	ids, err := s.client.ZRangeArgs(ctx, redis.ZRangeArgs{
		Key: key, Start: start, Stop: stop, Rev: true,
	}).Result()
	if err != nil {
		return nil, err
	}

	runs := make([]*Run, 0, len(ids))
	for _, id := range ids {
		run, err := s.GetRun(ctx, id)
		if err != nil {
			return nil, err
		}
		if run == nil {
			continue // index and the run's own key raced (e.g. an expiry); skip rather than fail the whole list
		}
		runs = append(runs, run)
	}
	return runs, nil
}

func runKey(runID string) string {
	return fmt.Sprintf("run:%s", runID)
}

func runStepsKey(runID string) string {
	return fmt.Sprintf("run:%s:steps", runID)
}

func runResultsKey(runID string) string {
	return fmt.Sprintf("run:%s:step_results", runID)
}

func runEnqueuedKey(runID string) string {
	return fmt.Sprintf("run:%s:enqueued_steps", runID)
}

func runEventsKey(runID string) string {
	return fmt.Sprintf("run:%s:events", runID)
}

func runCompletedStepsKey(runID string) string {
	return fmt.Sprintf("run:%s:completed_steps", runID)
}

func runSkippedStepsKey(runID string) string {
	return fmt.Sprintf("run:%s:skipped_steps", runID)
}

func runsByTimeKey() string {
	return "runs:by_time"
}

func runsByAgentKey(agentName string) string {
	return fmt.Sprintf("runs:by_agent:%s", agentName)
}

func runsByStatusKey(status string) string {
	return fmt.Sprintf("runs:by_status:%s", status)
}
