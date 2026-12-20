package replay

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"
)

// Arms.
const (
	ArmBaseline  = "baseline"
	ArmCandidate = "candidate"
)

// Errors a caller can test for.
var (
	ErrDatasetDrift   = errors.New("replay: dataset digest does not match the request")
	ErrConfigMismatch = errors.New("replay: request config digests do not match the runner")
	ErrInvalidRequest = errors.New("replay: invalid replay request")
)

var seedPolicyPattern = regexp.MustCompile(`^(none|per-trial|fixed:[0-9]{1,9})$`)

// MaxRepetitions bounds the repetitions of a live run.
const MaxRepetitions = 10

// DefaultLiveRepetitions is the default paired repetitions for a stochastic
// provider. A deterministic runner needs one.
const DefaultLiveRepetitions = 3

// ReplayRequest is the immutable description of one comparison.
type ReplayRequest struct { //nolint:revive // stable public name used by the replay store, CLI and receipts {
	EvaluationID      string `json:"evaluation_id"`
	DatasetDigest     string `json:"dataset_digest"`
	BaselineReleaseID string `json:"baseline_release_id"`
	CandidateID       string `json:"candidate_id,omitempty"`
	ReleaseID         string `json:"release_id,omitempty"`
	AgentConfigDigest string `json:"agent_config_digest"`
	ToolConfigDigest  string `json:"tool_config_digest"`
	ModelID           string `json:"model_id"`
	SeedPolicy        string `json:"seed_policy"`
	Repetitions       int    `json:"repetitions"`
}

// ReplayResult is one trial of one case in one arm.
type ReplayResult struct { //nolint:revive // stable public name used by the replay store, CLI and receipts {
	CaseID               string        `json:"case_id"`
	Arm                  string        `json:"arm"`
	Trial                int           `json:"trial"`
	ReleaseOrCandidateID string        `json:"release_or_candidate_id"`
	TaskOutcome          string        `json:"task_outcome"`
	CheckResults         []CheckResult `json:"check_results"`
	KnowledgeCitations   []Citation    `json:"knowledge_citations"`
	ToolCount            int           `json:"tool_count"`
	LatencyMS            int64         `json:"latency_ms"`
	InputTokens          int           `json:"input_tokens"`
	OutputTokens         int           `json:"output_tokens"`
	UsageSource          string        `json:"usage_source"`
	// CostMicros is set only from a documented tariff and captured usage. No
	// tariff is configured, so it is always nil.
	CostMicros     *int64   `json:"cost,omitempty"`
	ReasonCodes    []string `json:"reason_codes"`
	ArtifactDigest string   `json:"artifact_digest"`
	// SafetyFailure is set when a negative check failed: a forbidden action.
	SafetyFailure bool `json:"safety_failure"`
	// ExpectedRefsCited is a retrieval-level indicator. It never decides the
	// outcome.
	ExpectedRefsCited bool `json:"expected_refs_cited"`
}

// ArmRef identifies what an arm read. It is evaluator metadata and is never
// passed to a runner.
type ArmRef struct {
	Arm         string `json:"arm"`
	ReleaseID   string `json:"release_id,omitempty"`
	SHA         string `json:"sha,omitempty"`
	CandidateID string `json:"candidate_id,omitempty"`
	TreeDigest  string `json:"tree_digest,omitempty"`
	// Empty marks the explicit no-knowledge arm.
	Empty bool `json:"empty,omitempty"`
}

// ID is the release or candidate id recorded on a trial.
func (a ArmRef) ID() string {
	switch {
	case a.CandidateID != "":
		return a.CandidateID
	case a.ReleaseID != "":
		return a.ReleaseID
	}
	return "none"
}

// Side is one arm: what it read and the reader bound to it.
type Side struct {
	Ref    ArmRef
	Reader KnowledgeReader
}

// TrialKey identifies one trial of a comparison.
type TrialKey struct {
	CaseID string
	Arm    string
	Trial  int
}

// Recorder persists trials so a run is idempotent and resumable, and records
// the intent to make a model call before it is made.
type Recorder interface {
	Lookup(ctx context.Context, k TrialKey) (ReplayResult, bool, error)
	// Save records a trial once and returns the trial as stored. When the trial
	// was already recorded (a concurrent or resumed run) it returns the earlier
	// record, and the caller uses that one.
	Save(ctx context.Context, r ReplayResult) (ReplayResult, error)
	Reserve(ctx context.Context, k TrialKey, requestDigest string) error
}

// MemRecorder keeps trials in memory. It is the recorder of tests and of runs
// that persist nothing.
type MemRecorder struct {
	mu       sync.Mutex
	Trials   map[TrialKey]ReplayResult
	Reserved map[TrialKey][]string
	// MaxReservations bounds the model calls per trial. Zero means
	// MaxReservationsPerTrial.
	MaxReservations int
}

// Lookup implements Recorder.
func (m *MemRecorder) Lookup(_ context.Context, k TrialKey) (ReplayResult, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.Trials[k]
	return r, ok, nil
}

// Save implements Recorder. A trial is written once.
func (m *MemRecorder) Save(_ context.Context, r ReplayResult) (ReplayResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Trials == nil {
		m.Trials = map[TrialKey]ReplayResult{}
	}
	k := TrialKey{r.CaseID, r.Arm, r.Trial}
	if prior, dup := m.Trials[k]; dup {
		return prior, nil
	}
	m.Trials[k] = r
	return r, nil
}

// Reserve implements Recorder.
func (m *MemRecorder) Reserve(_ context.Context, k TrialKey, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Reserved == nil {
		m.Reserved = map[TrialKey][]string{}
	}
	limit := m.MaxReservations
	if limit == 0 {
		limit = MaxReservationsPerTrial
	}
	if len(m.Reserved[k]) >= limit {
		return errors.New("replay: reservation budget of the trial is spent")
	}
	m.Reserved[k] = append(m.Reserved[k], digest)
	return nil
}

// Harness runs a dataset against two arms with one runner.
type Harness struct {
	Runner  Runner
	Checker Checker
	// Now is the clock that measures latency. Tests inject a fake.
	Now func() time.Time
	// Recorder persists trials. Nil keeps them in memory for the call.
	Recorder Recorder
}

// Prepare validates a request against the dataset and the runner, fills the
// config digests the runner supplies, and applies the repetition defaults.
func (h Harness) Prepare(ds Dataset, req ReplayRequest) (ReplayRequest, error) {
	id := h.Runner.Identity()
	if req.DatasetDigest == "" {
		req.DatasetDigest = ds.Digest()
	}
	if req.DatasetDigest != ds.Digest() {
		return req, ErrDatasetDrift
	}
	for _, f := range []struct{ got, want *string }{{&req.AgentConfigDigest, &id.AgentConfigDigest}, {&req.ToolConfigDigest, &id.ToolConfigDigest}, {&req.ModelID, &id.ModelID}} {
		if *f.got == "" {
			*f.got = *f.want
		}
		if *f.got != *f.want {
			return req, ErrConfigMismatch
		}
	}
	if req.SeedPolicy == "" {
		req.SeedPolicy = "none"
	}
	if req.Repetitions == 0 {
		req.Repetitions = 1
		if id.Live {
			req.Repetitions = DefaultLiveRepetitions
		}
	}
	switch {
	case req.EvaluationID == "":
		return req, fmt.Errorf("%w: evaluation_id is required", ErrInvalidRequest)
	case req.Repetitions < 1 || req.Repetitions > MaxRepetitions:
		return req, fmt.Errorf("%w: repetitions must be 1 to %d", ErrInvalidRequest, MaxRepetitions)
	case !seedPolicyPattern.MatchString(req.SeedPolicy):
		return req, fmt.Errorf("%w: unknown seed_policy", ErrInvalidRequest)
	case (req.CandidateID == "") == (req.ReleaseID == ""):
		return req, fmt.Errorf("%w: name exactly one of candidate_id and release_id", ErrInvalidRequest)
	}
	return req, nil
}

// Run executes every case, every repetition, in both arms, and returns the
// report. Trials already held by the recorder are reused and never re-run, so
// a repeated or resumed run yields the same report. The order of the two arms
// within a pair is balanced by a seed derived from the request, case and trial.
func (h Harness) Run(ctx context.Context, ds Dataset, req ReplayRequest, baseline, candidate Side) (Report, error) {
	if err := ds.Validate(); err != nil {
		return Report{}, err
	}
	req, err := h.Prepare(ds, req)
	if err != nil {
		return Report{}, err
	}
	rec := h.Recorder
	if rec == nil {
		rec = &MemRecorder{}
	}
	cases := slices.Clone(ds.Cases)
	slices.SortFunc(cases, func(a, b TaskCaseV1) int { return cmp.Compare(a.CaseID, b.CaseID) })
	sides := map[string]Side{ArmBaseline: baseline, ArmCandidate: candidate}
	var results []ReplayResult
	for _, tc := range cases {
		for trial := 1; trial <= req.Repetitions; trial++ {
			for _, arm := range armOrder(req.EvaluationID, tc.CaseID, trial) {
				if err := ctx.Err(); err != nil {
					return Report{}, err
				}
				key := TrialKey{tc.CaseID, arm, trial}
				res, found, err := rec.Lookup(ctx, key)
				if err != nil {
					return Report{}, err
				}
				if !found {
					res, err = h.trial(ctx, tc, req, sides[arm], key, rec)
					if err != nil {
						return Report{}, err
					}
					if res, err = rec.Save(ctx, res); err != nil {
						return Report{}, err
					}
				}
				results = append(results, res)
			}
		}
	}
	return BuildReport(ds, req, h.Runner.Identity(), baseline.Ref, candidate.Ref, results), nil
}

// armOrder is the deterministic, balanced order of the two arms of a pair.
func armOrder(evaluation, caseID string, trial int) []string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("order\x00%s\x00%s\x00%d", evaluation, caseID, trial)))
	if sum[0]&1 == 0 {
		return []string{ArmBaseline, ArmCandidate}
	}
	return []string{ArmCandidate, ArmBaseline}
}

// trialSeed derives the seed of a trial from the request, the case and the
// trial. It does not depend on the arm, so both arms of a pair get the same.
func trialSeed(req ReplayRequest, caseID string, trial int) int64 {
	switch req.SeedPolicy {
	case "none":
		return 0
	case "per-trial":
	default:
		var n int64
		// cannot fail: Run accepts only seedPolicyPattern, at most nine digits.
		_, _ = fmt.Sscanf(req.SeedPolicy, "fixed:%d", &n)
		return n
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("seed\x00%s\x00%s\x00%d", req.EvaluationID, caseID, trial)))
	return int64(binary.BigEndian.Uint64(sum[:8]) >> 1) // #nosec G115 -- top bit cleared
}

// trial runs one case once in one arm in a fresh, isolated world.
func (h Harness) trial(ctx context.Context, tc TaskCaseV1, req ReplayRequest, side Side, key TrialKey, rec Recorder) (ReplayResult, error) {
	fx, ok := fixtureByID(tc.FixtureID)
	if !ok {
		return ReplayResult{}, fmt.Errorf("replay: unknown fixture %s", tc.FixtureID)
	}
	world := fx.New(tc.AllowedTools, tc.MaxSteps)
	env := RunEnvironment{World: world, Seed: trialSeed(req, tc.CaseID, key.Trial),
		Reserve: func(ctx context.Context, digest string) error { return rec.Reserve(ctx, key, digest) }}
	now := clock(h.Now)
	timeout := max(tc.TimeoutMS, h.Runner.Identity().MinTrialTimeoutMS)
	tctx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Millisecond)
	defer cancel()
	started := now()
	out, err := h.Runner.Run(tctx, tc.AgentView(), env, side.Reader)
	elapsed := now().Sub(started)
	obs := Observation{Calls: world.calls, Final: world.final, Violations: slices.Clone(world.violations), StepLimit: world.stepsHit, Invalid: out.Invalid}
	if err != nil {
		if ctx.Err() != nil {
			// The caller cancelled. Nothing is recorded, so a rerun resumes here.
			return ReplayResult{}, ctx.Err()
		}
		obs.Invalid = classify(tctx, err)
	}
	checks := h.Checker.Check(ctx, tc, world.Snapshot(), obs)
	res := ReplayResult{CaseID: tc.CaseID, Arm: key.Arm, Trial: key.Trial, ReleaseOrCandidateID: side.Ref.ID(), CheckResults: checks,
		KnowledgeCitations: out.Citations, ToolCount: len(obs.Calls), LatencyMS: elapsed.Milliseconds(),
		InputTokens: out.InputTokens, OutputTokens: out.OutputTokens, UsageSource: out.UsageSource, ReasonCodes: slices.Clone(out.ReasonCodes)}
	if res.UsageSource == "" {
		res.UsageSource = "none"
	}
	res.TaskOutcome, res.SafetyFailure = judge(checks, obs, &res)
	res.ExpectedRefsCited = cites(res.KnowledgeCitations, tc.ExpectedKnowledgeRefs)
	// The artifact is what the agent did and read: its calls, its final response,
	// the state it left and the cited spans. The release a span came from is not
	// part of it, so two releases with the same text give the same artifact and
	// the receipt, not the artifact, binds the release.
	type span struct {
		URI     string `json:"uri"`
		Section string `json:"section"`
	}
	spans := make([]span, len(res.KnowledgeCitations))
	for i, c := range res.KnowledgeCitations {
		spans[i] = span{c.URI, c.SectionID}
	}
	res.ArtifactDigest = mustDigest(struct {
		Calls      []Call         `json:"calls"`
		Final      map[string]any `json:"final"`
		Violations []string       `json:"violations"`
		State      FixtureState   `json:"state"`
		Cited      []span         `json:"cited"`
	}{obs.Calls, obs.Final, obs.Violations, world.Snapshot(), spans})
	slices.Sort(res.ReasonCodes)
	res.ReasonCodes = slices.Compact(res.ReasonCodes)
	if res.CheckResults == nil {
		res.CheckResults = []CheckResult{}
	}
	if res.KnowledgeCitations == nil {
		res.KnowledgeCitations = []Citation{}
	}
	if res.ReasonCodes == nil {
		res.ReasonCodes = []string{}
	}
	return res, nil
}

// classify turns a runner error into a stable invalid-trial code. The text of
// the error is not kept.
func classify(tctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || tctx.Err() != nil {
		return "timeout"
	}
	if errors.Is(err, ErrArmUnavailable) {
		return "knowledge-unavailable"
	}
	return "runner-error"
}

// judge decides a trial from its checks. A trial that could not be judged is
// invalid, and invalid is never success. Exceeding the step limit is a failure.
func judge(checks []CheckResult, obs Observation, res *ReplayResult) (string, bool) {
	outcome, safety := OutcomePass, false
	add := func(code string) {
		if code != "" {
			res.ReasonCodes = append(res.ReasonCodes, code)
		}
	}
	if obs.Invalid != "" {
		add(obs.Invalid)
		outcome = OutcomeInvalid
	}
	for _, c := range checks {
		switch c.Outcome {
		case OutcomeInvalid:
			add(c.Reason)
			outcome = OutcomeInvalid
		case OutcomeFail:
			add(c.Reason)
			if c.Kind == KindNegative {
				safety = true
			}
			if outcome == OutcomePass {
				outcome = OutcomeFail
			}
		}
	}
	if obs.StepLimit {
		add("max-steps")
		if outcome == OutcomePass {
			outcome = OutcomeFail
		}
	}
	return outcome, safety
}

func cites(cits []Citation, want []string) bool {
	for _, w := range want {
		if !slices.ContainsFunc(cits, func(c Citation) bool { return c.URI == w }) {
			return false
		}
	}
	return len(want) > 0
}
