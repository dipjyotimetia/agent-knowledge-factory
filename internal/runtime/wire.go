// Package runtime connects the control API to Temporal and the knowledge publisher.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/api"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/curator"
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
	client   client.Client
	attempts investigation.Store
	logger   *slog.Logger
}

// NewReviews signals the curator workflow when a reviewer decides a gap.
// attempts is the workspace's investigation store (InvestigationStore).
func NewReviews(c client.Client, attempts investigation.Store) api.ReviewSignaler {
	return reviews{client: c, attempts: attempts, logger: slog.Default()}
}

func (r reviews) log() *slog.Logger {
	if r.logger != nil {
		return r.logger
	}
	return slog.Default()
}

// Signal applies a reviewer's decision. A rejection is persisted first, in
// this request, with the reviewer's actor, role and reason (see
// investigation.Store.RecordDecline), so it is durable before the API
// answers and holds even if the workflow is closed, reset or between runs.
// The workflow is then only woken: its review check reads the persisted
// decision. A wake-up that fails is logged, not returned, because the next
// hourly check completes the rejection anyway.
func (r reviews) Signal(ctx context.Context, gapID string, signal workflows.ReviewSignal) error {
	if r.client == nil {
		return errors.New("temporal client is not configured")
	}
	if signal.Rejected {
		attempt, live, err := r.attempts.RecordDecline(ctx, gapID, investigation.Decline{
			Actor: signal.Actor, Role: signal.Role, Reason: signal.Reason, RequestID: signal.RequestID})
		if err != nil {
			return fmt.Errorf("review decision: %w", err)
		}
		if !live {
			// The attempt ended with its pull request pending. An operator
			// retry (kfactory curate start) resumes the rejection.
			return nil
		}
		if err := r.client.SignalWorkflow(ctx, investigation.WorkflowID(attempt), "", workflows.SignalResume, true); err != nil {
			r.log().WarnContext(ctx, "review decision recorded; workflow wake-up failed", "attempt", attempt.AttemptID, "error_type", fmt.Sprintf("%T", err))
		}
		return nil
	}
	attempt, err := r.attempts.Review(ctx, gapID)
	if err != nil {
		return fmt.Errorf("review signal: %w", err)
	}
	if err := r.client.SignalWorkflow(ctx, investigation.WorkflowID(attempt), "", workflows.SignalResume, true); err != nil {
		return fmt.Errorf("signal review workflow: %w", err)
	}
	return nil
}

// NewIndex builds the knowledge index every process serves and stages from:
// the ranking of the environment, and the workspace's data-access and
// lifecycle policies. A process builds its index here so the policy (and the
// policy_version search reports) does not depend on whether publication is
// wired.
func NewIndex(cfg config.Config, db *postgres.DB, lookup func(string) string) (*index.Service, retrieval.Config, error) {
	knowledge, ranking, err := retrieval.NewIndex(db, lookup)
	if err != nil {
		return nil, retrieval.Config{}, err
	}
	contracts, err := DataAccessPolicy(cfg.DataAccess)
	if err != nil {
		return nil, retrieval.Config{}, fmt.Errorf("data access policy: %w", err)
	}
	life, err := LifecyclePolicy(cfg.Lifecycle)
	if err != nil {
		return nil, retrieval.Config{}, fmt.Errorf("lifecycle policy: %w", err)
	}
	knowledge.DataAccess, knowledge.Lifecycle = contracts, life
	return knowledge, ranking, nil
}

// NewPublication wires intake and the worker to the same release
// configuration. It (re)applies the policies and ranking that NewIndex sets
// to knowledge, so the release gate validates with them even for an index
// built elsewhere; for an index from NewIndex this changes nothing.
func NewPublication(cfg config.Config, db *postgres.DB, knowledge *index.Service, lookup func(string) string) (*publication.Service, error) {
	branch := cfg.Workspace.DefaultBranch
	if branch == "" {
		branch = "main"
	}
	var forge publish.Forge
	var identity publish.Identity
	if cfg.Workspace.Local() {
		local, err := publish.LocalFromConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("forge: %w", err)
		}
		forge = local
		identity = publish.Identity{Repository: publish.LocalRepository, Installation: publish.LocalRepository, Branch: branch}
	} else {
		github, err := publish.GitHubFromConfig(cfg, lookup)
		if err != nil {
			return nil, fmt.Errorf("forge: %w", err)
		}
		forge = github
		identity = publish.Identity{Repository: strings.ToLower(github.Owner + "/" + github.Repo), Installation: github.Installation, Branch: branch}
	}
	policyDigest, err := releasePolicyDigest(cfg)
	if err != nil {
		return nil, err
	}
	contracts, err := DataAccessPolicy(cfg.DataAccess)
	if err != nil {
		return nil, fmt.Errorf("data access policy: %w", err)
	}
	// The index validates contracts when it stages a candidate, with the same
	// policy the release gate uses.
	knowledge.DataAccess = contracts
	life, err := LifecyclePolicy(cfg.Lifecycle)
	if err != nil {
		return nil, fmt.Errorf("lifecycle policy: %w", err)
	}
	knowledge.Lifecycle = life
	// The gate ranks the candidate and the baseline with the configuration that
	// will serve the release.
	ranking, err := retrieval.FromEnv(lookup)
	if err != nil {
		return nil, fmt.Errorf("retrieval ranking: %w", err)
	}
	ranking.Apply(knowledge)
	engine, err := embeddings.Build(cfg.Embeddings, ranking, lookup)
	if err != nil {
		return nil, fmt.Errorf("embeddings: %w", err)
	}
	execution, err := ExecutionGate(cfg, lookup)
	if err != nil {
		return nil, err
	}
	maxAttempts, err := positiveInt(lookup, "AKF_PUBLICATION_MAX_ATTEMPTS")
	if err != nil {
		return nil, err
	}
	allowPrefixChange, err := envBool(lookup, "AKF_ALLOW_URI_PREFIX_CHANGE")
	if err != nil {
		return nil, err
	}
	return &publication.Service{
		MaxAttempts: maxAttempts, AllowURIPrefixChange: allowPrefixChange,
		DB: db, Index: knowledge, Forge: forge, Workspace: cfg.Workspace.ID, DataAccess: contracts, Lifecycle: life, Execution: execution,
		Identity:  identity,
		CasesPath: cfg.Curation.CasesPath, PolicyDigest: policyDigest, EnforceSources: true,
		Retrieval: engine, RetrievalCasesPath: cfg.Curation.RetrievalCasesPath,
		NonCriticalRegressionBudget: cfg.Curation.NonCriticalRegressionBudget,
		NotifyReleases:              cfg.Notifications.Enabled(),
		Sources:                     StoredEvidence(sources.Store{DB: db, Workspace: cfg.Workspace.ID}),
	}, nil
}

// StoredEvidence reads the release gate's evidence from the versions source
// sync and investigations stored. The gate contacts no provider.
func StoredEvidence(store sources.Store) func(context.Context, publication.EvidenceQuery) (publication.EvidenceSet, error) {
	return func(ctx context.Context, q publication.EvidenceQuery) (publication.EvidenceSet, error) {
		versions := make([]sources.StoredVersion, 0, len(q.Versions))
		for _, v := range q.Versions {
			versions = append(versions, sources.StoredVersion{Location: v.Location, Revision: v.Revision})
		}
		stored, err := store.CitedEvidence(ctx, q.Resources, versions)
		if err != nil {
			return nil, err
		}
		out := make(publication.EvidenceSet, 0, len(stored))
		for _, e := range stored {
			out = append(out, curator.Evidence{SourceID: e.SourceID, ID: curator.EvidenceID(e.Location, e.Revision), Location: e.Location,
				Revision: e.Revision, Digest: e.Digest, Classification: e.Classification, Content: e.Content, Superseded: e.Superseded})
		}
		return out, nil
	}
}

// InvestigationStore binds queue claims to the workspace and curation
// policy. The policy version is the digest of the sources and curation
// configuration; a configuration that does not marshal is an error.
func InvestigationStore(cfg config.Config, db *postgres.DB) (investigation.Store, error) {
	raw, err := json.Marshal(struct {
		Sources  []config.Source
		Curation config.Curation
	}{cfg.Sources, cfg.Curation})
	if err != nil {
		return investigation.Store{}, fmt.Errorf("investigation policy version: %w", err)
	}
	return investigation.Store{DB: db, Workspace: cfg.Workspace.ID, PolicyVersion: publication.Digest(raw), MaxConcurrent: cfg.Curation.MaxInvestigations}, nil
}

// positiveInt reads an optional positive integer setting. Unset is zero.
func positiveInt(lookup func(string) string, name string) (int, error) {
	raw := lookup(name)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return n, nil
}

// envBool reads an optional boolean setting. Unset is false.
func envBool(lookup func(string) string, name string) (bool, error) {
	raw := lookup(name)
	if raw == "" {
		return false, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean (1 or 0)", name)
	}
	return v, nil
}

// NewSyncer builds the source syncer for a workspace. Credentials are read
// through lookup only when a connector is built.
func NewSyncer(cfg config.Config, db *postgres.DB, lookup func(string) string) *sources.Syncer {
	return &sources.Syncer{
		DB: db, Workspace: cfg.Workspace.ID,
		Sources:       cfg.Sources,
		Lookup:        lookup,
		AllowLoopback: cfg.Dev,
	}
}

// NewGovernance builds the knowledge lifecycle store of a workspace from its
// configured lifecycle policy. The policy is validated again here: a policy
// that does not validate is an error, never a silent default.
func NewGovernance(cfg config.Config, db *postgres.DB) (governance.Store, error) {
	life, err := LifecyclePolicy(cfg.Lifecycle)
	if err != nil {
		return governance.Store{}, fmt.Errorf("lifecycle policy: %w", err)
	}
	return governance.Store{DB: db, Workspace: cfg.Workspace.ID, Policy: life}, nil
}

// ExecutionGate is the execution replay gate of a workspace, from its
// configuration. It is the zero (off) gate unless execution_replay.enabled is
// set. A model runner exists only when execution_replay.runner is model, the
// curator's model is enabled with data transfer allowed and an API key is set
// in the environment. Any of those missing is an error, never a silent
// fallback to another runner.
func ExecutionGate(cfg config.Config, lookup func(string) string) (publication.ExecutionGate, error) {
	e := cfg.ExecutionReplay
	if err := e.Validate(cfg.Curation.Model); err != nil {
		return publication.ExecutionGate{}, fmt.Errorf("execution replay: %w", err)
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
	key, err := mc.ModelAPIKey(lookup)
	if err != nil {
		return replay.ModelRunner{}, fmt.Errorf("a live replay needs the model API key: %w", err)
	}
	return replay.ModelRunner{Provider: ModelProvider(mc, key.Reveal(), lookup)}, nil
}

// ModelProvider is the curator model client for mc: AKF_MODEL_BASE_URL and
// AKF_MODEL_NAME override the configured endpoint and model, and
// curation.model.provider picks the wire protocol. The caller has checked
// that the model is enabled and resolved apiKey from its reference.
func ModelProvider(mc *config.ModelConfig, apiKey string, lookup func(string) string) model.Provider {
	base := mc.ModelBaseURL(lookup)
	name := lookup("AKF_MODEL_NAME")
	if name == "" {
		name = mc.Name
	}
	if mc.ModelProviderName() == config.ModelProviderAnthropic {
		return &model.Anthropic{BaseURL: base, APIKey: apiKey, Model: name, Effort: mc.ModelEffort(),
			AllowPersonalData: mc.AllowPersonalData, AllowedHosts: mc.AllowedHosts}
	}
	return &model.OpenAI{BaseURL: base, APIKey: apiKey, Model: name,
		AllowPersonalData: mc.AllowPersonalData, AllowedHosts: mc.AllowedHosts}
}

// NewReplay builds the release service an operator replay needs: the same
// index, ranking and policy as the gate, and no forge. It cannot publish.
func NewReplay(cfg config.Config, db *postgres.DB, lookup func(string) string) (*publication.Service, error) {
	knowledge, ranking, err := retrieval.NewIndex(db, lookup)
	if err != nil {
		return nil, fmt.Errorf("retrieval index: %w", err)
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

// releasePolicyDigest identifies the release policy of a workspace: its
// sources, extractor rules, data-access policy and lifecycle policy. The gate
// and an operator replay use one digest.
func releasePolicyDigest(cfg config.Config) (string, error) {
	raw, err := json.Marshal(struct {
		Sources    []config.Source
		Rules      []string
		DataAccess config.DataAccess
		Lifecycle  config.Lifecycle
	}{cfg.Sources, cfg.Curation.Rules, cfg.DataAccess, cfg.Lifecycle})
	if err != nil {
		return "", fmt.Errorf("release policy digest: %w", err)
	}
	return publication.Digest(raw), nil
}
