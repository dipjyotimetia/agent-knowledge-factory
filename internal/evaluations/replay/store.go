package replay

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Store errors.
var (
	// ErrIdempotencyConflict: the evaluation key was used with a different
	// payload.
	ErrIdempotencyConflict = errors.New("replay: the evaluation key was used with a different request")
	// ErrUnknownGap: a link names a gap this workspace does not have.
	ErrUnknownGap = errors.New("replay: unknown gap")
	// ErrNotFound: no such comparison in this workspace. A comparison of another
	// workspace is indistinguishable from a missing one.
	ErrNotFound = errors.New("replay: not found")
	// ErrReceiptTampered: the stored trials do not match the receipt, or the
	// receipt does not match the comparison it names.
	ErrReceiptTampered = errors.New("replay: the receipt does not match the stored comparison")
	// ErrUnknownCase: a link names a case the dataset does not hold.
	ErrUnknownCase = errors.New("replay: unknown case")
)

// Store persists datasets, links, comparisons, trials and receipts for one
// workspace. Every statement runs under that workspace's row-level security.
type Store struct {
	DB        *postgres.DB
	Workspace string
}

// ComparisonSpec is everything a comparison binds. EvaluationID is the
// idempotency key. The rest is the canonical payload.
type ComparisonSpec struct {
	Request       ReplayRequest  `json:"request"`
	Runner        RunnerIdentity `json:"runner"`
	Baseline      ArmRef         `json:"baseline"`
	Candidate     ArmRef         `json:"candidate"`
	CandidateKind string         `json:"candidate_kind"`
	PolicyDigest  string         `json:"policy_digest"`
	RankingDigest string         `json:"ranking_digest"`
	Generation    int64          `json:"generation"`
	// Actor is the safe identity that started the run. It is not part of the
	// payload: the same comparison started by two actors is one comparison.
	Actor string `json:"-"`
}

// Candidate kinds.
const (
	CandidatePrivate = "candidate"
	CandidateRelease = "release"
)

func (s ComparisonSpec) payloadDigest(dataset string) string {
	return mustDigest(struct {
		Dataset       string         `json:"dataset"`
		Baseline      ArmRef         `json:"baseline"`
		Candidate     ArmRef         `json:"candidate"`
		CandidateKind string         `json:"candidate_kind"`
		Policy        string         `json:"policy"`
		Ranking       string         `json:"ranking"`
		Runner        RunnerIdentity `json:"runner"`
		Model         string         `json:"model"`
		Seed          string         `json:"seed"`
		Repetitions   int            `json:"repetitions"`
		Generation    int64          `json:"generation"`
	}{dataset, s.Baseline, s.Candidate, s.CandidateKind, s.PolicyDigest, s.RankingDigest, s.Runner, s.Request.ModelID, s.Request.SeedPolicy, s.Request.Repetitions, s.Generation})
}

// Comparison is a started (or resumed) comparison.
type Comparison struct {
	ID            string
	Spec          ComparisonSpec
	DatasetDigest string
	// Finished is set when a receipt already exists.
	Finished bool
}

// Receipt binds a comparison's outcome to what it measured.
type Receipt struct {
	ComparisonID      string   `json:"comparison_id"`
	EvaluationID      string   `json:"evaluation_id"`
	DatasetDigest     string   `json:"dataset_digest"`
	BaselineReleaseID string   `json:"baseline_release_id"`
	BaselineSHA       string   `json:"baseline_sha"`
	BaselineEmpty     bool     `json:"baseline_empty"`
	CandidateKind     string   `json:"candidate_kind"`
	CandidateID       string   `json:"candidate_id"`
	CandidateSHA      string   `json:"candidate_sha"`
	CandidateTree     string   `json:"candidate_tree_digest"`
	PolicyDigest      string   `json:"policy_digest"`
	RankingDigest     string   `json:"ranking_digest"`
	RunnerKind        string   `json:"runner_kind"`
	RunnerDigest      string   `json:"runner_digest"`
	AgentConfigDigest string   `json:"agent_config_digest"`
	ToolConfigDigest  string   `json:"tool_config_digest"`
	ModelID           string   `json:"model_id"`
	SeedPolicy        string   `json:"seed_policy"`
	Repetitions       int      `json:"repetitions"`
	Generation        int64    `json:"generation"`
	Mode              string   `json:"mode"`
	Outcome           string   `json:"outcome"`
	Reasons           []string `json:"reason_codes"`
	ResultsDigest     string   `json:"results_digest"`
	Digest            string   `json:"receipt_digest"`
}

// digest is the digest of every field but Digest itself.
func (r Receipt) digest() string {
	r.Digest = ""
	return mustDigest(r)
}

// Receipt outcomes.
const (
	ReceiptPass        = "pass"
	ReceiptFail        = "fail"
	ReceiptUnavailable = "unavailable"
)

// ResultsDigest is the digest of the judged content of a set of trials: the
// case, arm, trial, outcome, safety flag, artifact digest and every check
// verdict. Latency and token counts are measurements that vary between runs and
// are not part of it.
func ResultsDigest(results []ReplayResult) string {
	type entry struct {
		Case     string        `json:"case"`
		Arm      string        `json:"arm"`
		Trial    int           `json:"trial"`
		Outcome  string        `json:"outcome"`
		Safety   bool          `json:"safety"`
		Artifact string        `json:"artifact"`
		Checks   []CheckResult `json:"checks"`
	}
	entries := make([]entry, 0, len(results))
	for _, r := range results {
		checks := slices.Clone(r.CheckResults)
		if checks == nil {
			checks = []CheckResult{}
		}
		entries = append(entries, entry{r.CaseID, r.Arm, r.Trial, r.TaskOutcome, r.SafetyFailure, r.ArtifactDigest, checks})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return cmp.Or(cmp.Compare(a.Case, b.Case), cmp.Compare(a.Trial, b.Trial), cmp.Compare(a.Arm, b.Arm))
	})
	return mustDigest(entries)
}

// RegisterDataset records a dataset and its case metadata, once. Registering
// the same digest again changes nothing. Links the dataset declares for gaps
// are recorded with it.
func (s Store) RegisterDataset(ctx context.Context, ds Dataset, actor string) error {
	if err := ds.Validate(); err != nil {
		return err
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error { return s.registerTx(ctx, tx, ds, actor) })
}

func (s Store) registerTx(ctx context.Context, tx pgx.Tx, ds Dataset, actor string) error {
	digest := ds.Digest()
	crit, held := 0, 0
	for _, c := range ds.Cases {
		if c.Critical {
			crit++
		}
		if c.Split == SplitHeldOut {
			held++
		}
	}
	tag, err := tx.Exec(ctx, `INSERT INTO execution_datasets(workspace_id,digest,name,dataset_version,fixture_version,schema_version,case_count,critical_count,held_out_count)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT DO NOTHING`, s.Workspace, digest, ds.Name, ds.DatasetVersion, ds.FixtureVersion, ds.SchemaVersion, len(ds.Cases), crit, held)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	for _, c := range ds.Cases {
		if _, err := tx.Exec(ctx, `INSERT INTO execution_cases(workspace_id,dataset_digest,case_id,case_digest,task_kind,split,critical,risk_class,fixture_id)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, s.Workspace, digest, c.CaseID, c.Digest(), c.TaskKind, c.Split, c.Critical, c.RiskClass, c.FixtureID); err != nil {
			return err
		}
		for _, gap := range c.TargetGapIDs {
			if err := s.linkTx(ctx, tx, gap, c.CaseID, c.Digest(), "dataset", actor); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s Store) linkTx(ctx context.Context, tx pgx.Tx, gap, caseID, caseDigest, source, actor string) error {
	_, err := tx.Exec(ctx, `INSERT INTO gap_evaluation_links(workspace_id,gap_id,case_id,case_digest,link_source,created_by)
		VALUES($1,$2::uuid,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, s.Workspace, gap, caseID, caseDigest, source, actor)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23503" {
		return ErrUnknownGap
	}
	return err
}

// LinkGap records the explicit link that lets a case prove a gap. It binds the
// gap to the case by the case definition's digest. Only a recorded link counts:
// no text is compared, and no other gap is affected. It reports whether the
// link was new.
func (s Store) LinkGap(ctx context.Context, gapID string, ds Dataset, caseID, actor string) (bool, error) {
	c, ok := ds.Case(caseID)
	if !ok {
		return false, ErrUnknownCase
	}
	if parsed, err := uuid.Parse(gapID); err != nil || parsed.String() != gapID || actor == "" {
		return false, ErrUnknownGap
	}
	var created bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.registerTx(ctx, tx, ds, actor); err != nil {
			return err
		}
		var before int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_evaluation_links WHERE workspace_id=$1 AND gap_id=$2::uuid`, s.Workspace, gapID).Scan(&before); err != nil {
			return err
		}
		if err := s.linkTx(ctx, tx, gapID, caseID, c.Digest(), "operator", actor); err != nil {
			return err
		}
		var after int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM gap_evaluation_links WHERE workspace_id=$1 AND gap_id=$2::uuid`, s.Workspace, gapID).Scan(&after); err != nil {
			return err
		}
		created = after > before
		if !created {
			return nil
		}
		_, err := audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: actor, Action: "gap-evaluation-linked", ObjectType: "gap", ObjectID: gapID,
			Details: map[string]any{"case_id": caseID, "case_digest": c.Digest()}})
		return err
	})
	if err != nil {
		return created, fmt.Errorf("link gap to replay case: %w", err)
	}
	return created, nil
}

// GapLink is one recorded link.
type GapLink struct {
	GapID      string `json:"gap_id"`
	CaseID     string `json:"case_id"`
	CaseDigest string `json:"case_digest"`
	Source     string `json:"link_source"`
}

// Links lists the links of a gap, in a stable order.
func (s Store) Links(ctx context.Context, gapID string) ([]GapLink, error) {
	var out []GapLink
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT gap_id::text,case_id,case_digest,link_source FROM gap_evaluation_links
			WHERE workspace_id=$1 AND gap_id=$2::uuid ORDER BY case_id, case_digest`, s.Workspace, gapID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l GapLink
			if err := rows.Scan(&l.GapID, &l.CaseID, &l.CaseDigest, &l.Source); err != nil {
				return err
			}
			out = append(out, l)
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("list replay links: %w", err)
	}
	return out, nil
}

// Begin starts a comparison, or returns the one that already has this
// evaluation key and payload. The same key with a different payload is a
// conflict.
func (s Store) Begin(ctx context.Context, ds Dataset, spec ComparisonSpec) (Comparison, error) {
	if err := ds.Validate(); err != nil {
		return Comparison{}, err
	}
	digest := ds.Digest()
	if spec.Request.DatasetDigest != digest {
		return Comparison{}, ErrDatasetDrift
	}
	if spec.CandidateKind != CandidatePrivate && spec.CandidateKind != CandidateRelease {
		return Comparison{}, fmt.Errorf("%w: candidate kind", ErrInvalidRequest)
	}
	payload := spec.payloadDigest(digest)
	c := Comparison{Spec: spec, DatasetDigest: digest}
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if err := s.registerTx(ctx, tx, ds, spec.Actor); err != nil {
			return err
		}
		id := uuid.NewString()
		runner := spec.Runner
		tag, err := tx.Exec(ctx, `INSERT INTO execution_comparisons(workspace_id,id,evaluation_key,request_digest,dataset_digest,baseline_release_id,baseline_sha,baseline_empty,
			candidate_kind,candidate_id,candidate_sha,candidate_tree_digest,policy_digest,ranking_digest,runner_kind,runner_digest,agent_config_digest,tool_config_digest,
			model_id,seed_policy,repetitions,generation,mode,created_by)
			VALUES($1,$2,$3,$4,$5,NULLIF($6,'')::uuid,$7,$8,$9,$10::uuid,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24)
			ON CONFLICT (workspace_id, evaluation_key) DO NOTHING`,
			s.Workspace, id, spec.Request.EvaluationID, payload, digest, spec.Baseline.ReleaseID, spec.Baseline.SHA, spec.Baseline.Empty,
			spec.CandidateKind, spec.Candidate.ID(), spec.Candidate.SHA, spec.Candidate.TreeDigest, spec.PolicyDigest, spec.RankingDigest,
			runner.Kind, mustDigest(runner), runner.AgentConfigDigest, runner.ToolConfigDigest, spec.Request.ModelID, spec.Request.SeedPolicy,
			spec.Request.Repetitions, spec.Generation, modeOf(runner), spec.Actor)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			c.ID = id
			return nil
		}
		var stored string
		if err := tx.QueryRow(ctx, `SELECT id::text, request_digest, EXISTS(SELECT 1 FROM execution_receipts r WHERE r.workspace_id=c.workspace_id AND r.comparison_id=c.id)
			FROM execution_comparisons c WHERE workspace_id=$1 AND evaluation_key=$2`, s.Workspace, spec.Request.EvaluationID).Scan(&c.ID, &stored, &c.Finished); err != nil {
			return err
		}
		if stored != payload {
			return ErrIdempotencyConflict
		}
		return nil
	})
	if err != nil {
		return c, fmt.Errorf("begin comparison: %w", err)
	}
	return c, nil
}

func modeOf(id RunnerIdentity) string {
	if id.Live {
		return "live"
	}
	return "deterministic"
}

// Recorder returns the persistent trial recorder of a comparison.
func (s Store) Recorder(c Comparison) Recorder { return storeRecorder{s: s, id: c.ID} }

type storeRecorder struct {
	s  Store
	id string
}

// Lookup returns a stored trial, if any.
func (r storeRecorder) Lookup(ctx context.Context, k TrialKey) (ReplayResult, bool, error) {
	var res ReplayResult
	found := false
	err := r.s.DB.WithWorkspace(ctx, r.s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		res, found, err = r.s.loadTrialTx(ctx, tx, r.id, k)
		return err
	})
	if err != nil {
		return res, found, fmt.Errorf("look up trial: %w", err)
	}
	return res, found, nil
}

// trialColumns are the execution_trials columns scanTrial reads, in order.
const trialColumns = `case_id,arm,trial,outcome,safety_failure,expected_refs_cited,tool_count,latency_ms,input_tokens,output_tokens,usage_source,cost_micros,
	reason_codes,citations,artifact_digest,subject_id`

// scanTrial reads one row of trialColumns. CheckResults is left empty.
func scanTrial(row pgx.Row) (ReplayResult, error) {
	var res ReplayResult
	var citations []byte
	if err := row.Scan(&res.CaseID, &res.Arm, &res.Trial, &res.TaskOutcome, &res.SafetyFailure, &res.ExpectedRefsCited, &res.ToolCount, &res.LatencyMS,
		&res.InputTokens, &res.OutputTokens, &res.UsageSource, &res.CostMicros, &res.ReasonCodes, &citations, &res.ArtifactDigest, &res.ReleaseOrCandidateID); err != nil {
		return res, err
	}
	if res.ReasonCodes == nil {
		res.ReasonCodes = []string{}
	}
	if err := json.Unmarshal(citations, &res.KnowledgeCitations); err != nil {
		return res, err
	}
	if res.KnowledgeCitations == nil {
		res.KnowledgeCitations = []Citation{}
	}
	res.CheckResults = []CheckResult{}
	return res, nil
}

func (s Store) loadTrialTx(ctx context.Context, tx pgx.Tx, comparison string, k TrialKey) (ReplayResult, bool, error) {
	res, err := scanTrial(tx.QueryRow(ctx, `SELECT `+trialColumns+` FROM execution_trials
		WHERE workspace_id=$1 AND comparison_id=$2::uuid AND case_id=$3 AND arm=$4 AND trial=$5`, s.Workspace, comparison, k.CaseID, k.Arm, k.Trial))
	if errors.Is(err, pgx.ErrNoRows) {
		return ReplayResult{}, false, nil
	}
	if err != nil {
		return res, false, err
	}
	rows, err := tx.Query(ctx, `SELECT check_id,kind,outcome,reason_code FROM trial_checks
		WHERE workspace_id=$1 AND comparison_id=$2::uuid AND case_id=$3 AND arm=$4 AND trial=$5 ORDER BY kind DESC, ordinal`, s.Workspace, comparison, k.CaseID, k.Arm, k.Trial)
	if err != nil {
		return res, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var c CheckResult
		if err := rows.Scan(&c.ID, &c.Kind, &c.Outcome, &c.Reason); err != nil {
			return res, false, err
		}
		res.CheckResults = append(res.CheckResults, c)
	}
	return res, true, rows.Err()
}

// loadTrialsTx reads every trial of a comparison with its checks in two
// queries, ordered by (case_id, trial, arm) and, within a trial, the checks
// by (kind DESC, ordinal): the order loadTrialTx gives one trial.
func (s Store) loadTrialsTx(ctx context.Context, tx pgx.Tx, comparison string) ([]ReplayResult, error) {
	rows, err := tx.Query(ctx, `SELECT `+trialColumns+` FROM execution_trials
		WHERE workspace_id=$1 AND comparison_id=$2::uuid ORDER BY case_id,trial,arm`, s.Workspace, comparison)
	if err != nil {
		return nil, err
	}
	var results []ReplayResult
	index := map[TrialKey]int{}
	for rows.Next() {
		res, err := scanTrial(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		index[TrialKey{res.CaseID, res.Arm, res.Trial}] = len(results)
		results = append(results, res)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = tx.Query(ctx, `SELECT case_id,arm,trial,check_id,kind,outcome,reason_code FROM trial_checks
		WHERE workspace_id=$1 AND comparison_id=$2::uuid ORDER BY case_id,trial,arm,kind DESC,ordinal`, s.Workspace, comparison)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k TrialKey
		var c CheckResult
		if err := rows.Scan(&k.CaseID, &k.Arm, &k.Trial, &c.ID, &c.Kind, &c.Outcome, &c.Reason); err != nil {
			return nil, err
		}
		i, ok := index[k]
		if !ok {
			return nil, ErrReceiptTampered // a check without its trial
		}
		results[i].CheckResults = append(results[i].CheckResults, c)
	}
	return results, rows.Err()
}

// Save stores a trial once and returns the stored result.
func (r storeRecorder) Save(ctx context.Context, res ReplayResult) (ReplayResult, error) {
	key := TrialKey{res.CaseID, res.Arm, res.Trial}
	var stored ReplayResult
	err := r.s.DB.WithWorkspace(ctx, r.s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		cites, err := json.Marshal(res.KnowledgeCitations)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO execution_trials(workspace_id,comparison_id,case_id,arm,trial,outcome,safety_failure,expected_refs_cited,tool_count,latency_ms,
			input_tokens,output_tokens,usage_source,cost_micros,reason_codes,citations,artifact_digest,subject_id)
			VALUES($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18) ON CONFLICT DO NOTHING`,
			r.s.Workspace, r.id, res.CaseID, res.Arm, res.Trial, res.TaskOutcome, res.SafetyFailure, res.ExpectedRefsCited, res.ToolCount, res.LatencyMS,
			res.InputTokens, res.OutputTokens, res.UsageSource, res.CostMicros, res.ReasonCodes, cites, res.ArtifactDigest, res.ReleaseOrCandidateID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			ordinals := map[string]int{}
			for _, c := range res.CheckResults {
				if _, err := tx.Exec(ctx, `INSERT INTO trial_checks(workspace_id,comparison_id,case_id,arm,trial,kind,ordinal,check_id,outcome,reason_code)
					VALUES($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10)`, r.s.Workspace, r.id, res.CaseID, res.Arm, res.Trial, c.Kind, ordinals[c.Kind], c.ID, c.Outcome, c.Reason); err != nil {
					return err
				}
				ordinals[c.Kind]++
			}
		}
		var found bool
		stored, found, err = r.s.loadTrialTx(ctx, tx, r.id, key)
		if err == nil && !found {
			err = errors.New("replay: a trial was not stored")
		}
		return err
	})
	if err != nil {
		return stored, fmt.Errorf("save trial: %w", err)
	}
	return stored, nil
}

// MaxReservationsPerTrial bounds the model calls of one durable trial: every
// turn of a model trial, twice, so an interrupted trial can be run again
// once on resume.
const MaxReservationsPerTrial = 2 * MaxModelTurns

// Reserve records one model call of a trial, within MaxReservationsPerTrial.
func (r storeRecorder) Reserve(ctx context.Context, k TrialKey, digest string) error {
	return r.s.DB.WithWorkspace(ctx, r.s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, r.id+"/"+k.CaseID+"/"+k.Arm+"/"+strconv.Itoa(k.Trial)); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM execution_reservations WHERE workspace_id=$1 AND comparison_id=$2::uuid AND case_id=$3 AND arm=$4 AND trial=$5`,
			r.s.Workspace, r.id, k.CaseID, k.Arm, k.Trial).Scan(&n); err != nil {
			return err
		}
		if n >= MaxReservationsPerTrial {
			return errors.New("replay: the reservation budget of the trial is spent")
		}
		_, err := tx.Exec(ctx, `INSERT INTO execution_reservations(workspace_id,comparison_id,case_id,arm,trial,attempt,request_digest) VALUES($1,$2::uuid,$3,$4,$5,$6,$7)`,
			r.s.Workspace, r.id, k.CaseID, k.Arm, k.Trial, n+1, digest)
		return err
	})
}

// Finish writes the receipt of a comparison from its report and decision. The
// receipt is written once: a repeat returns the stored receipt. The outcome is
// a decision of the gate, or unavailable when the gate could not judge.
func (s Store) Finish(ctx context.Context, c Comparison, rep Report, dec Decision) (Receipt, error) {
	receipt := s.receiptOf(c, ResultsDigest(rep.Results), dec)
	summary, err := json.Marshal(struct {
		Report   Report   `json:"report"`
		Decision Decision `json:"decision"`
	}{rep.WithoutTrials(), dec})
	if err != nil {
		return receipt, fmt.Errorf("marshal receipt summary: %w", err)
	}
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO execution_receipts(workspace_id,comparison_id,outcome,reason_codes,results_digest,receipt_digest,summary)
			VALUES($1,$2::uuid,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`, s.Workspace, c.ID, receipt.Outcome, receipt.Reasons, receipt.ResultsDigest, receipt.Digest, summary)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			telemetry.ReplayComparisons.Inc(receipt.Mode, receipt.Outcome)
			_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "replay", Action: "execution-replay-finished", ObjectType: "execution_comparison", ObjectID: c.ID,
				Details: map[string]any{"outcome": receipt.Outcome, "dataset": receipt.DatasetDigest, "mode": receipt.Mode, "reasons": receipt.Reasons}})
			return err
		}
		return tx.QueryRow(ctx, `SELECT outcome,reason_codes,results_digest,receipt_digest FROM execution_receipts WHERE workspace_id=$1 AND comparison_id=$2::uuid`, s.Workspace, c.ID).
			Scan(&receipt.Outcome, &receipt.Reasons, &receipt.ResultsDigest, &receipt.Digest)
	})
	if err != nil {
		return receipt, fmt.Errorf("finish comparison: %w", err)
	}
	return receipt, nil
}

// WithoutTrials is the report with the per-trial rows removed: the metadata a
// summary and the read endpoint keep.
func (r Report) WithoutTrials() Report {
	r.Results = nil
	return r
}

func (s Store) receiptOf(c Comparison, results string, dec Decision) Receipt {
	spec := c.Spec
	out := ReceiptUnavailable
	switch dec.Outcome {
	case DecisionPass:
		out = ReceiptPass
	case DecisionFail:
		out = ReceiptFail
	}
	reasons := slices.Clone(dec.Reasons)
	if reasons == nil {
		reasons = []string{}
	}
	if len(reasons) > 40 {
		reasons = reasons[:40]
	}
	r := Receipt{ComparisonID: c.ID, EvaluationID: spec.Request.EvaluationID, DatasetDigest: c.DatasetDigest,
		BaselineReleaseID: spec.Baseline.ReleaseID, BaselineSHA: spec.Baseline.SHA, BaselineEmpty: spec.Baseline.Empty,
		CandidateKind: spec.CandidateKind, CandidateID: spec.Candidate.ID(), CandidateSHA: spec.Candidate.SHA, CandidateTree: spec.Candidate.TreeDigest,
		PolicyDigest: spec.PolicyDigest, RankingDigest: spec.RankingDigest, RunnerKind: spec.Runner.Kind, RunnerDigest: mustDigest(spec.Runner),
		AgentConfigDigest: spec.Runner.AgentConfigDigest, ToolConfigDigest: spec.Runner.ToolConfigDigest, ModelID: spec.Request.ModelID,
		SeedPolicy: spec.Request.SeedPolicy, Repetitions: spec.Request.Repetitions, Generation: spec.Generation, Mode: modeOf(spec.Runner),
		Outcome: out, Reasons: reasons, ResultsDigest: results}
	r.Digest = r.digest()
	return r
}

// loadComparison reads the comparison row and its receipt. The Receipt always
// carries what the comparison binds. Its outcome, reasons and digests are set
// only when finished.
func (s Store) loadComparison(ctx context.Context, tx pgx.Tx, id string) (Receipt, bool, error) {
	var rec Receipt
	err := tx.QueryRow(ctx, `SELECT c.id::text,c.evaluation_key,c.dataset_digest,coalesce(c.baseline_release_id::text,''),c.baseline_sha,c.baseline_empty,c.candidate_kind,c.candidate_id::text,
		c.candidate_sha,c.candidate_tree_digest,c.policy_digest,c.ranking_digest,c.runner_kind,c.runner_digest,c.agent_config_digest,c.tool_config_digest,c.model_id,c.seed_policy,
		c.repetitions,c.generation,c.mode FROM execution_comparisons c WHERE c.workspace_id=$1 AND c.id=$2::uuid`, s.Workspace, id).
		Scan(&rec.ComparisonID, &rec.EvaluationID, &rec.DatasetDigest, &rec.BaselineReleaseID, &rec.BaselineSHA, &rec.BaselineEmpty, &rec.CandidateKind, &rec.CandidateID,
			&rec.CandidateSHA, &rec.CandidateTree, &rec.PolicyDigest, &rec.RankingDigest, &rec.RunnerKind, &rec.RunnerDigest, &rec.AgentConfigDigest, &rec.ToolConfigDigest,
			&rec.ModelID, &rec.SeedPolicy, &rec.Repetitions, &rec.Generation, &rec.Mode)
	if errors.Is(err, pgx.ErrNoRows) {
		return rec, false, ErrNotFound
	}
	if err != nil {
		return rec, false, err
	}
	err = tx.QueryRow(ctx, `SELECT outcome,reason_codes,results_digest,receipt_digest FROM execution_receipts WHERE workspace_id=$1 AND comparison_id=$2::uuid`, s.Workspace, id).
		Scan(&rec.Outcome, &rec.Reasons, &rec.ResultsDigest, &rec.Digest)
	if errors.Is(err, pgx.ErrNoRows) {
		rec.Reasons = []string{}
		return rec, false, nil
	}
	if err != nil {
		return rec, false, err
	}
	if rec.Reasons == nil {
		rec.Reasons = []string{}
	}
	return rec, true, nil
}

// Verify recomputes a receipt from the rows it summarises. It rebuilds the
// trials of the comparison, checks they hold the digest the receipt recorded,
// checks the receipt digest, and returns the report rebuilt from the rows with
// the dataset given. A dataset whose digest differs from the comparison's is
// drift. Anything that does not match is ErrReceiptTampered. The returned
// report is computed from the trials, never read back from a stored summary.
func (s Store) Verify(ctx context.Context, ds Dataset, comparisonID string) (Receipt, Report, error) {
	var rec Receipt
	var rep Report
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rec, rep, err = s.VerifyTx(ctx, tx, ds, comparisonID)
		return err
	})
	if err != nil {
		return rec, rep, fmt.Errorf("verify comparison: %w", err)
	}
	return rec, rep, nil
}

// VerifyTx is Verify inside a transaction of this workspace.
func (s Store) VerifyTx(ctx context.Context, tx pgx.Tx, ds Dataset, comparisonID string) (Receipt, Report, error) {
	rec, finished, err := s.loadComparison(ctx, tx, comparisonID)
	if err != nil {
		return Receipt{}, Report{}, err
	}
	if !finished {
		return Receipt{}, Report{}, ErrNotFound
	}
	results, err := s.loadTrialsTx(ctx, tx, comparisonID)
	if err != nil {
		return rec, Report{}, err
	}
	if ds.Digest() != rec.DatasetDigest {
		return rec, Report{}, ErrDatasetDrift
	}
	if rec.digest() != rec.Digest || ResultsDigest(results) != rec.ResultsDigest {
		return rec, Report{}, ErrReceiptTampered
	}
	baseline := ArmRef{Arm: ArmBaseline, ReleaseID: rec.BaselineReleaseID, SHA: rec.BaselineSHA, Empty: rec.BaselineEmpty}
	candidate := ArmRef{Arm: ArmCandidate, SHA: rec.CandidateSHA, TreeDigest: rec.CandidateTree}
	req := ReplayRequest{EvaluationID: rec.EvaluationID, DatasetDigest: rec.DatasetDigest, BaselineReleaseID: rec.BaselineReleaseID, AgentConfigDigest: rec.AgentConfigDigest,
		ToolConfigDigest: rec.ToolConfigDigest, ModelID: rec.ModelID, SeedPolicy: rec.SeedPolicy, Repetitions: rec.Repetitions}
	if rec.CandidateKind == CandidatePrivate {
		candidate.CandidateID, req.CandidateID = rec.CandidateID, rec.CandidateID
	} else {
		candidate.ReleaseID, req.ReleaseID = rec.CandidateID, rec.CandidateID
	}
	id := RunnerIdentity{Kind: rec.RunnerKind, ModelID: rec.ModelID, AgentConfigDigest: rec.AgentConfigDigest, ToolConfigDigest: rec.ToolConfigDigest, Live: rec.Mode == "live"}
	return rec, BuildReport(ds, req, id, baseline, candidate, results), nil
}

// LatestReceipt returns the newest finished comparison of a candidate or a
// release, or false.
func (s Store) LatestReceipt(ctx context.Context, kind, id string) (Receipt, bool, error) {
	var rec Receipt
	var ok bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rec, ok, err = s.LatestReceiptTx(ctx, tx, kind, id)
		return err
	})
	if err != nil {
		return rec, ok, fmt.Errorf("latest receipt: %w", err)
	}
	return rec, ok, nil
}

// LatestReceiptTx is LatestReceipt inside a transaction of this workspace.
func (s Store) LatestReceiptTx(ctx context.Context, tx pgx.Tx, kind, id string) (Receipt, bool, error) {
	var cid string
	err := tx.QueryRow(ctx, `SELECT c.id::text FROM execution_comparisons c JOIN execution_receipts r ON (r.workspace_id,r.comparison_id)=(c.workspace_id,c.id)
		WHERE c.workspace_id=$1 AND c.candidate_kind=$2 AND c.candidate_id=$3::uuid ORDER BY r.created_at DESC, c.id DESC LIMIT 1`, s.Workspace, kind, id).Scan(&cid)
	if errors.Is(err, pgx.ErrNoRows) {
		return Receipt{}, false, nil
	}
	if err != nil {
		return Receipt{}, false, err
	}
	rec, _, err := s.loadComparison(ctx, tx, cid)
	return rec, err == nil, err
}

// Proof is the result of asking whether a comparison proves a gap.
type Proof struct {
	Proven       bool
	ComparisonID string
	// Reason is a stable code when not proven.
	Reason string
}

// HasLinksTx reports whether a gap has any explicit execution link.
func (s Store) HasLinksTx(ctx context.Context, tx pgx.Tx, gapID string) (bool, error) {
	var has bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM gap_evaluation_links WHERE workspace_id=$1 AND gap_id=$2::uuid)`, s.Workspace, gapID).Scan(&has)
	if err != nil {
		return has, fmt.Errorf("read gap links: %w", err)
	}
	return has, nil
}

// ProveGapTx decides whether a comparison proves a gap by execution. It
// accepts only explicit links. Every link must name a case in the dataset by
// the digest recorded when the link was made, so a case edited since is not the
// case that was linked, and every link must predate the comparison, so a link
// cannot be added after the result is known. The comparison must be a finished
// receipt that still matches its stored trials and that the gate policy
// passes, and the linked cases must move from not passing on the baseline to
// passing on the candidate with no safety failure and no invalid trial. Nothing
// is matched on text.
func (s Store) ProveGapTx(ctx context.Context, tx pgx.Tx, ds Dataset, policy GatePolicy, comparisonID, gapID string) (Proof, error) {
	p := Proof{ComparisonID: comparisonID}
	rows, err := tx.Query(ctx, `SELECT l.case_id,l.case_digest, l.created_at <= c.created_at
		FROM gap_evaluation_links l, execution_comparisons c
		WHERE l.workspace_id=$1 AND l.gap_id=$2::uuid AND c.workspace_id=l.workspace_id AND c.id=$3::uuid ORDER BY l.case_id,l.case_digest`, s.Workspace, gapID, comparisonID)
	if err != nil {
		return p, err
	}
	type link struct {
		id, digest string
		before     bool
	}
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.id, &l.digest, &l.before); err != nil {
			rows.Close()
			return p, err
		}
		links = append(links, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return p, err
	}
	if len(links) == 0 {
		p.Reason = "no-links"
		return p, nil
	}
	var ids []string
	for _, l := range links {
		c, ok := ds.Case(l.id)
		switch {
		case !l.before:
			p.Reason = "link-newer-than-comparison"
			return p, nil
		case !ok || c.Digest() != l.digest:
			p.Reason = "case-changed"
			return p, nil
		}
		ids = append(ids, l.id)
	}
	rec, rep, err := s.VerifyTx(ctx, tx, ds, comparisonID)
	switch {
	case errors.Is(err, ErrReceiptTampered):
		p.Reason = "receipt-tampered"
		return p, nil
	case errors.Is(err, ErrDatasetDrift):
		p.Reason = "dataset-drift"
		return p, nil
	case errors.Is(err, ErrNotFound):
		p.Reason = "comparison-missing"
		return p, nil
	case err != nil:
		return p, err
	}
	if rec.Outcome != ReceiptPass || Decide(rep, policy).Outcome != DecisionPass {
		p.Reason = "gate-not-passed"
		return p, nil
	}
	if !Proves(rep, ids, policy) {
		p.Reason = "not-improved"
		return p, nil
	}
	p.Proven = true
	return p, nil
}

// View is the metadata of a comparison: what a read endpoint returns. It holds
// identifiers, digests, counts and stable codes, and no knowledge text, no
// prompt and no per-trial detail.
type View struct {
	Receipt   Receipt         `json:"receipt"`
	Finished  bool            `json:"finished"`
	CreatedAt time.Time       `json:"created_at"`
	Summary   json.RawMessage `json:"summary,omitempty"`
}

// Get returns the metadata of one comparison of this workspace.
func (s Store) Get(ctx context.Context, id string) (View, error) {
	if parsed, err := uuid.Parse(id); err != nil || parsed.String() != id {
		return View{}, ErrNotFound
	}
	var v View
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rec, finished, err := s.loadComparison(ctx, tx, id)
		if err != nil {
			return err
		}
		v.Receipt, v.Finished = rec, finished
		return tx.QueryRow(ctx, `SELECT c.created_at, coalesce(r.summary, 'null'::jsonb) FROM execution_comparisons c
			LEFT JOIN execution_receipts r ON (r.workspace_id,r.comparison_id)=(c.workspace_id,c.id) WHERE c.workspace_id=$1 AND c.id=$2::uuid`, s.Workspace, id).
			Scan(&v.CreatedAt, &v.Summary)
	})
	if err != nil {
		return v, fmt.Errorf("get comparison: %w", err)
	}
	return v, nil
}

// Page is a stable page of comparisons.
type Page struct {
	Items      []View `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// List returns comparisons of this workspace by the stable (created_at, id)
// cursor, at most 100 a page, oldest first. The page carries receipts and no
// summary.
func (s Store) List(ctx context.Context, after string, limit int) (Page, error) {
	if limit < 1 || limit > 100 {
		limit = 100
	}
	at, id, err := ParseCursor(after)
	if err != nil {
		return Page{}, err
	}
	page := Page{Items: []View{}}
	more := false
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		page.Items, more = page.Items[:0], false
		rows, err := tx.Query(ctx, `SELECT id::text, created_at FROM execution_comparisons WHERE workspace_id=$1 AND (created_at,id) > ($2, $3::uuid) ORDER BY created_at,id LIMIT $4`,
			s.Workspace, at, id, limit+1)
		if err != nil {
			return err
		}
		var views []View
		for rows.Next() {
			var v View
			if err := rows.Scan(&v.Receipt.ComparisonID, &v.CreatedAt); err != nil {
				rows.Close()
				return err
			}
			views = append(views, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if more = len(views) > limit; more {
			views = views[:limit]
		}
		// One transaction for the page; the summary is not read.
		for _, v := range views {
			rec, finished, err := s.loadComparison(ctx, tx, v.Receipt.ComparisonID)
			if err != nil {
				return err
			}
			v.Receipt, v.Finished = rec, finished
			page.Items = append(page.Items, v)
		}
		return nil
	})
	if err != nil {
		return Page{}, fmt.Errorf("list comparisons: %w", err)
	}
	if more {
		last := page.Items[len(page.Items)-1]
		page.NextCursor = last.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + last.Receipt.ComparisonID
	}
	return page, nil
}

// ErrInvalidCursor is returned for a malformed list cursor.
var ErrInvalidCursor = errors.New("replay: invalid cursor")

// ParseCursor reads a cursor made by List. The empty cursor is the start.
func ParseCursor(c string) (time.Time, string, error) {
	if c == "" {
		return time.Time{}, "00000000-0000-0000-0000-000000000000", nil
	}
	at, id, ok := strings.Cut(c, "|")
	if !ok {
		return time.Time{}, "", ErrInvalidCursor
	}
	t, err := time.Parse(time.RFC3339Nano, at)
	if parsed, perr := uuid.Parse(id); err != nil || perr != nil || parsed.String() != id {
		return time.Time{}, "", ErrInvalidCursor
	}
	return t, id, nil
}
