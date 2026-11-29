package procedure

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/learning/discovery"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/jackc/pgx/v5"
)

// Enable plugs procedure mining into a discovery service. It adds the success
// detector, the hook and the gap report of the kind, and lets eligible
// procedure candidates become gaps through the shared outbox. It does nothing
// when procedure mining is configured off, so a default deployment is
// unchanged. The discovery service keeps its checkpoint, window rules, daily
// quota and dismissal.
func Enable(svc *discovery.Service, cfg config.Learning) (Hook, bool) {
	opts := cfg.Procedure()
	if !opts.Enabled {
		return Hook{}, false
	}
	policy := NewPolicy(opts.Tools)
	hook := Hook{Policy: policy, Catalog: DBCatalog{}}
	svc.Detectors = append(append([]learning.Detector{}, svc.Detectors...), Detector{Policy: policy})
	if svc.Hooks == nil {
		svc.Hooks = map[learning.Kind]discovery.Hook{}
	}
	svc.Hooks[learning.KindProcedureOpportunity] = hook
	if svc.Reports == nil {
		svc.Reports = map[learning.Kind]discovery.ReportBuilder{}
	}
	svc.Reports[learning.KindProcedureOpportunity] = (&Reporter{DB: svc.DB}).Report
	kinds := make(map[learning.Kind]learning.KindSpec, len(svc.Kinds))
	for k, spec := range svc.Kinds {
		kinds[k] = spec
	}
	spec := kinds[learning.KindProcedureOpportunity]
	spec.CreatesGap = true
	kinds[learning.KindProcedureOpportunity] = spec
	svc.Kinds = kinds
	svc.Settings = discovery.SettingsFrom(cfg, kinds)
	svc.Settings.Enabled = cfg.DiscoveryEnabled
	store := Store{DB: svc.DB, Workspace: svc.WorkspaceID}
	svc.AfterScan = func(ctx context.Context) error {
		now := time.Now().UTC()
		if svc.Clock != nil {
			now = svc.Clock().UTC()
		}
		_, err := store.SyncReceipts(ctx, now)
		return err
	}
	return hook, true
}

// Reporter builds the gap report of a procedure candidate from its stored
// view. The report is a labelled hypothesis in fixed text plus trusted tool
// names. It holds no run ID, no actor and no source text.
type Reporter struct {
	DB *postgres.DB
}

// Report implements discovery.ReportBuilder.
func (r *Reporter) Report(ctx context.Context, workspace string, c learning.Candidate, st discovery.Settings) (domain.GapReport, error) {
	var d Candidate
	err := r.DB.WithWorkspace(ctx, workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		d, err = loadCandidate(ctx, tx, workspace, c.ID)
		return err
	})
	if err != nil {
		return domain.GapReport{}, err
	}
	return BuildReport(workspace, c, d, st), nil
}

// BuildReport builds the missing-procedure gap of a candidate. Support counts
// are correlation. The report asks for a skill only if authoritative sources
// state each step.
func BuildReport(workspace string, c learning.Candidate, d Candidate, st discovery.Settings) domain.GapReport {
	task := learning.SafeTask(d.TaskKind)
	var tools []string
	for _, step := range d.Steps {
		tools = append(tools, step.Tool)
	}
	window := st.WindowFor(learning.KindProcedureOpportunity).Round(time.Hour).String()
	observed := fmt.Sprintf("Automated detector hypothesis, not a confirmed cause. In %d distinct runs of task kind %s within %s, agents reached an independently checked success "+
		"with the same ordered tools: %s. Counterexamples: %d. Competing patterns for this task: %d. This records correlation across runs and does not show that these steps caused the result.",
		d.DistinctSuccessRuns, task, window, strings.Join(tools, " then "), d.FailureCounterexamples, d.Competing)
	summary := fmt.Sprintf("Hypothesis: a reusable procedure for task kind %s, seen in %d verified runs", task, d.DistinctSuccessRuns)
	var refs []string
	for _, uri := range d.Entities {
		if learning.SafeEntity(uri) != learning.EntityNone {
			refs = append(refs, uri)
		}
	}
	for _, uri := range d.ExistingSkillRefs {
		if learning.SafeEntity(uri) != learning.EntityNone && len(refs) < 20 {
			refs = append(refs, uri)
		}
	}
	return domain.GapReport{
		WorkspaceID:   workspace,
		AgentRunID:    "detector-" + c.ID,
		TaskKind:      task,
		Category:      domain.CategoryMissingProcedure,
		Summary:       summary,
		Observed:      observed,
		Expected:      "An approved skill that states each step of this procedure, with prerequisites, expected checks, abort conditions and safety limits. Propose it only if authoritative sources state every step. Update an existing overlapping skill instead of adding a duplicate.",
		KnowledgeRefs: refs,
		ClientEventID: discovery.ClientEventID(c.ID),
		Severity:      string(learning.SeverityLow),
	}
}
