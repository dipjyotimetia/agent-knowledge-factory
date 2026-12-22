package publication

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/cliutil"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/importer"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/lifecycle"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/skills"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/metrics/telemetry"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/policy"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

var shaPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)

// EvidenceSet is the evidence a release candidate cites.
type EvidenceSet []curator.Evidence

// EvidenceQuery names the source versions one gate decision needs.
type EvidenceQuery struct {
	// Resources are cited resources, as pages name them. One without a
	// version asks for the current version.
	Resources []string
	// Versions are exact versions, as proposals recorded them.
	Versions []curator.Source
}

// newEvidenceQuery sorts and deduplicates resources.
func newEvidenceQuery(resources []string, versions []curator.Source) EvidenceQuery {
	resources = slices.Clone(resources)
	slices.Sort(resources)
	return EvidenceQuery{Resources: slices.Compact(resources), Versions: versions}
}

// Digest returns the lowercase hex SHA-256 of data.
func Digest(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func candidateKey(id string) string { return "candidate:" + id }

// wrapOp adds the operation name to a non-nil error and keeps nil as nil.
// Sentinels such as ErrStale stay matchable with errors.Is.
func wrapOp(op string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", op, err)
}

// dropCandidate removes a staged private index. Cleanup is best effort:
// retention removes anything left behind, so a failure is logged, not returned.
func (s *Service) dropCandidate(ctx context.Context, candidateID string) {
	ctx = context.WithoutCancel(ctx)
	if err := s.Index.DropCandidate(ctx, s.Workspace, candidateID); err != nil {
		slog.WarnContext(ctx, "publication: drop staged candidate failed", "workspace", s.Workspace, "candidate", candidateID, "error", err)
	}
}

func (s *Service) head(ctx context.Context) (string, error) {
	identity, head, err := s.Forge.Resolve(ctx)
	if err != nil {
		return "", err
	}
	if identity != s.Identity || head == "" {
		return "", ErrIdentity
	}
	return head, nil
}

// suiteProblem names why a case file was refused without quoting its bytes:
// a missing file, a decode error, or the evaluations validation message.
func suiteProblem(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "file not found"
	case strings.HasPrefix(err.Error(), "decode cases"):
		return "not a JSON array of cases"
	default:
		return err.Error()
	}
}

func (s *Service) dataset() (string, []evaluations.Case, error) {
	cases, err := evaluations.Load(s.CasesPath)
	if err != nil {
		return "", nil, fmt.Errorf("%w: evaluation suite %s (curation.cases) is missing or invalid: %s", ErrRejected, s.CasesPath, suiteProblem(err))
	}
	ids := map[string]bool{}
	critical := false
	for _, c := range cases {
		if c.ID == "" || ids[c.ID] || (c.Kind == "documentation-gap" && (c.RetrievalQuery == "" || c.Answer == "")) {
			return "", nil, fmt.Errorf("%w: malformed evaluation case in %s", ErrRejected, s.CasesPath)
		}
		ids[c.ID] = true
		critical = critical || (c.Kind == "documentation-gap" && c.Critical)
	}
	if !critical {
		return "", nil, fmt.Errorf("%w: %s needs at least one critical documentation-gap case", ErrRejected, s.CasesPath)
	}
	raw, err := json.Marshal(cases)
	if err != nil {
		return "", nil, err
	}
	if s.NonCriticalRegressionBudget > 0 {
		// A budget changes what passes, so it is part of what a receipt was
		// evaluated against. The default (0) leaves the digest unchanged.
		raw = fmt.Appendf(raw, "non-critical-regression-budget:%d", s.NonCriticalRegressionBudget)
	}
	if s.RetrievalCasesPath != "" {
		// The benchmark is part of what a receipt was evaluated against.
		extra, err := os.ReadFile(s.RetrievalCasesPath) // #nosec G304 -- operator configuration, not request input
		if err != nil {
			return "", nil, fmt.Errorf("%w: retrieval benchmark %s (curation.retrieval_cases) is missing", ErrRejected, s.RetrievalCasesPath)
		}
		raw = append(raw, extra...)
	}
	if s.Execution.Enabled {
		// The execution dataset is part of what a receipt was evaluated against.
		execDS, err := s.executionDataset()
		if err != nil {
			return "", nil, err
		}
		raw = append(raw, "execution-dataset:"+execDS.Digest()...)
	}
	return Digest(raw), cases, nil
}

func (s *Service) benchmark() (*evaluations.Benchmark, error) {
	if s.RetrievalCasesPath == "" {
		return nil, nil
	}
	b, err := evaluations.LoadBenchmark(s.RetrievalCasesPath)
	if err != nil {
		return nil, fmt.Errorf("%w: retrieval benchmark invalid", ErrRejected)
	}
	return &b, nil
}

// engine is the ranking both sides of an evaluation use.
func (s *Service) engine() retrieval.Engine {
	e := s.Retrieval
	if e.Config.Mode == "" {
		e.Config = retrieval.DefaultConfig()
	}
	return e
}

// evaluator identifies the retrieval evaluation a receipt was produced by. It
// is bound by the digest of the whole ranking configuration, whether the
// benchmark is configured, and, for a vector ranking, the embedding space.
func (s *Service) evaluator() string {
	cfg := s.engine().Config
	// A vector ranking also depends on the embedding space, which the
	// configuration does not name.
	embedder := ""
	if cfg.Mode == retrieval.ModeVector || cfg.Mode == retrieval.ModeHybridRRF {
		embedder = "/embedder=none"
		if e := s.engine().Embedder; e != nil {
			spec := e.Spec()
			embedder = fmt.Sprintf("/embedder=%s:%s:%d", spec.Model, spec.Version, spec.Dim)
		}
	}
	base := Digest(fmt.Appendf(nil, "retrieval-v4/top-3/%s/bench=%t%s", cfg.Digest(), s.RetrievalCasesPath != "", embedder))
	if !s.Execution.Enabled {
		return base
	}
	// The replay gate joins the identifier only while it is on, so enabling it
	// invalidates earlier receipts and leaving it off keeps them valid (execution replay).
	identity, err := s.executionIdentity()
	if err != nil {
		identity = "invalid"
	}
	return Digest(fmt.Appendf(nil, "%s/%s", base, identity))
}

// EvaluateCandidate scores the exact proposed tree without exposing it to search clients.
func (s *Service) EvaluateCandidate(ctx context.Context, proposal, baseSHA string, files map[string]string) (Receipt, error) {
	base, err := s.Baseline(ctx)
	if err != nil {
		return Receipt{}, err
	}
	if base.ReleaseID == "" || base.SHA != baseSHA {
		return Receipt{}, ErrStale
	}
	return s.evaluate(ctx, operation{}, proposal, base, "", files)
}

// ProposalBase returns the immutable, currently installed release for a new PR.
func (s *Service) ProposalBase(ctx context.Context) (Baseline, map[string]string, error) {
	base, err := s.Baseline(ctx)
	if err != nil {
		return base, nil, err
	}
	if base.ReleaseID == "" || base.Held {
		return base, nil, ErrHeld
	}
	files, err := s.Forge.Tree(ctx, base.SHA)
	return base, files, err
}

func (s *Service) evaluate(ctx context.Context, op operation, proposal string, base Baseline, sha string, files map[string]string) (Receipt, error) {
	receipt := Receipt{CandidateID: uuid.NewString(), Baseline: base, SHA: sha, PolicyDigest: s.PolicyDigest, EvaluatorDigest: s.evaluator()}
	reject := func(reason string) (Receipt, error) {
		receipt.Outcome, receipt.Reason = "rejected", reason
		if err := s.saveReceipt(ctx, op, proposal, receipt); err != nil {
			return receipt, err
		}
		return receipt, fmt.Errorf("%w: %s", ErrRejected, reason)
	}
	dataset, cases, err := s.dataset()
	if err != nil {
		// The reason stays the stable code; the error also says which file
		// and what is wrong with it, for the operator who reads it.
		if _, rerr := reject("evaluation-suite"); rerr != nil && !errors.Is(rerr, ErrRejected) {
			return receipt, rerr
		}
		return receipt, fmt.Errorf("%w: evaluation-suite: %s", ErrRejected, strings.TrimPrefix(err.Error(), ErrRejected.Error()+": "))
	}
	receipt.DatasetDigest = dataset
	if s.PolicyDigest == "" || s.Sources == nil {
		return reject("policy-unavailable")
	}
	receipt.TreeDigest = publish.TreeDigest(files)
	// raw is the Git tree. files becomes the tree that would be served, and
	// every gate below reads only that.
	raw := files
	var proposed mapping
	if proposal != "" {
		if proposed, err = s.getMapping(ctx, proposal); err != nil {
			return receipt, err
		}
	}
	releasing := (op.id != "" || op.full) && op.trigger != "pr-head" && sha != ""
	var before map[string]string
	if base.ReleaseID != "" && base.SHA != "" {
		var carried []Withheld
		if before, carried, err = s.servedTree(ctx, base); err != nil {
			return receipt, err
		}
		switch {
		case op.trigger == "rollback":
			// The baseline is the target itself, with what it left out.
			files, receipt.Withheld = before, carried
		case releasing:
			plan, err := s.planRelease(ctx, base, sha, raw)
			if err != nil {
				return receipt, err
			}
			files, receipt.Withheld = plan.served, plan.withheld
		default:
			var ok bool
			if files, ok, err = s.carryWithheld(ctx, raw, proposed.base, carried); err != nil {
				return receipt, err
			}
			if !ok {
				return reject("withheld-path")
			}
			receipt.Withheld = carried
		}
	} else if releasing {
		// Without a release there is no approved text to fall back to, so an
		// unproven change stops the candidate.
		unproven, err := s.unprovenWithoutBaseline(ctx, sha, raw)
		if err != nil {
			return receipt, err
		}
		if unproven {
			return reject("claim-evidence")
		}
	}
	receipt.ServedDigest = publish.TreeDigest(files)
	// A quarantine is an operator's denial of the commit, so it reads the Git
	// tree: content that is only withheld still has to leave Git first. It
	// reads the served tree too, because the text served in place of a
	// withheld file comes from an older commit.
	reason, err := s.quarantineGate(ctx, op, sha, raw, files)
	if err != nil {
		return receipt, err
	}
	if reason == "" && op.clearing != "" {
		reason, err = s.withheldFromClearing(ctx, op.clearing, receipt.Withheld)
		if err != nil {
			return receipt, err
		}
	}
	if reason != "" {
		return reject(reason)
	}
	root, err := materialize(files)
	if errors.Is(err, publish.ErrUnsafeTree) {
		return reject("unsafe-tree")
	}
	if err != nil {
		return receipt, err
	}
	defer os.RemoveAll(root)
	bundle, err := okf.Load(root, okf.Options{})
	if err != nil || !bundle.Conformant() {
		return reject("invalid-bundle")
	}
	loaded, err := skills.LoadTree(root)
	if err != nil {
		return reject("invalid-bundle")
	}
	// index.md is outside the merge-evidence check, so the prefix is pinned
	// here: a new prefix gives every item a new URI.
	if before != nil && !s.AllowURIPrefixChange && curator.URIPrefix(before) != curator.URIPrefix(files) {
		return reject("uri-prefix-changed")
	}
	// Every item that cites a source, concept or skill, is gated on it: a
	// mined skill quotes its source as a concept does.
	cited := make([][]string, 0, len(bundle.Concepts)+len(loaded))
	for _, doc := range bundle.Concepts {
		// An ignored entry (no resource) is kept: it is never allowed, so
		// it rejects the candidate as source-access, as it always has.
		list := make([]string, 0, len(doc.Sources))
		for _, source := range doc.Sources {
			list = append(list, source.Resource)
		}
		cited = append(cited, list)
	}
	conceptCount := len(cited)
	for _, sk := range loaded {
		cited = append(cited, skills.SourceResources(sk))
	}
	evidence, err := s.Sources(ctx, newEvidenceQuery(slices.Concat(cited...), proposed.proposal.SourceRevisions))
	if err != nil {
		return receipt, err
	}
	reason, err = s.checkContracts(ctx, bundle)
	if err != nil {
		return receipt, err
	}
	if reason != "" {
		return reject(reason)
	}
	if s.EnforceSources {
		var resources []string
		for _, list := range cited {
			for _, resource := range list {
				if resource != "" {
					resources = append(resources, resource)
				}
			}
		}
		reason, err := sources.Store{DB: s.DB, Workspace: s.Workspace}.Gate(ctx, resources)
		if err != nil {
			return receipt, err
		}
		if reason != "" {
			return reject(reason)
		}
	}
	cites := citableFrom(evidence)
	hasAuthority := false
	for _, approved := range cites.authoritative {
		hasAuthority = hasAuthority || approved
	}
	if base.ReleaseID == "" && !hasAuthority {
		return reject("claim-evidence")
	}
	for i, list := range cited {
		grounded := false
		for _, resource := range list {
			if !cites.allowed[resource] {
				return reject("source-access")
			}
			grounded = grounded || cites.authoritative[resource]
		}
		// At bootstrap every concept must be grounded. A skill that cites
		// sources must cite an authoritative one; a skill that cites none is
		// procedure text with no source to ground it, as before.
		// An ADR 0021 import draft is not served, so it needs no grounding
		// until a reviewed change promotes it to stable.
		isSkill := i >= conceptCount
		exempt := (isSkill && len(list) == 0) || (!isSkill && importDraft(bundle.Concepts[i]))
		if base.ReleaseID == "" && !grounded && !exempt {
			return reject("claim-evidence")
		}
	}
	if reason := s.checkLifecycle(bundle, loaded, before, cites.authoritative); reason != "" {
		return reject(reason)
	}
	if proposal != "" {
		original, err := s.Forge.Tree(ctx, proposed.base)
		if err != nil {
			return receipt, err
		}
		if !grounded(proposed, original, raw, evidence) {
			return reject("claim-evidence")
		}
	}
	if op.id != "" && op.trigger != "pr-head" {
		previous, err := s.priorReceipt(ctx, op, receipt)
		if err != nil {
			return receipt, err
		}
		if previous != "" {
			receipt.CandidateID = previous
			receipt.Outcome, receipt.Reason = "passed", "validated"
			return receipt, nil
		}
	}
	if err := s.registerCandidate(ctx, op, receipt); err != nil {
		return receipt, err
	}
	candidate, err := s.Index.StageCandidate(postgres.WithStatementTimeout(ctx, 0), s.Workspace, receipt.CandidateID, op.id, root)
	if err != nil {
		if errors.Is(err, index.ErrInvalidBundle) {
			return reject("invalid-index")
		}
		return receipt, err
	}
	// The staged bytes are retained only for a passing release candidate.
	keep := false
	defer func() {
		if !keep {
			s.dropCandidate(ctx, receipt.CandidateID)
		}
	}()
	if base.ReleaseID != "" && base.SHA != "" {
		receipt.Before, err = s.score(ctx, s.Index.BaselineForEvaluation(s.Workspace, base.ReleaseID, base.SHA), cases)
		if err != nil {
			return receipt, err
		}
	}
	receipt.After, err = s.score(ctx, candidate, cases)
	if err != nil {
		return receipt, err
	}
	if err := s.recordPublishEval(ctx, proposal, sha, receipt.After); err != nil {
		return receipt, err
	}
	if bench, err := s.benchmark(); err != nil {
		return reject("evaluation-suite")
	} else if bench != nil {
		var baseReader *index.EvaluationReader
		if base.ReleaseID != "" && base.SHA != "" {
			r := s.Index.BaselineForEvaluation(s.Workspace, base.ReleaseID, base.SHA)
			baseReader = &r
		}
		reason, err := s.benchmarkGate(ctx, *bench, baseReader, candidate)
		if err != nil {
			return receipt, err
		}
		if reason != "" {
			return reject(reason)
		}
	}
	if ((base.ReleaseID == "" || sha == base.SHA) && receipt.After.CriticalFailures > 0) || evaluations.Regressed(receipt.Before, receipt.After, s.NonCriticalRegressionBudget) {
		return reject("critical-retrieval")
	}
	// The execution replay is a separate phase after retrieval: the same
	// dataset, runner and ranking read the baseline and this candidate, and a
	// regression, a forbidden action or a trial that could not be judged
	// rejects the candidate before it can be promoted.
	if s.Execution.Enabled {
		reason, err := s.executionGate(ctx, receipt, base, candidate)
		if err != nil {
			return receipt, err
		}
		if reason != "" {
			return reject(reason)
		}
	}
	receipt.Outcome, receipt.Reason = "passed", "validated"
	if err := s.saveReceipt(ctx, op, proposal, receipt); err != nil {
		return receipt, err
	}
	keep = op.retain || (op.id != "" && op.trigger != "pr-head")
	return receipt, nil
}

// importDraft reports whether a concept is an ADR 0021 bulk-import draft:
// status draft with the importer's provenance block. A draft is never served,
// so the release gate does not require it to be grounded. Promoting it to
// stable is a change like any other and must be grounded then.
func importDraft(c okf.Concept) bool {
	if c.Status != importer.Status || c.StatusUnknown {
		return false
	}
	_, ok := c.Extensions[importer.KeyImport].(map[string]any)
	return ok
}

// recordPublishEval stores the gate result for this publish. The proposal
// link is left empty: the publication receipt already names the proposal, and
// a missing proposal row must not fail the gate.
func (s *Service) recordPublishEval(ctx context.Context, _, sha string, report evaluations.Report) error {
	if s.DB == nil {
		return nil
	}
	if report.Results == nil {
		report.Results = []evaluations.Result{}
	}
	raw, err := json.Marshal(report.Results)
	if err != nil {
		return err
	}
	if sha == "" {
		sha = "candidate"
	}
	return s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO evaluation_runs (
			id, workspace_id, proposal_id, phase, knowledge_sha, passed, failed, critical_regressions, results
		) VALUES ($1,$2,NULL,'publish',$3,$4,$5,$6,$7)`,
			uuid.NewString(), s.Workspace, sha, report.Passed, report.Failed, report.CriticalFailures, raw)
		return err
	})
}

func (s *Service) score(ctx context.Context, reader index.EvaluationReader, cases []evaluations.Case) (evaluations.Report, error) {
	engine, src := s.engine(), retrieval.EvaluationSource(reader)
	report, err := evaluations.RunRetrieval(ctx, cases, func(ctx context.Context, q string) ([]evaluations.Hit, error) {
		res, err := engine.Search(ctx, src, retrieval.SearchRequest{Query: q, Limit: 3})
		if err != nil {
			return nil, err
		}
		scored := make([]evaluations.Hit, 0, len(res.Results))
		for _, hit := range res.Results {
			item, err := reader.Get(ctx, hit.URI)
			if err != nil {
				return nil, err
			}
			scored = append(scored, evaluations.Hit{URI: item.URI, Body: item.Body})
		}
		return scored, nil
	})
	for i := range report.Results {
		report.Results[i].Detail = ""
	}
	return report, err
}

// benchmarkGate scores the candidate and the baseline on the labelled
// benchmark with the same engine and the same configuration, each through the
// reader bound to its own private tree or pinned release, and applies the
// release rule. With no baseline only the absolute rule applies: nothing
// forbidden is returned. A non-empty reason is a rejection.
func (s *Service) benchmarkGate(ctx context.Context, b evaluations.Benchmark, base *index.EvaluationReader, candidate index.EvaluationReader) (string, error) {
	engine := s.engine()
	run := func(r index.EvaluationReader, a *arm) (evaluations.BenchmarkReport, error) {
		src := retrieval.EvaluationSource(r)
		return evaluations.RunBenchmark(ctx, b, string(engine.Config.Mode), func(ctx context.Context, c evaluations.BenchmarkCase) (evaluations.Observation, error) {
			res, err := engine.Search(ctx, src, retrieval.SearchRequest{Query: c.Query, Type: c.Type, Domain: c.Domain, Limit: b.K})
			if err != nil {
				return evaluations.Observation{}, err
			}
			a.note(res)
			var obs evaluations.Observation
			for _, h := range res.Results {
				obs.URIs = append(obs.URIs, h.URI)
				obs.Sections = append(obs.Sections, h.SectionID)
			}
			return obs, nil
		})
	}
	cand, prior := arm{modes: map[string]bool{}}, arm{modes: map[string]bool{}}
	after, err := run(candidate, &cand)
	if err != nil {
		return "", err
	}
	if base == nil {
		if after.All.ForbiddenExposures > 0 {
			return "critical-retrieval", nil
		}
		return "", nil
	}
	before, err := run(*base, &prior)
	if err != nil {
		return "", err
	}
	// Arms that ranked in different modes, or a candidate whose vector path
	// was unavailable where the baseline's was not, are not comparable. An
	// incomplete candidate index is expected: only the active release is
	// embedded, so new sections have no vectors until after promotion.
	if !maps.Equal(cand.modes, prior.modes) || (cand.degraded && !prior.degraded) {
		return "evaluation-suite", nil
	}
	if len(evaluations.CompareBenchmark(before, after)) > 0 {
		return "critical-retrieval", nil
	}
	return "", nil
}

// arm records how one side of the benchmark was answered.
type arm struct {
	modes    map[string]bool // the response modes seen
	degraded bool            // a vector-unavailable warning
}

func (a *arm) note(res retrieval.SearchResponse) {
	a.modes[res.Mode] = true
	for _, w := range res.Warnings {
		if strings.HasPrefix(w, "vector-unavailable") {
			a.degraded = true
		}
	}
}

func materialize(files map[string]string) (string, error) {
	if len(files) == 0 || len(files) > 4000 {
		return "", publish.ErrUnsafeTree
	}
	paths := map[string]bool{}
	total := 0
	for name, body := range files {
		key := strings.ToLower(name)
		total += len(body)
		if paths[key] || !publish.SafeTreePath(name) || len(body) > 1<<20 || total > 24<<20 || !utf8.ValidString(body) ||
			strings.ContainsRune(body, 0) || len(policy.ScanSecrets("path", name))+len(policy.ScanSecrets("body", body)) != 0 {
			return "", publish.ErrUnsafeTree
		}
		paths[key] = true
	}
	for name := range paths {
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			if paths[parent] {
				return "", publish.ErrUnsafeTree
			}
		}
	}
	root, err := os.MkdirTemp("", "akf-candidate-")
	if err != nil {
		return "", err
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(root)
		}
	}()
	dir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	for name, body := range files {
		if err := dir.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return "", err
		}
		if err := writeCandidateFile(dir, name, body); err != nil {
			return "", err
		}
	}
	complete = true
	return root, nil
}

func writeCandidateFile(dir *os.Root, name, body string) error {
	handle, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return publish.ErrUnsafeTree
	}
	if err != nil {
		return err
	}
	_, err = handle.WriteString(body)
	return errors.Join(err, handle.Close())
}

// Process claims one durable request. Caller timeouts bound external I/O.
func (s *Service) Process(ctx context.Context) (bool, error) {
	op, err := s.claim(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// One run reads head, base and PR base trees; download each Git tree once.
	// The run is bounded below the lease. The terminal write below uses a
	// context detached from that deadline, so a run that times out still
	// records its retry, rejection or hold instead of being reclaimed forever.
	run, cancel := context.WithTimeout(ctx, runDeadline)
	// A panic is a failed attempt, so a tree that breaks a parser ends
	// retry-exhausted like any other failure. Left to unwind, the operation
	// would be claimed again after each lease, for good.
	err = cliutil.Guard(telemetry.LoopPublication, nil, func() error { return s.process(publish.WithTreeCache(run), op) })
	cancel()
	// The caller cancelled (worker shutdown), as opposed to the run or the
	// caller hitting a deadline: the failure says nothing about the release.
	// A deadline still counts as an attempt, so a release that never finishes
	// in time ends retry-exhausted.
	shutdown := errors.Is(ctx.Err(), context.Canceled)
	ctx, cancelFinish := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancelFinish()
	switch {
	case err == nil:
		telemetry.PublicationOperations.Inc(op.trigger, "promoted")
		return true, nil
	case errors.Is(err, errSuperseded):
		telemetry.PublicationOperations.Inc(op.trigger, "superseded")
		return true, nil
	}
	state, reason, result := "queued", "transient-error", "retry"
	transient, stale := true, false
	switch {
	case errors.Is(err, ErrHeld):
		state, reason, result, transient = "held", "rollout-hold", "held", false
	case errors.Is(err, ErrRejected), errors.Is(err, ErrIdentity), errors.Is(err, publish.ErrUnsafeTree):
		state, reason, result, transient = "rejected", "publication-check-failed", "rejected", false
	case errors.Is(err, ErrStale), errors.Is(err, publish.ErrStaleBase):
		reason, result, transient, stale = "baseline-or-head-advanced", "stale", false, true
	}
	if transient && shutdown {
		// Requeue for the next worker without spending the attempt the
		// claim counted, so repeated deploys do not push a healthy release
		// toward retry-exhausted.
		telemetry.PublicationOperations.Inc(op.trigger, "retry")
		if finishErr := s.finishRequeue(ctx, op, "worker-shutdown"); finishErr != nil && !errors.Is(finishErr, ErrStale) {
			return true, errors.Join(err, finishErr)
		}
		return true, err
	}
	// Stale reclaims count toward exhaustion too, or an operation could be
	// requeued and reclaimed forever.
	if (transient || stale) && op.attempts >= s.maxAttempts() {
		state, reason, result, transient = "rejected", "retry-exhausted", "rejected", false
	}
	telemetry.PublicationOperations.Inc(op.trigger, result)
	if op.trigger == "resume" && state == "rejected" {
		// A resumed workspace whose first validation fails goes back to held in
		// the same transaction that rejects the operation.
		finishErr := s.finishAndHold(ctx, op, reason)
		if finishErr != nil && !errors.Is(finishErr, ErrStale) {
			return true, errors.Join(err, finishErr)
		}
		return true, err
	}
	finish := s.finish
	if transient {
		finish = func(ctx context.Context, op operation, _, reason string) error {
			return s.finishRetry(ctx, op, reason)
		}
	}
	if finishErr := finish(ctx, op, state, reason); finishErr != nil && !errors.Is(finishErr, ErrStale) {
		return true, errors.Join(err, finishErr)
	}
	return true, err
}

// errSuperseded is returned by process when the operation finished as
// superseded (nothing to promote), so the metric does not count it promoted.
var errSuperseded = errors.New("publication operation superseded")

// supersede finishes the operation as superseded and reports it.
func (s *Service) supersede(ctx context.Context, op operation, reason string) error {
	if err := s.finish(ctx, op, "superseded", reason); err != nil {
		return err
	}
	return errSuperseded
}

func (s *Service) process(ctx context.Context, op operation) error {
	head, err := s.head(ctx)
	if err != nil {
		return err
	}
	base, err := s.Baseline(ctx)
	if err != nil {
		return err
	}
	if op.trigger == "pr-head" {
		mapping, err := s.getMapping(ctx, op.proposal)
		if err != nil {
			return err
		}
		pr, err := s.exactPR(ctx, mapping)
		if err != nil {
			return err
		}
		if pr.State != "open" {
			return s.supersede(ctx, op, "PR already closed")
		}
		files, err := s.Forge.Tree(ctx, pr.HeadSHA)
		if err != nil {
			return err
		}
		if _, err = s.evaluate(ctx, op, op.proposal, base, pr.HeadSHA, files); err != nil {
			return err
		}
		return s.supersede(ctx, op, "revised PR validated")
	}
	if base.ReleaseID != "" && base.SHA != "" {
		ancestor, err := s.Forge.IsAncestor(ctx, base.SHA, head)
		if err != nil {
			return err
		}
		if !ancestor {
			return fmt.Errorf("%w: history diverged", ErrRejected)
		}
	}
	if base.ReleaseID != "" && base.SHA == head {
		dataset, _, err := s.dataset()
		if err == nil {
			current, err := s.currentInputs(ctx, base, dataset)
			if err != nil {
				return err
			}
			if current {
				again, err := s.currentRelease(ctx, base)
				if err != nil {
					return err
				}
				if !again {
					return s.supersede(ctx, op, "release already current")
				}
			}
		}
	}
	if op.trigger == "reconcile" {
		if err := s.alreadyEvaluated(ctx, base, head); err != nil {
			return err
		}
	}
	files, err := s.Forge.Tree(ctx, head)
	if err != nil {
		return err
	}

	receipt, err := s.evaluate(ctx, op, "", base, head, files)
	if err != nil {
		return err
	}
	release, err := s.promote(ctx, op, receipt.CandidateID, base.Generation)
	if err != nil {
		if !errors.Is(err, ErrStale) {
			s.dropCandidate(ctx, receipt.CandidateID)
		}
		return err
	}
	// Recovery uses the active release receipt if the worker stops here.
	return s.reconcile(ctx, release, base.Generation+1, head, files, receipt.Withheld)
}

// currentRelease completes merged proposals for a head that is already
// released. It reports true when the head has to be released again, because
// a file the release left out can be served now. That is decided from sources
// and proposals, which change without a new commit.
func (s *Service) currentRelease(ctx context.Context, base Baseline) (bool, error) {
	ids, err := s.pendingMappings(ctx)
	if err != nil {
		return false, err
	}
	withheld, err := s.withheldOf(ctx, base.ReleaseID)
	if err != nil {
		return false, err
	}
	if len(ids) == 0 && len(withheld) == 0 {
		return false, nil
	}
	files, err := s.Forge.Tree(ctx, base.SHA)
	if err != nil {
		return false, err
	}
	if len(withheld) > 0 {
		plan, err := s.planRelease(ctx, base, base.SHA, files)
		if err != nil {
			return false, err
		}
		if !slices.Equal(plan.withheld, withheld) {
			return true, nil
		}
	}
	return false, s.reconcile(ctx, base.ReleaseID, base.Generation, base.SHA, files, withheld)
}

// reconcileRecheck is how long a scheduled reconcile reuses an earlier
// passed-while-held result for the same head and inputs. A rejection is
// reused for reconcileRecheckRejected only, because a head rejected while
// evidence was briefly unavailable (source-access, claim-evidence) should heal
// soon. Inputs the receipt does not bind (source registrations, fetched
// evidence, review dates) are picked up at most this late; an operator release
// request, a push or a resume evaluates at once.
const (
	reconcileRecheck         = 6 * time.Hour
	reconcileRecheckRejected = 30 * time.Minute
)

// alreadyEvaluated ends a scheduled reconcile without running the release gate
// again when a recent receipt for the same head, baseline, generation, policy,
// dataset and evaluator is terminal: it was rejected (ErrRejected), or it
// passed and the workspace is held, so promotion would be refused (ErrHeld).
// The operation then finishes in the state a full run would have given it,
// with no new candidate, receipt or evaluation run. Every control action and
// every promotion changes the generation, so a hold, resume or rollback always
// re-evaluates. Without this a held or failing head re-ran the whole gate every
// minute. nil means the gate must run.
func (s *Service) alreadyEvaluated(ctx context.Context, base Baseline, head string) error {
	dataset, _, err := s.dataset()
	if err != nil {
		// A rejection for an unusable suite is recorded with no dataset digest.
		dataset = ""
	}
	var outcome string
	var recent bool
	err = s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT outcome, created_at > now() - make_interval(secs => $9) FROM publication_receipts WHERE workspace_id=$1
            AND operation_id IS NOT NULL AND proposal_id IS NULL AND git_sha=$2 AND baseline_sha=$3 AND generation=$4
            AND policy_digest=$5 AND dataset_digest=$6 AND evaluator_digest=$7
            AND created_at > now() - make_interval(secs => $8)
            ORDER BY created_at DESC LIMIT 1`, s.Workspace, head, base.SHA, base.Generation, s.PolicyDigest, dataset,
			s.evaluator(), reconcileRecheck.Seconds(), reconcileRecheckRejected.Seconds()).Scan(&outcome, &recent)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case outcome == "rejected" && recent:
		return fmt.Errorf("%w: head already rejected with these inputs", ErrRejected)
	case outcome == "passed" && base.Held:
		return fmt.Errorf("%w: head already validated", ErrHeld)
	}
	return nil
}

func (s *Service) currentInputs(ctx context.Context, base Baseline, dataset string) (bool, error) {
	var same bool
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT r.dataset_digest=$3 AND r.policy_digest=$4 AND r.evaluator_digest=$5 AND r.outcome='passed'
          FROM workspaces w JOIN knowledge_releases l ON (l.workspace_id,l.id)=(w.id,w.active_release_id)
          LEFT JOIN publication_receipts r ON r.workspace_id=w.id AND r.candidate_id=coalesce(w.active_publication_receipt_id,l.receipt_id)
          WHERE w.id=$1 AND w.publication_generation=$2`, s.Workspace, base.Generation, dataset, s.PolicyDigest, s.evaluator()).Scan(&same)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrStale
		}
		return err
	})
	return same, err
}

// checkContracts validates every structured data-access contract of the
// candidate tree against the workspace's registered sources and the one
// permission decision (data-access contracts). It returns a stable rejection reason, or "" when
// the tree has no contract or all are valid. It is pure metadata: nothing is
// queried or called. A contract is refused when its source_ref is unregistered
// or not shareable now, when a cited source is not, and when its review has
// expired. A tree with contracts and no registry to check them is refused.
func (s *Service) checkContracts(ctx context.Context, bundle *okf.Bundle) (string, error) {
	structural := dataaccess.CheckBundle(bundle, nil, s.DataAccess)
	if structural.Failed() {
		return "data-access-invalid", nil
	}
	// Structure and content are always checked. The registry decision applies
	// where the shared source decision applies: production wiring sets
	// EnforceSources, and a fixture without a registry leaves both off.
	if !structural.Needs() || !s.EnforceSources {
		return "", nil
	}
	if s.DB == nil {
		return "data-access-registry", nil
	}
	var reg dataaccess.Registry
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		reg, err = sources.DataAccessRegistryTx(ctx, tx, s.Workspace, dataaccess.ResourcesOf(bundle))
		return err
	})
	if err != nil {
		return "", err
	}
	if dataaccess.CheckBundle(bundle, reg, s.DataAccess).Failed() {
		return "data-access-invalid", nil
	}
	return "", nil
}

// checkLifecycle applies the knowledge lifecycle metadata rules to the candidate tree. A
// malformed validity interval, a dangling or cyclic supersedes reference, a
// duplicate stable URI or id and a declared claim whose quote is not in the item
// always reject. With a configured lifecycle policy a NEW item (a path the
// baseline release does not have) must also have an owner, and a declared claim
// must cite a registered authoritative source. An item without metadata is not rejected for
// lacking metadata: a reviewed pull request migrates it.
func (s *Service) checkLifecycle(bundle *okf.Bundle, loaded []*skills.Skill, existing map[string]string, authoritative map[string]bool) string {
	// A skill that declares itself mined (procedure mining) must also pass the procedure
	// rules, whoever proposed it: no scripts or tool grants, use conditions,
	// owner, review date, sources and the required sections. This is the one
	// gate every candidate release passes, curator pull request or human merge.
	// The standard work skill (ADR 0025) can be sent with every context
	// bundle, so an oversized or script-bearing one fails the release here,
	// not at retrieval.
	for _, sk := range loaded {
		if !skills.IsStandardWork(sk) {
			continue
		}
		for _, d := range skills.ValidateStandardWork(sk) {
			if d.Severity == skills.SeverityError {
				return "invalid-standard-work"
			}
		}
	}
	for _, sk := range loaded {
		if !skills.IsProcedureSkill(sk) {
			continue
		}
		for _, d := range skills.ValidateProcedure(sk) {
			if d.Severity == skills.SeverityError {
				return "invalid-procedure-skill"
			}
		}
	}
	dirs := make([]string, 0, len(loaded))
	for _, sk := range loaded {
		rel, err := filepath.Rel(bundle.Root, sk.Dir)
		if err != nil {
			rel = sk.Name
		}
		dirs = append(dirs, filepath.ToSlash(rel))
	}
	items := lifecycle.BundleItems(bundle, dirs, func(path string) bool {
		_, had := existing[path]
		return s.Lifecycle.Configured && !had
	})
	findings := lifecycle.Check(items, lifecycle.CheckOptions{Policy: s.Lifecycle, Authoritative: func(resource string) bool { return authoritative[resource] }})
	if len(lifecycle.Errors(findings)) > 0 {
		return "invalid-lifecycle"
	}
	return ""
}
