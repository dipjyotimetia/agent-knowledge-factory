// Package runtime connects the control API to Temporal and the knowledge publisher.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/embeddings"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/evaluations/replay"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/governance"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/index"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/investigation"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/model"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publication"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/publish"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/retrieval"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/sources"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/workflows"
	"go.temporal.io/sdk/client"
)

type reviews struct {
	client      client.Client
	attempts    investigation.Store
	publication *publication.Service
	reason      error
}

// NewReviews signals the curator workflow and reconciles a push to the default branch.
// A missing knowledge repository or database is returned by Reconcile instead of a silent success.
func NewReviews(c client.Client, cfg config.Config, db *postgres.DB, knowledge *index.Service, lookup func(string) string) api.ReviewSignaler {
	signaler := reviews{client: c, attempts: NewInvestigationStore(cfg, db)}
	if db == nil || knowledge == nil {
		signaler.reason = errors.New("reconcile requires the database")
		return signaler
	}
	service, err := NewPublication(cfg, db, knowledge, lookup)
	if err != nil {
		signaler.reason = err
		return signaler
	}
	signaler.publication = service
	return signaler
}

func (r reviews) Signal(ctx context.Context, gapID string, signal workflows.ReviewSignal) error {
	if r.client == nil {
		return errors.New("temporal client is not configured")
	}
	attempt, err := r.attempts.Review(ctx, gapID)
	if err != nil {
		return err
	}
	return r.client.SignalWorkflow(ctx, investigation.WorkflowID(attempt), "", workflows.SignalAttemptReview, signal.Rejected)
}

func (r reviews) Reconcile(ctx context.Context) error {
	if r.reason != nil {
		return r.reason
	}
	if r.publication == nil {
		return errors.New("reconcile is not configured")
	}
	_, err := r.publication.RequestRelease(ctx, publication.Request{Trigger: "reconcile"})
	return err
}

// NewPublication wires intake and the worker to the same release configuration.
func NewPublication(cfg config.Config, db *postgres.DB, knowledge *index.Service, lookup func(string) string) (*publication.Service, error) {
	forge, err := publish.GitHubFromConfig(cfg, lookup)
	if err != nil {
		return nil, err
	}
	branch := cfg.Workspace.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	policyDigest, err := releasePolicyDigest(cfg)
	if err != nil {
		return nil, err
	}
	contracts, err := cfg.DataAccess.Policy()
	if err != nil {
		return nil, err
	}
	// The index validates contracts when it stages a candidate, with the same
	// policy the release gate uses.
	knowledge.DataAccess = contracts
	life, err := cfg.Lifecycle.Policy()
	if err != nil {
		return nil, err
	}
	knowledge.Lifecycle = life
	// The gate ranks the candidate and the baseline with the configuration that
	// will serve the release.
	ranking, err := retrieval.FromEnv(lookup)
	if err != nil {
		return nil, err
	}
	ranking.Apply(knowledge)
	engine, err := embeddings.Build(cfg.Embeddings, ranking, lookup)
	if err != nil {
		return nil, err
	}
	execution, err := ExecutionGate(cfg, lookup)
	if err != nil {
		return nil, err
	}
	return &publication.Service{
		DB: db, Index: knowledge, Forge: forge, Workspace: cfg.Workspace.ID, DataAccess: contracts, Lifecycle: life, Execution: execution,
		Identity:  publish.Identity{Repository: strings.ToLower(forge.Owner + "/" + forge.Repo), Installation: forge.Installation, Branch: branch},
		CasesPath: cfg.Curation.CasesPath, PolicyDigest: policyDigest, EnforceSources: true,
		Retrieval: engine, RetrievalCasesPath: cfg.Curation.RetrievalCasesPath,
		Sources: func(ctx context.Context) (publication.EvidenceSet, error) {
			values, err := workflows.EvidenceFromConfig(ctx, cfg, lookup)
			return publication.EvidenceSet(values), err
		},
	}, nil
}

// NewInvestigationStore binds queue claims to the workspace and curation policy.
func NewInvestigationStore(cfg config.Config, db *postgres.DB) investigation.Store {
	raw, _ := json.Marshal(struct {
		Sources  []config.Source
		Curation config.Curation
	}{cfg.Sources, cfg.Curation})
	return investigation.Store{DB: db, Workspace: cfg.Workspace.ID, PolicyVersion: publication.Digest(raw), MaxConcurrent: cfg.Curation.MaxInvestigations}

}

// NewSyncer builds the source syncer for a workspace. Credentials are read
// through lookup only when a connector is built.
func NewSyncer(cfg config.Config, db *postgres.DB, lookup func(string) string) *sources.Syncer {
	return &sources.Syncer{
		Store:         sources.Store{DB: db, Workspace: cfg.Workspace.ID},
		Sources:       cfg.Sources,
		Lookup:        lookup,
		AllowLoopback: cfg.Dev,
	}
}

// NewGovernance builds the KF-33 lifecycle store of a workspace from its
// configured lifecycle policy. The policy is validated again here: a policy
// that does not validate is an error, never a silent default.
func NewGovernance(cfg config.Config, db *postgres.DB) (governance.Store, error) {
	life, err := cfg.Lifecycle.Policy()
	if err != nil {
		return governance.Store{}, err
	}
	return governance.Store{DB: db, Workspace: cfg.Workspace.ID, Policy: life}, nil
}

// ExecutionGate is the KF-35 replay gate of a workspace, from its
// configuration. It is the zero (off) gate unless execution_replay.enabled is
// set. A model runner exists only when execution_replay.runner is model, the
// curator's model is enabled with data transfer allowed and an API key is set
// in the environment. Any of those missing is an error, never a silent
// fallback to another runner.
func ExecutionGate(cfg config.Config, lookup func(string) string) (publication.ExecutionGate, error) {
	e := cfg.ExecutionReplay
	if err := e.Validate(cfg.Curation.Model); err != nil {
		return publication.ExecutionGate{}, err
	}
	if !e.Enabled {
		return publication.ExecutionGate{}, nil
	}
	gate := publication.ExecutionGate{Enabled: true, DatasetPath: e.Dataset, Repetitions: e.Repetitions, SeedPolicy: e.SeedPolicy, RequireProof: e.RequireProof,
		Policy: replay.GatePolicy{PassThreshold: e.PassThreshold}}
	if e.Runner == "model" {
		runner, err := ModelRunner(cfg, lookup)
		if err != nil {
			return publication.ExecutionGate{}, err
		}
		gate.Runner = runner
	}
	return gate, nil
}

// ModelRunner is the opt-in live replay runner. It needs the same explicit
// opt-in as the curator's model: curation.model.enabled and allow_data_transfer
// in configuration and an API key in the environment.
func ModelRunner(cfg config.Config, lookup func(string) string) (replay.ModelRunner, error) {
	mc := cfg.Curation.Model
	if mc == nil || !mc.Enabled || !mc.AllowDataTransfer {
		return replay.ModelRunner{}, errors.New("a live replay needs curation.model.enabled and curation.model.allow_data_transfer")
	}
	key := lookup("AKF_MODEL_API_KEY")
	if key == "" {
		return replay.ModelRunner{}, errors.New("a live replay needs AKF_MODEL_API_KEY")
	}
	base := lookup("AKF_MODEL_BASE_URL")
	if base == "" {
		base = mc.BaseURL
	}
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	name := lookup("AKF_MODEL_NAME")
	if name == "" {
		name = mc.Name
	}
	return replay.ModelRunner{Provider: &model.OpenAI{BaseURL: base, APIKey: key, Model: name}}, nil
}

// NewReplay builds the release service an operator replay needs: the same
// index, ranking and policy as the gate, and no forge. It cannot publish.
func NewReplay(cfg config.Config, db *postgres.DB, lookup func(string) string) (*publication.Service, error) {
	knowledge, ranking, err := retrieval.NewIndex(db, lookup)
	if err != nil {
		return nil, err
	}
	policyDigest, err := releasePolicyDigest(cfg)
	if err != nil {
		return nil, err
	}
	execution, err := ExecutionGate(cfg, lookup)
	if err != nil {
		return nil, err
	}
	return &publication.Service{DB: db, Index: knowledge, Workspace: cfg.Workspace.ID, PolicyDigest: policyDigest,
		Retrieval: retrieval.Engine{Config: ranking}, Execution: execution}, nil
}

// releasePolicyDigest identifies the release policy of a workspace. The
// data-access policy joins it only when it is set, so a workspace that does not
// use it keeps its existing digest and receipts. The lifecycle policy joins it
// on the same terms (KF-33). The gate and an operator replay use one digest.
func releasePolicyDigest(cfg config.Config) (string, error) {
	var dataPolicy *config.DataAccess
	if cfg.DataAccess.ReviewGrace != "" || len(cfg.DataAccess.Tools) > 0 {
		dataPolicy = &cfg.DataAccess
	}
	var lifecyclePolicy *config.Lifecycle
	if cfg.Lifecycle.Set() {
		lifecyclePolicy = &cfg.Lifecycle
	}
	raw, err := json.Marshal(struct {
		Sources    []config.Source
		Rules      []string
		DataAccess *config.DataAccess `json:",omitempty"`
		Lifecycle  *config.Lifecycle  `json:",omitempty"`
	}{cfg.Sources, cfg.Curation.Rules, dataPolicy, lifecyclePolicy})
	if err != nil {
		return "", err
	}
	return publication.Digest(raw), nil
}
