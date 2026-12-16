package curator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
)

// Curator runs one bounded investigation. It has no network access of its own:
// every read goes through Backend, every provider call through Provider, and
// every cost through Ledger. It cannot execute code, fetch a URL, write to
// Git or merge.
type Curator struct {
	Backend  Backend
	Ledger   Ledger
	Provider Completer
	Policy   ModelPolicy
	// Extractors are explicit, configured deterministic rules. None are
	// built in. A workspace with no extractors and no model proposes nothing.
	Extractors []Rule
	Registry   *Registry
	Paths      PathPolicy
	Limits     Limits
	Clock      func() time.Time
	// Sleep waits between retries. Tests replace it.
	Sleep func(context.Context, time.Duration) error
	// DataAccess configures data-access contract validation (data-access contracts). Nil is
	// the default policy.
	DataAccess *DataAccessGate
	// Procedures is the optional deterministic synthesis of skills for gaps made
	// from mined procedures (procedure mining). Nil leaves those gaps to the model.
	Procedures ProcedureSynth
	// MaxRetries bounds retries of a rate-limited or unavailable provider
	// for one step (default 3). Each retry is a new, counted call.
	MaxRetries int
}

func (c *Curator) now() time.Time {
	if c.Clock != nil {
		return c.Clock().UTC()
	}
	return time.Now().UTC()
}

func (c *Curator) sleep(ctx context.Context, d time.Duration) error {
	if c.Sleep != nil {
		return c.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Curator) registry() *Registry {
	if c.Registry != nil {
		return c.Registry
	}
	return DefaultRegistry()
}

func (c *Curator) limits() Limits {
	if c.Limits.MaxEdits == 0 {
		return DefaultLimits()
	}
	return c.Limits
}

const maxStrikes = 3

// Investigate gathers context, optionally runs configured deterministic
// extractors, then runs a bounded model loop, and returns a decision. An
// error means infrastructure failure or cancellation. A refusal, a budget
// stop and a rejected proposal are decisions, never errors, and are never
// approved automatically.
func (c *Curator) Investigate(ctx context.Context, ic InvestigationContext) (ProposalDecision, error) {
	if c.Backend == nil || c.Ledger == nil {
		return ProposalDecision{}, errors.New("curator needs a backend and a ledger")
	}
	if ic.AttemptID == "" || ic.WorkspaceID == "" || ic.GapID == "" || ic.BaseReleaseID == "" {
		return ProposalDecision{}, errors.New("investigation context is missing an identifier")
	}
	ic.Budget = ic.Budget.Normalize()
	if prior, ok, err := c.Ledger.Decision(ctx, ic); err != nil || ok {
		return prior, err
	}
	state, err := c.Ledger.Begin(ctx, ic, c.now())
	if err != nil {
		return ProposalDecision{}, err
	}
	ic.Budget = state.Limits
	gap, err := c.Backend.Gap(ctx, ic)
	if err != nil {
		return ProposalDecision{}, err
	}
	base, err := c.Backend.Base(ctx, ic)
	if err != nil {
		return ProposalDecision{}, err
	}
	sources, err := c.Backend.Sources(ctx, ic)
	if err != nil {
		return ProposalDecision{}, err
	}
	r := &run{c: c, ic: ic, state: state, reg: c.registry(), sess: newSession(ic, c.Backend, gap, base, sources), lim: c.limits()}
	r.sess.allowPersonalData = c.Policy.AllowPersonalData
	if err := r.loadActions(ctx); err != nil {
		return ProposalDecision{}, err
	}
	dec, err := r.investigate(ctx)
	if err != nil {
		return ProposalDecision{}, err
	}
	dec = r.finish(dec)
	if err := c.Ledger.SaveDecision(ctx, ic, dec); err != nil {
		return ProposalDecision{}, err
	}
	return dec, nil
}

type run struct {
	c        *Curator
	ic       InvestigationContext
	state    BudgetState
	reg      *Registry
	sess     *Session
	lim      Limits
	tr       transcript
	seed     []KnowledgeHit
	rows     map[int][]Action // by step
	nextSeq  int
	strikes  int
	fallback *ProposalDecision
}

func (r *run) loadActions(ctx context.Context) error {
	actions, err := r.c.Ledger.Actions(ctx, r.ic)
	if err != nil {
		return err
	}
	r.rows = map[int][]Action{}
	for _, a := range actions {
		r.rows[a.Step] = append(r.rows[a.Step], a)
		r.nextSeq = max(r.nextSeq, a.Seq+1)
	}
	return nil
}

// record appends an immutable row. It is idempotent on (step, kind, try), so a
// replayed step cannot double-write.
func (r *run) record(ctx context.Context, a Action) error {
	a.Seq = r.nextSeq
	r.nextSeq++
	return r.c.Ledger.Append(ctx, r.ic, a)
}

// recordStop records the row of a step that ends the run anyway. A failed
// write is logged and does not change the stop: the run abstains either way,
// and a lost lease also fails the decision write that follows.
func (r *run) recordStop(ctx context.Context, a Action) {
	if err := r.record(ctx, a); err != nil {
		slog.WarnContext(ctx, "curator stop not recorded", "attempt", r.ic.AttemptID, "step", a.Step, "outcome", a.Outcome, "error_type", fmt.Sprintf("%T", err))
	}
}

// reserve books res in the ledger. It returns a stop decision when a budget
// is exhausted, nil when the reservation was granted, and an error when the
// ledger could not be read or written.
func (r *run) reserve(ctx context.Context, res Reservation) (*ProposalDecision, error) {
	res.Now = r.c.now()
	state, err := r.c.Ledger.Reserve(ctx, r.ic, res)
	if reason, ok := IsExhausted(err); ok {
		d := r.stop(ReasonBudget, reason)
		return &d, nil
	}
	if err != nil {
		return nil, err
	}
	r.state = state
	return nil, nil
}

func (r *run) investigate(ctx context.Context) (ProposalDecision, error) {
	if r.sess.Gap.Category == "execution-failure" {
		return r.none(DecisionNoChange, ReasonNotKnowledge, "execution failures are not knowledge changes"), nil
	}
	if err := r.record(ctx, Action{Step: -1, Kind: KindGather, Name: "context", InputDigest: DigestOf(r.ic.GapID),
		OutputDigest: DigestOf(r.sess.Base.TreeDigest), Outcome: OutcomeOK, EvidenceIDs: r.ic.AllowedSourceIDs}); err != nil {
		return ProposalDecision{}, err
	}
	if len(r.c.Extractors) > 0 {
		dec, done, err := r.extract(ctx)
		if err != nil || done {
			return dec, err
		}
	}
	if r.c.Procedures != nil && r.sess.Gap.Category == "missing-procedure" {
		dec, done, err := r.procedure(ctx)
		if err != nil || done {
			return dec, err
		}
	}
	if r.c.Provider == nil || !r.c.Policy.Enabled {
		if r.fallback != nil {
			return *r.fallback, nil
		}
		reason := ReasonModelDisabled
		if len(r.c.Extractors) == 0 {
			reason = ReasonNoCurator
		}
		return r.none(DecisionInsufficient, reason, "no configured extractor produced a grounded edit and no model is enabled"), nil
	}
	if !r.c.Policy.AllowDataTransfer {
		return r.none(DecisionInsufficient, ReasonDataPolicy, "workspace data policy does not allow sending content to a model provider"), nil
	}
	if len(r.ic.AllowedSourceIDs) == 0 {
		return r.none(DecisionInsufficient, ReasonNoEvidence, "no source snapshots are available for this attempt"), nil
	}
	r.seedKnowledge()
	size := 0
	for _, h := range r.seed {
		size += len(h.Excerpt)
	}
	d, err := r.reserve(ctx, Reservation{Key: "seed", EvidenceBytes: int64(size)})
	if err != nil {
		return ProposalDecision{}, err
	}
	if d != nil {
		return *d, nil
	}
	return r.loop(ctx)
}

// seedKnowledge puts the few most relevant existing excerpts in the first
// prompt. They carry byte ranges and count against the evidence budget.
func (r *run) seedKnowledge() {
	q := r.sess.Gap.Summary + " " + r.sess.Gap.Observed + " " + r.sess.Gap.Expected
	hits := r.sess.Index.Search(policy.Redact(clip(q, 300)), "", 3)
	for i := range hits {
		hits[i].Excerpt = r.sess.egress(policy.Redact(hits[i].Excerpt))
	}
	r.seed = hits
}

func (r *run) none(decision, reason, summary string) ProposalDecision {
	return ProposalDecision{SchemaVersion: SchemaVersion, Decision: decision, Method: "none", AbstainReason: reason,
		Summary: summary, Risk: "low", PromptVersion: PromptVersion}
}

// stop ends the attempt with a visible, non-approving decision.
func (r *run) stop(reason, detail string) ProposalDecision {
	d := r.none(DecisionInsufficient, reason, "Investigation stopped: "+reason)
	d.ReasonDetail = detail
	if r.c.Provider != nil {
		d.Method = "model"
		d.Model = r.c.Provider.Name()
	}
	if reason == ReasonConflict || reason == ReasonSecondaryOnly {
		d.Decision = DecisionEscalate
	}
	return d
}

func (r *run) finish(d ProposalDecision) ProposalDecision {
	d.SchemaVersion = SchemaVersion
	d.BaseSHA, d.BaseTreeDigest = r.sess.Base.SHA, r.sess.Base.TreeDigest
	d.Budget = r.state.Used
	if d.Risk == "" {
		d.Risk = "low"
	}
	if len(d.ExperienceIDs) == 0 && d.Method == "none" {
		d.ExperienceIDs = r.ic.ExperienceIDs
	}
	return d
}

// ---- model loop ----

// loop runs model steps until a terminal action or a stop. A reply of n
// actions occupies steps step..step+n-1: each action is dispatched, budgeted
// and recorded under its own step, so a batch replays exactly like the same
// actions sent one per reply, and the next model step is step+n.
func (r *run) loop(ctx context.Context) (ProposalDecision, error) {
	for step := 0; ; {
		acts, stopped, err := r.modelStep(ctx, step)
		if err != nil {
			return ProposalDecision{}, err
		}
		if stopped != nil {
			return *stopped, nil
		}
		if len(acts) > 1 && r.batchHasTerminal(acts) {
			r.strikes++
			r.tr.add(step, "actions (rejected)", `{"error":"terminal-action-in-batch","detail":"send propose_patch or abstain alone"}`)
			if err := r.record(ctx, Action{Step: step, Kind: KindValidate, Name: "batch", Outcome: OutcomeInvalid, Reason: "terminal-in-batch"}); err != nil {
				return ProposalDecision{}, err
			}
			if r.strikes >= maxStrikes {
				return r.stop(ReasonValidation, "too many rejected actions"), nil
			}
			step++
			continue
		}
		for i, act := range acts {
			dec, done, err := r.dispatch(ctx, step+i, act)
			if err != nil {
				return ProposalDecision{}, err
			}
			if done {
				return dec, nil
			}
			if r.strikes >= maxStrikes {
				return r.stop(ReasonValidation, "too many rejected actions"), nil
			}
		}
		step += len(acts)
	}
}

// batchHasTerminal reports a terminal action in a batch. Terminal actions end
// the attempt, so they are accepted only on their own.
func (r *run) batchHasTerminal(acts []modelAction) bool {
	for _, a := range acts {
		if t, ok := r.reg.Lookup(a.Action); ok && t.Terminal {
			return true
		}
	}
	return false
}

type providerClass int

const (
	classRate providerClass = iota
	classTransient
	classDenied
)

func classify(err error) providerClass {
	var pe ProviderError
	switch {
	case errors.Is(err, ErrRateLimited):
		return classRate
	case errors.As(err, &pe):
		switch s := pe.ProviderStatus(); {
		case s == 429:
			return classRate
		case s == 408 || s >= 500:
			return classTransient
		}
		return classDenied
	case errors.Is(err, ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		return classTransient
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return classTransient
	}
	return classDenied
}

func (r *run) maxRetries() int {
	if r.c.MaxRetries > 0 {
		return r.c.MaxRetries
	}
	return 3
}

// modelTally counts a step's recorded model rows that did not end it.
type modelTally struct {
	invalid, transient, tries int
}

// replayModelStep reads the step's recorded model rows. done is true when a
// recorded row ends the step: a stored action is returned as is, and a stored
// denial or an unreadable action stops the run. Otherwise the tally says how
// many tries were invalid or transient, so the step resumes where it was.
func (r *run) replayModelStep(step int) (acts []modelAction, d *ProposalDecision, done bool, tally modelTally) {
	for _, row := range r.rows[step] {
		if row.Kind != KindModel {
			continue
		}
		switch row.Outcome {
		case OutcomeOK:
			acts, err := decodeReply(row.Payload)
			if err != nil {
				stop := r.stop(ReasonReplay, "stored action cannot be replayed")
				return nil, &stop, true, tally
			}
			return acts, nil, true, tally
		case OutcomeDenied:
			// A recorded terminal denial ends the step the same way on replay. It
			// is never retried with a fresh provider call.
			stop := r.stop(ReasonModelUnavailable, DetailProviderRefused)
			if row.Reason == ReasonUnsafeOutput {
				stop = r.stop(ReasonUnsafeOutput, "the reply matched a secret pattern")
			}
			return nil, &stop, true, tally
		case OutcomeInvalid:
			tally.invalid++
		case OutcomeRateLimited, OutcomeUnavailable:
			tally.transient++
		}
	}
	for _, row := range r.rows[step] {
		if row.Kind == KindModel {
			tally.tries++
		}
	}
	return nil, nil, false, tally
}

// providerFailed releases the reservation of a failed provider call and
// records the try. A refusal returns the decision that ends the run; a rate
// limit or an outage returns neither, and the caller retries.
func (r *run) providerFailed(ctx context.Context, row Action, key string, est int64, maxOut int, err error) (*ProposalDecision, error) {
	state, serr := r.c.Ledger.Settle(ctx, r.ic, Settlement{Key: key, TokenDelta: est - (est + int64(maxOut))})
	if serr != nil {
		return nil, serr
	}
	r.state = state
	class := classify(err)
	row.InputTokens, row.Outcome = int(est), OutcomeUnavailable
	if class == classRate {
		row.Outcome = OutcomeRateLimited
	}
	if class == classDenied {
		row.Outcome, row.Reason = OutcomeDenied, "provider-refused"
	}
	if rerr := r.record(ctx, row); rerr != nil {
		return nil, rerr
	}
	if class == classDenied {
		d := r.stop(ReasonModelUnavailable, DetailProviderRefused)
		return &d, nil
	}
	return nil, nil
}

// modelStep returns the next validated actions. A completed step in the
// ledger is replayed without a provider call and without a new reservation.
func (r *run) modelStep(ctx context.Context, step int) ([]modelAction, *ProposalDecision, error) {
	replayed, stop, done, tally := r.replayModelStep(step)
	if done {
		return replayed, stop, nil
	}
	invalid, transient := tally.invalid, tally.transient
	for try := tally.tries; ; try++ {
		if invalid > 1 {
			d := r.stop(ReasonInvalidOutput, "the provider did not return a valid action")
			return nil, &d, nil
		}
		if transient > r.maxRetries() {
			d := r.stop(ReasonModelUnavailable, DetailProviderUnavailable)
			return nil, &d, nil
		}
		pc := promptContext{r: r.reg, s: r.sess, t: &r.tr, state: r.state, seed: r.seed, now: r.c.now()}
		blocks := pc.user()
		sys, usr := pc.system(), strings.Join(blocks, "")
		est := EstimateTokens(sys) + EstimateTokens(usr)
		remaining := r.state.RemainingTokens() - est
		maxOut := int(min(int64(r.ic.Budget.MaxOutputTokens), remaining))
		if maxOut < MinOutputTokens {
			d := r.stop(ReasonBudget, ExhaustedTokens)
			return nil, &d, nil
		}
		key := fmt.Sprintf("model:%d", r.state.Used.ModelCalls+1)
		d, err := r.reserve(ctx, Reservation{Key: key, ModelCalls: 1, Tokens: est + int64(maxOut)})
		if err != nil {
			return nil, nil, err
		}
		if d != nil {
			return nil, d, nil
		}
		started := r.c.now()
		// The deadline is a duration on the curator clock, so a test clock and
		// the real one bound the call the same way.
		callCtx, cancel := context.WithTimeout(ctx, max(time.Millisecond, r.state.DeadlineAt.Sub(started)))
		resp, err := r.c.Provider.Complete(callCtx, CompletionRequest{System: sys, User: usr, UserBlocks: blocks, MaxTokens: maxOut})
		cancel()
		elapsed := max(r.c.now().Sub(started).Milliseconds(), 0)
		inDigest := DigestOf(sys + usr)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		row := Action{Step: step, Try: try, Kind: KindModel, Name: r.c.Provider.Name(), InputDigest: inDigest, DurationMS: elapsed}
		if err != nil {
			if d, ferr := r.providerFailed(ctx, row, key, est, maxOut, err); ferr != nil || d != nil {
				return nil, d, ferr
			}
			transient++
			if transient > r.maxRetries() {
				continue
			}
			// Wait at least what the provider asked for. A wait that would
			// outlast the wall budget ends the step now as unavailable, which
			// the drain retries later, instead of sleeping into the deadline.
			wait := backoff(transient)
			if ra, ok := errors.AsType[RetryAfter](err); ok {
				wait = max(wait, ra.RetryDelay())
			}
			if wait >= r.state.DeadlineAt.Sub(r.c.now()) {
				d := r.stop(ReasonModelUnavailable, DetailProviderUnavailable)
				return nil, &d, nil
			}
			if serr := r.c.sleep(ctx, wait); serr != nil {
				return nil, nil, serr
			}
			continue
		}
		reserved := est + int64(maxOut)
		actual := int64(resp.InputTokens) + int64(resp.OutputTokens)
		if actual <= 0 {
			actual = est + EstimateTokens(resp.Text)
		}
		overage := actual > reserved
		state, serr := r.c.Ledger.Settle(ctx, r.ic, Settlement{Key: key, TokenDelta: actual - reserved, Overage: overage})
		if serr != nil {
			return nil, nil, serr
		}
		r.state = state
		row.InputTokens, row.OutputTokens, row.OutputDigest = resp.InputTokens, resp.OutputTokens, DigestOf(resp.Text)
		if len(policy.ScanSecrets("model", resp.Text)) > 0 {
			row.Outcome, row.Reason = OutcomeDenied, ReasonUnsafeOutput
			if rerr := r.record(ctx, row); rerr != nil {
				return nil, nil, rerr
			}
			d := r.stop(ReasonUnsafeOutput, "the reply matched a secret pattern")
			return nil, &d, nil
		}
		acts, perr := parseAction(resp.Text)
		if perr != nil {
			row.Outcome, row.Reason = OutcomeInvalid, "malformed-reply"
			if rerr := r.record(ctx, row); rerr != nil {
				return nil, nil, rerr
			}
			invalid++
			r.tr.note(replyProblem(perr) + ". Reply with one JSON object only, in the REPLY FORMAT.")
			continue
		}
		row.Outcome, row.Payload, row.Reason = OutcomeOK, encodeReply(acts), replyReason(acts)
		if overage {
			row.Reason = OutcomeOverage
		}
		if rerr := r.record(ctx, row); rerr != nil {
			return nil, nil, rerr
		}
		return acts, nil, nil
	}
}

// replyReason is the ledger reason of an accepted reply: the action name, or
// the names of a batch, bounded to the column width.
func replyReason(acts []modelAction) string {
	names := make([]string, len(acts))
	for i, a := range acts {
		names[i] = a.Action
	}
	return clip(strings.Join(names, ","), 80)
}

// replyProblem is the note shown after an unreadable reply. It is a fixed
// string, never reply text.
func replyProblem(err error) string {
	if re, ok := errors.AsType[replyError](err); ok {
		return "your previous reply was rejected: " + string(re)
	}
	return "your previous reply was not a single valid JSON object"
}

// backoff is the wait before retry attempt (1-based): 2s, 4s, 8s, then 16s
// and at most 30s. A provider's Retry-After can lengthen it.
func backoff(attempt int) time.Duration {
	d := time.Second << min(max(attempt, 1), 5)
	return min(d, 30*time.Second)
}

// dispatch validates an action against the registry and runs it. A tool the
// registry does not hold is denied and ends the investigation, because a
// model that asks for a shell, a URL or a merge has been steered by something
// other than the task.
func (r *run) dispatch(ctx context.Context, step int, act modelAction) (ProposalDecision, bool, error) {
	tool, ok := r.reg.Lookup(act.Action)
	if !ok {
		if err := r.record(ctx, Action{Step: step, Kind: KindTool, Name: "unregistered", InputDigest: DigestOf(act.Action),
			Outcome: OutcomeDenied, Reason: ReasonForbiddenTool}); err != nil {
			return ProposalDecision{}, false, err
		}
		return r.stop(ReasonForbiddenTool, "requested action is not a registered tool"), true, nil
	}
	c, err := tool.bind(act.Args)
	if err != nil {
		r.strikes++
		r.tr.add(step, act.Action+" (arguments rejected)", toolError("invalid-arguments", argProblem(err), tool.ArgsHelp))
		return ProposalDecision{}, false, r.record(ctx, Action{Step: step, Kind: KindTool, Name: tool.Name,
			InputDigest: DigestOf(string(act.Args)), Outcome: OutcomeInvalid, Reason: "invalid-arguments"})
	}
	res, err := r.reserve(ctx, Reservation{Key: fmt.Sprintf("tool:%d", step), ToolSteps: 1, SourceFetches: boolInt(tool.Fetch)})
	if err != nil {
		return ProposalDecision{}, false, err
	}
	if res != nil {
		r.recordStop(ctx, Action{Step: step, Kind: KindTool, Name: tool.Name, Outcome: OutcomeExhausted, Reason: res.ReasonDetail})
		return *res, true, nil
	}
	// An injected registry may register these names with another argument
	// type: refuse the mismatch instead of panicking inside the activity.
	switch tool.Name {
	case ToolAbstain:
		a, ok := c.args.(abstainArgs)
		if !ok {
			return ProposalDecision{}, false, fmt.Errorf("tool %s: arguments decoded to %T", tool.Name, c.args)
		}
		return r.terminalAbstain(ctx, step, a)
	case ToolProposePatch:
		draft, ok := c.args.(Draft)
		if !ok {
			return ProposalDecision{}, false, fmt.Errorf("tool %s: arguments decoded to %T", tool.Name, c.args)
		}
		return r.terminalPropose(ctx, step, draft)
	}
	if c.run == nil {
		// A terminal tool the loop does not handle has nothing to run.
		return ProposalDecision{}, false, fmt.Errorf("tool %s has no runner", tool.Name)
	}
	return r.runTool(ctx, step, tool, c, act.Args)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// maxToolResultBytes bounds one tool result in the transcript.
const maxToolResultBytes = 24 << 10

func (r *run) runTool(ctx context.Context, step int, tool Tool, c call, raw json.RawMessage) (ProposalDecision, bool, error) {
	row := Action{Step: step, Kind: KindTool, Name: tool.Name, InputDigest: DigestOf(string(raw))}
	res, err := c.run(ctx, r.sess)
	switch {
	case errors.Is(err, ErrDenied):
		row.Outcome, row.Reason = OutcomeDenied, ReasonScope
		if rerr := r.record(ctx, row); rerr != nil {
			return ProposalDecision{}, false, rerr
		}
		return r.stop(ReasonScope, "the request reached outside the attempt scope"), true, nil
	case errors.Is(err, ErrNotFound):
		r.strikes++
		row.Outcome, row.Reason = OutcomeInvalid, "not-found"
		r.tr.add(step, tool.Name, toolError("not-found", notFoundHint(tool.Name), ""))
		return ProposalDecision{}, false, r.record(ctx, row)
	case errors.Is(err, ErrInvalidArgs):
		r.strikes++
		row.Outcome, row.Reason = OutcomeInvalid, "invalid-arguments"
		r.tr.add(step, tool.Name, toolError("invalid-arguments", "a value is outside what this action accepts", tool.ArgsHelp))
		return ProposalDecision{}, false, r.record(ctx, row)
	case err != nil:
		return ProposalDecision{}, false, err
	}
	body, merr := json.Marshal(res.Body)
	if merr != nil {
		return ProposalDecision{}, false, fmt.Errorf("tool %s returned an unencodable result", tool.Name)
	}
	if len(body) > maxToolResultBytes {
		// The same request replays to the same result, so a plain error would
		// fail the activity on every retry. Tell the model, as for any other
		// tool-level error, and count a strike so it cannot loop on it.
		r.strikes++
		row.Outcome, row.Reason = OutcomeInvalid, "result-too-large"
		r.tr.add(step, tool.Name, toolError("result-too-large",
			fmt.Sprintf("the result is %d bytes and the limit is %d; ask for a shorter length or a lower limit", len(body), maxToolResultBytes), ""))
		return ProposalDecision{}, false, r.record(ctx, row)
	}
	if res.Bytes > 0 {
		d, err := r.reserve(ctx, Reservation{Key: fmt.Sprintf("bytes:%d", step), EvidenceBytes: int64(res.Bytes)})
		if err != nil {
			return ProposalDecision{}, false, err
		}
		if d != nil {
			row.Outcome, row.Reason = OutcomeExhausted, d.ReasonDetail
			r.recordStop(ctx, row)
			return *d, true, nil
		}
	}
	row.Outcome, row.OutputDigest, row.EvidenceIDs = OutcomeOK, DigestOf(string(body)), res.EvidenceIDs
	if rerr := r.record(ctx, row); rerr != nil {
		return ProposalDecision{}, false, rerr
	}
	r.tr.add(step, tool.Name+" "+string(raw), string(body))
	return ProposalDecision{}, false, nil
}

var abstainReasons = map[string]string{
	"insufficient-evidence": DecisionInsufficient,
	"conflicting-sources":   DecisionEscalate,
	"no-change-needed":      DecisionNoChange,
	"out-of-scope":          DecisionInsufficient,
	ReasonEnvironment:       DecisionInsufficient,
}

func (r *run) terminalAbstain(ctx context.Context, step int, a abstainArgs) (ProposalDecision, bool, error) {
	decision, ok := abstainReasons[a.Reason]
	if !ok {
		r.strikes++
		r.tr.add(step, ToolAbstain, toolError("unknown-abstain-reason", "use one of: "+strings.Join(slices.Sorted(maps.Keys(abstainReasons)), ", "), ""))
		return ProposalDecision{}, false, r.record(ctx, Action{Step: step, Kind: KindValidate, Name: ToolAbstain, Outcome: OutcomeInvalid, Reason: "unknown-abstain-reason"})
	}
	if a.Reason == ReasonEnvironment {
		return r.environmentAbstain(ctx, step, a)
	}
	if err := r.record(ctx, Action{Step: step, Kind: KindDecide, Name: ToolAbstain, InputDigest: DigestOf(a.Reason), Outcome: OutcomeOK, Reason: a.Reason}); err != nil {
		return ProposalDecision{}, false, err
	}
	d := r.none(decision, ReasonModelAbstained, "The model abstained: "+a.Reason)
	d.ReasonDetail = a.Reason
	d.Method, d.Model = "model", r.c.Provider.Name()
	if decision == DecisionEscalate {
		d.AbstainReason = ReasonConflict
	}
	return d, true, nil
}

// environmentAbstain ends the attempt on the model's report that the
// environment is broken. The problem is a fixed code, so it can be logged and
// shown to an operator without carrying model text.
func (r *run) environmentAbstain(ctx context.Context, step int, a abstainArgs) (ProposalDecision, bool, error) {
	if !slices.Contains(environmentProblems, a.Problem) {
		r.strikes++
		r.tr.add(step, ToolAbstain, toolError("unknown-problem", "use one of: "+strings.Join(environmentProblems, ", "), ""))
		return ProposalDecision{}, false, r.record(ctx, Action{Step: step, Kind: KindValidate, Name: ToolAbstain, Outcome: OutcomeInvalid, Reason: "unknown-problem"})
	}
	if err := r.record(ctx, Action{Step: step, Kind: KindDecide, Name: ToolAbstain, InputDigest: DigestOf(a.Reason + ":" + a.Problem), Outcome: OutcomeOK,
		Reason: ReasonEnvironment + ":" + a.Problem}); err != nil {
		return ProposalDecision{}, false, err
	}
	slog.WarnContext(ctx, "curator reported an environment problem", "attempt", r.ic.AttemptID, "gap", r.ic.GapID, "problem", a.Problem)
	d := r.none(DecisionInsufficient, ReasonEnvironment, "The model reported an environment problem: "+a.Problem)
	d.ReasonDetail = a.Problem
	d.Method, d.Model = "model", r.c.Provider.Name()
	return d, true, nil
}

func (r *run) terminalPropose(ctx context.Context, step int, draft Draft) (ProposalDecision, bool, error) {
	dec, v := BuildDecision(ctx, BuildEnv{Session: r.sess, Paths: r.c.Paths, Limits: r.lim, Model: r.c.Provider.Name(), DataAccess: r.c.DataAccess, Clock: r.c.now}, draft)
	row := Action{Step: step, Kind: KindValidate, Name: ToolProposePatch}
	if v == nil {
		row.Outcome, row.OutputDigest = OutcomeOK, "sha256:"+dec.Digest()
		for _, c := range dec.Claims {
			row.EvidenceIDs = append(row.EvidenceIDs, c.EvidenceIDs...)
		}
		return dec, true, r.record(ctx, row)
	}
	row.Outcome, row.Reason = OutcomeRejected, v.Code
	if err := r.record(ctx, row); err != nil {
		return ProposalDecision{}, false, err
	}
	switch v.Code {
	case CodeSecondaryOnly:
		return r.stop(ReasonSecondaryOnly, v.Code), true, nil
	case CodeConflict:
		return r.stop(ReasonConflict, v.Code), true, nil
	case CodeStaleBase:
		return r.stop(ReasonStaleBase, v.Code), true, nil
	case CodeScopeViolation:
		return r.stop(ReasonScope, v.Code), true, nil
	}
	if v.Fatal() {
		return r.stop(ReasonUnsafeOutput, v.Code), true, nil
	}
	r.strikes++
	r.tr.add(step, ToolProposePatch+" (rejected)", fmt.Sprintf(`{"rejected":%q,"detail":%q}`, v.Code, clip(v.Detail, 200)))
	if r.strikes >= maxStrikes {
		return r.stop(ReasonValidation, v.Code), true, nil
	}
	return ProposalDecision{}, false, nil
}

// toolError renders a tool-level error for the transcript. Every value is a
// fixed string or a number the curator computed, never model or source text,
// so the result cannot echo injected content.
func toolError(code, detail, expected string) string {
	body := map[string]string{"error": code}
	if detail != "" {
		body["detail"] = detail
	}
	if expected != "" {
		body["expected_args"] = expected
	}
	raw, _ := json.Marshal(body)
	return string(raw)
}

// argProblem describes why arguments did not decode. A field name is shown
// only when it is a plain identifier, so model text cannot pass through.
func argProblem(err error) string {
	var typeErr *json.UnmarshalTypeError
	var syntaxErr *json.SyntaxError
	msg := err.Error()
	switch {
	case errors.As(err, &typeErr):
		if safeFieldName(typeErr.Field) {
			return "field " + typeErr.Field + " has the wrong type"
		}
		return "a field has the wrong type"
	case errors.As(err, &syntaxErr):
		return "the arguments are not valid JSON"
	case strings.Contains(msg, "unknown field"):
		if _, rest, ok := strings.Cut(msg, `unknown field "`); ok {
			if name, _, ok := strings.Cut(rest, `"`); ok && safeFieldName(name) {
				return "unknown field " + name
			}
		}
		return "unknown field"
	case strings.Contains(msg, "trailing data"):
		return "the arguments have data after the JSON object"
	}
	return "the arguments do not match this action"
}

func safeFieldName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '.' {
			return false
		}
	}
	return true
}

// notFoundHint says where a valid identifier for the action comes from.
func notFoundHint(tool string) string {
	switch tool {
	case ToolReadKnowledge:
		return "use a uri from search_knowledge or the knowledge excerpts"
	case ToolReadEvidence:
		return "use an id from list_allowed_sources"
	case ToolReadExperience, ToolReadFeedback:
		return "use an id listed under OBSERVATIONS"
	}
	return "nothing matched the request"
}
