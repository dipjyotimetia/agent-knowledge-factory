// Package config loads process configuration. Secret values are read from the
// environment at startup. Files in Git hold references, never secret material.
//
// config is a leaf: it imports only the standard library, YAML and the leaf
// packages listed in imports_test.go, so reading configuration never links the
// database driver or a domain package. Domain policies are built from config
// in internal/runtime (runtime.LoadConfig, DataAccessPolicy, LifecyclePolicy,
// RetentionPolicy).
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/domain"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/secretref"
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
	"go.yaml.in/yaml/v3"
)

// Token binds a bearer credential to one workspace and one role.
// Token material is supplied through TokenEnv. An inline Token is accepted
// only in dev mode (AKF_DEV) and by tests that build a Token directly; Load
// rejects it otherwise so a secret never sits in a tracked config file.
type Token struct {
	Token       string `yaml:"token"`
	TokenEnv    string `yaml:"token_env"`
	ActorID     string `yaml:"actor_id"`
	WorkspaceID string `yaml:"workspace_id"`
	Role        string `yaml:"role"`
	// AuthzTags narrow this token. Empty means the workspace reader: tagged
	// objects on a source that does not enforce ACLs stay visible, and tagged
	// objects on a source that does enforce them stay hidden.
	AuthzTags []string `yaml:"authz_tags,omitempty"`
	// ExpiresAt and NotBefore optionally bound when the token is accepted
	// (RFC 3339). See identity.go.
	ExpiresAt string `yaml:"expires_at,omitempty"`
	NotBefore string `yaml:"not_before,omitempty"`
}

// Workspace is the configured knowledge boundary.
// KnowledgeOwner and KnowledgeRepo are the publisher's repository.
// A knowledge_repo value of "owner/repo" fills both when knowledge_owner is empty.
// DefaultBranch is the protected branch the publisher and the webhook observe.
//
// KnowledgeDir selects local mode instead (ADR 0027): the approved knowledge
// is a folder on disk, no GitHub App is needed and the curator opens no pull
// request. It cannot be combined with knowledge_owner or knowledge_repo; in
// local mode KnowledgeRepo reads "local".
type Workspace struct {
	ID             string `yaml:"workspace_id"`
	DisplayName    string `yaml:"display_name"`
	KnowledgeOwner string `yaml:"knowledge_owner"`
	KnowledgeRepo  string `yaml:"knowledge_repo"`
	KnowledgeRoot  string `yaml:"knowledge_root"`
	KnowledgeDir   string `yaml:"knowledge_dir,omitempty"`
	DefaultBranch  string `yaml:"default_branch"`
	RetentionDays  int    `yaml:"retention_days"`
}

// Source is a read-only evidence source. CredentialRef is an env reference,
// never the secret itself.
//
// source connectors fields: Mode is "pinned" (default) or "tracked". A GitHub source sets
// exactly one of PinSHA (pinned) and TrackedRef (tracked). Classification is
// operator configuration and is never inferred from content.
// WorkspaceShareable defaults to false: a source is searchable by agents only
// when an operator sets it. A provider without a reliable permission API
// (Notion, Slack) also needs ShareableUntil, an RFC 3339 attestation expiry.
// The new fields are omitted from the policy digest while unset.
type Source struct {
	ID             string            `yaml:"id"`
	Provider       string            `yaml:"provider"`
	Owner          string            `yaml:"owner"`
	Repo           string            `yaml:"repo"`
	PinSHA         string            `yaml:"pin_sha"`
	CredentialRef  string            `yaml:"credential_ref"`
	AllowHosts     []string          `yaml:"allow_hosts"`
	BaseURL        string            `yaml:"base_url"`
	Channel        string            `yaml:"channel"`
	AllowPaths     []string          `yaml:"allow_paths"`
	Paths          []string          `yaml:"paths"`
	Classification map[string]string `yaml:"classification"`

	Mode               string `yaml:"mode" json:",omitempty"`
	TrackedRef         string `yaml:"tracked_ref" json:",omitempty"`
	WorkspaceShareable bool   `yaml:"workspace_shareable" json:",omitempty"`
	ShareableUntil     string `yaml:"shareable_until" json:",omitempty"`
	PermissionTTL      string `yaml:"permission_ttl" json:",omitempty"`
	PollInterval       string `yaml:"poll_interval" json:",omitempty"`
	MaxBytes           int    `yaml:"max_bytes" json:",omitempty"`
	MaxRequests        int    `yaml:"max_requests" json:",omitempty"`
	MaxChanges         int    `yaml:"max_changes" json:",omitempty"`
	OverlapSeconds     int    `yaml:"overlap_seconds" json:",omitempty"`
	// WebhookSecretRef is env:NAME or oauth:NAME for the HMAC secret of
	// POST /v1/sources/{id}/events. Empty disables the webhook. The secret
	// is never stored.
	WebhookSecretRef string `yaml:"webhook_secret_ref,omitempty" json:",omitempty"`
	// SharePoint. TenantID and ClientID are not secrets. The client secret or
	// certificate PEM is credential_ref. Auth is client_secret or certificate.
	// SiteID is the Graph site id, or set SiteHost and SitePath instead.
	// DriveIDs, when set, limit document libraries.
	TenantID string   `yaml:"tenant_id,omitempty" json:",omitempty"`
	ClientID string   `yaml:"client_id,omitempty" json:",omitempty"`
	SiteID   string   `yaml:"site_id,omitempty" json:",omitempty"`
	SiteHost string   `yaml:"site_host,omitempty" json:",omitempty"`
	SitePath string   `yaml:"site_path,omitempty" json:",omitempty"`
	DriveIDs []string `yaml:"drive_ids,omitempty" json:",omitempty"`
	Auth     string   `yaml:"auth,omitempty" json:",omitempty"`
	// ACL is "workspace" (default) or "mapped". See source_acl.go. A tagged
	// object is visible only to a caller whose tags overlap.
	ACL string `yaml:"acl,omitempty" json:",omitempty"`
	// DefaultAuthzTags restrict every object of a GitHub, Notion or Slack
	// source to callers that present an overlapping tag. See source_acl.go.
	DefaultAuthzTags []string `yaml:"default_authz_tags,omitempty" json:",omitempty"`
}

// Source limits. They bound a single sync run and cannot be raised by config.
const (
	SourceDefaultMaxBytes    = 1 << 20
	SourceHardMaxBytes       = 2 << 20
	SourceDefaultMaxRequests = 200
	SourceHardMaxRequests    = 2000
	SourceDefaultMaxChanges  = 500
	SourceHardMaxChanges     = 5000
	SourceDefaultOverlap     = 300
	SourceDefaultTTL         = 24 * time.Hour
	SourceMinTTL             = time.Minute
	SourceMaxTTL             = 7 * 24 * time.Hour
	SourceDefaultPoll        = 15 * time.Minute
	SourceMinPoll            = time.Minute
)

var sourceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)

var (
	sharePointID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,80}$`)
	sharePointSite  = regexp.MustCompile(`^[A-Za-z0-9.,_-]{1,240}$`)
	sharePointHost  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,200}$`)
	sharePointDrive = regexp.MustCompile(`^[A-Za-z0-9!._-]{1,200}$`)
)

// SourceMode returns the effective mode.
func (s Source) SourceMode() string {
	if s.Mode == "" {
		return "pinned"
	}
	return s.Mode
}

// TTL is how long a successful permission check stays valid.
func (s Source) TTL() time.Duration {
	if d, err := time.ParseDuration(s.PermissionTTL); err == nil && d >= SourceMinTTL && d <= SourceMaxTTL {
		return d
	}
	return SourceDefaultTTL
}

// Poll is the scheduled sync interval.
func (s Source) Poll() time.Duration {
	if d, err := time.ParseDuration(s.PollInterval); err == nil && d >= SourceMinPoll {
		return d
	}
	return SourceDefaultPoll
}

// ByteLimit is the per-response and per-snapshot cap.
func (s Source) ByteLimit() int {
	return clampDefault(s.MaxBytes, SourceDefaultMaxBytes, SourceHardMaxBytes)
}

// RequestLimit is the HTTP request budget of one sync run.
func (s Source) RequestLimit() int {
	return clampDefault(s.MaxRequests, SourceDefaultMaxRequests, SourceHardMaxRequests)
}

// ChangeLimit is the most changes one sync run records.
func (s Source) ChangeLimit() int {
	return clampDefault(s.MaxChanges, SourceDefaultMaxChanges, SourceHardMaxChanges)
}

// Overlap is the Slack re-read window.
func (s Source) Overlap() int {
	if s.OverlapSeconds > 0 && s.OverlapSeconds <= 86400 {
		return s.OverlapSeconds
	}
	return SourceDefaultOverlap
}

// ShareableExpiry parses ShareableUntil. The zero time means no expiry.
func (s Source) ShareableExpiry() (time.Time, error) {
	if s.ShareableUntil == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339, s.ShareableUntil)
}

func clampDefault(v, def, hard int) int {
	switch {
	case v <= 0:
		return def
	case v > hard:
		return hard
	}
	return v
}

// Validate checks the source connectors source fields. It is lenient about pinned sources
// that predate source connectors so an existing configuration keeps loading.
func (s Source) Validate() error {
	if s.ID != "" && !sourceIDPattern.MatchString(s.ID) {
		return fmt.Errorf("source id %q is not a stable lowercase identifier", s.ID)
	}
	mode := s.SourceMode()
	if mode != "pinned" && mode != "tracked" {
		return fmt.Errorf("source %s: mode must be pinned or tracked", s.ID)
	}
	if s.Provider == "" || s.Provider == "github" {
		if s.PinSHA != "" && s.TrackedRef != "" {
			return fmt.Errorf("source %s: set pin_sha or tracked_ref, not both", s.ID)
		}
		if mode == "tracked" && s.TrackedRef == "" {
			return fmt.Errorf("source %s: tracked mode needs tracked_ref", s.ID)
		}
		if mode == "pinned" && s.TrackedRef != "" {
			return fmt.Errorf("source %s: tracked_ref needs mode tracked", s.ID)
		}
		if s.TrackedRef != "" && (strings.Contains(s.TrackedRef, "..") || strings.ContainsAny(s.TrackedRef, " \t\\") || strings.HasPrefix(s.TrackedRef, "/")) {
			return fmt.Errorf("source %s: invalid tracked_ref", s.ID)
		}
	} else if s.TrackedRef != "" || s.PinSHA != "" {
		return fmt.Errorf("source %s: pin_sha and tracked_ref apply to github only", s.ID)
	}
	if s.CredentialRef != "" {
		if _, err := akfsource.ParseSecretRef(s.CredentialRef); err != nil {
			return fmt.Errorf("source %s: credential_ref must be env:NAME or oauth:NAME", s.ID)
		}
	}
	if strings.Contains(s.BaseURL, "@") {
		return fmt.Errorf("source %s: base_url must not carry credentials", s.ID)
	}
	if s.PermissionTTL != "" {
		if d, err := time.ParseDuration(s.PermissionTTL); err != nil || d < SourceMinTTL || d > SourceMaxTTL {
			return fmt.Errorf("source %s: permission_ttl must be between 1m and 168h", s.ID)
		}
	}
	if s.PollInterval != "" {
		if d, err := time.ParseDuration(s.PollInterval); err != nil || d < SourceMinPoll {
			return fmt.Errorf("source %s: poll_interval must be at least 1m", s.ID)
		}
	}
	if s.MaxBytes < 0 || s.MaxRequests < 0 || s.MaxChanges < 0 || s.OverlapSeconds < 0 {
		return fmt.Errorf("source %s: limits must not be negative", s.ID)
	}
	if _, err := s.ShareableExpiry(); err != nil {
		return fmt.Errorf("source %s: shareable_until must be RFC 3339", s.ID)
	}
	if s.WorkspaceShareable && (s.Provider == "notion" || s.Provider == "slack") && s.ShareableUntil == "" {
		return fmt.Errorf("source %s: %s has no permission API, so workspace_shareable needs an expiring attestation (shareable_until)", s.ID, s.Provider)
	}
	if err := s.validateACL(); err != nil {
		return err
	}
	if s.WebhookSecretRef != "" {
		if _, err := akfsource.ParseSecretRef(s.WebhookSecretRef); err != nil {
			return fmt.Errorf("source %s: webhook_secret_ref must be env:NAME or oauth:NAME", s.ID)
		}
	}
	if s.Provider == "sharepoint" {
		if err := s.validateSharePoint(); err != nil {
			return err
		}
	}
	return nil
}

func (s Source) validateSharePoint() error {
	if s.SourceMode() != "tracked" {
		return fmt.Errorf("source %s: sharepoint has no pinned fetch, set mode: tracked", s.ID)
	}
	if !sharePointID.MatchString(s.TenantID) || !sharePointID.MatchString(s.ClientID) {
		return fmt.Errorf("source %s: sharepoint needs a tenant_id and client_id", s.ID)
	}
	if s.SiteID == "" && (s.SiteHost == "" || s.SitePath == "") {
		return fmt.Errorf("source %s: sharepoint needs site_id or site_host and site_path", s.ID)
	}
	if s.SiteID != "" && !sharePointSite.MatchString(s.SiteID) {
		return fmt.Errorf("source %s: site_id has an unexpected shape", s.ID)
	}
	if s.SiteHost != "" && !sharePointHost.MatchString(s.SiteHost) {
		return fmt.Errorf("source %s: site_host has an unexpected shape", s.ID)
	}
	switch s.Auth {
	case "", "client_secret", "certificate":
	default:
		return fmt.Errorf("source %s: auth must be client_secret or certificate", s.ID)
	}
	if s.CredentialRef == "" {
		return fmt.Errorf("source %s: sharepoint needs credential_ref", s.ID)
	}
	for _, id := range s.DriveIDs {
		if !sharePointDrive.MatchString(id) {
			return fmt.Errorf("source %s: drive id has an unexpected shape", s.ID)
		}
	}
	return nil
}

// Extractor is an explicit deterministic contract extractor. It is data, so a
// second domain needs configuration, not code. No extractor is built in or
// enabled by default.
type Extractor struct {
	ID                 string `yaml:"id" json:"id"`
	EvidencePathSuffix string `yaml:"evidence_path_suffix" json:"evidence_path_suffix"`
	EvidencePattern    string `yaml:"evidence_pattern" json:"evidence_pattern"`
	KnowledgePattern   string `yaml:"knowledge_pattern" json:"knowledge_pattern"`
	SchemaPathSuffix   string `yaml:"schema_path_suffix" json:"schema_path_suffix"`
	SkillSlug          string `yaml:"skill_slug" json:"skill_slug"`
	SkillDescription   string `yaml:"skill_description" json:"skill_description"`
}

// ModelConfig is the explicit opt-in for a model provider. Nothing leaves the
// process unless Enabled and AllowDataTransfer are both true. The API key is
// read through CredentialRef (default env:AKF_MODEL_API_KEY) and is never
// stored in this file.
type ModelConfig struct {
	Enabled           bool   `yaml:"enabled" json:"enabled"`
	AllowDataTransfer bool   `yaml:"allow_data_transfer" json:"allow_data_transfer"`
	BaseURL           string `yaml:"base_url" json:"base_url"`
	Name              string `yaml:"name" json:"name"`
	// CredentialRef names the API key: env:NAME or file:/absolute/path.
	// Empty means DefaultModelKeyRef.
	CredentialRef string `yaml:"credential_ref" json:"credential_ref,omitempty"`
	// AllowPersonalData lets text that policy.FindPII matches reach the
	// provider. Off by default: the curator masks it and the client refuses a
	// prompt that still holds it. See internal/config/privacy.go.
	AllowPersonalData bool `yaml:"allow_personal_data" json:",omitempty"`
	// AllowedHosts pins the provider host. When set, a base URL whose host is
	// not listed stops the process at startup and is refused per request.
	AllowedHosts []string `yaml:"allowed_hosts" json:",omitempty"`
	// Provider selects the wire protocol: ModelProviderOpenAI (any Chat
	// Completions endpoint, the default) or ModelProviderAnthropic (the Claude
	// Messages API, with effort and prompt caching).
	Provider string `yaml:"provider" json:",omitempty"`
	// Effort is the Claude effort level (low, medium, high, xhigh, max). It
	// controls how deeply the model works, in place of prompt wording. Empty
	// means DefaultModelEffort. Only the anthropic provider accepts it.
	Effort string `yaml:"effort" json:",omitempty"`
}

// Model providers.
const (
	ModelProviderOpenAI    = "openai"
	ModelProviderAnthropic = "anthropic"
)

// DefaultModelEffort is the effort the curator asks for when none is set.
// Curation decides what becomes knowledge, so it is intelligence-sensitive
// work; a lower level is an operator's cost choice.
const DefaultModelEffort = "high"

// ModelProviderName returns the configured provider, ModelProviderOpenAI when
// unset.
func (m *ModelConfig) ModelProviderName() string {
	if m == nil || m.Provider == "" {
		return ModelProviderOpenAI
	}
	return m.Provider
}

// ModelEffort returns the effort level the anthropic provider sends.
func (m *ModelConfig) ModelEffort() string {
	if m == nil || m.Effort == "" {
		return DefaultModelEffort
	}
	return m.Effort
}

func (m *ModelConfig) validate() error {
	if m == nil {
		return nil
	}
	switch m.Provider {
	case "", ModelProviderOpenAI:
		if m.Effort != "" {
			return errors.New("curation.model.effort applies only to provider anthropic")
		}
	case ModelProviderAnthropic:
		switch m.Effort {
		case "", "low", "medium", "high", "xhigh", "max":
		default:
			return errors.New("curation.model.effort must be one of low, medium, high, xhigh, max")
		}
	default:
		return errors.New("curation.model.provider must be openai or anthropic")
	}
	return nil
}

// DefaultModelKeyRef is the model API key reference when
// curation.model.credential_ref is unset.
const DefaultModelKeyRef = "env:AKF_MODEL_API_KEY"

func modelKeySchemes() []string { return []string{secretref.SchemeEnv, secretref.SchemeFile} }

// ModelCredentialRef is the reference the model API key is read from. m may
// be nil.
func (m *ModelConfig) ModelCredentialRef() string {
	if m == nil || m.CredentialRef == "" {
		return DefaultModelKeyRef
	}
	return m.CredentialRef
}

// ModelAPIKey resolves the model API key through internal/secretref. It is the
// one place the worker's curator and the live replay runner read the key. m
// may be nil; the default reference is used then. An unset or empty key is an
// error that names the reference, never the value.
func (m *ModelConfig) ModelAPIKey(lookup Lookup) (secretref.Secret, error) {
	return secretref.Resolve(m.ModelCredentialRef(), lookup, modelKeySchemes()...)
}

// Curation names the deterministic rules and the budgets the worker enforces.
// the agentic curator fields are omitted from the policy digest while unset, so an
// upgrade does not orphan queued attempts.
type Curation struct {
	Rules             []string `yaml:"rules"`
	MaxModelCalls     int      `yaml:"max_model_calls"`
	MaxSourceFetches  int      `yaml:"max_source_fetches"`
	MaxTokens         int      `yaml:"max_tokens"`
	CasesPath         string   `yaml:"cases"`
	MaxInvestigations int      `yaml:"max_investigations"`
	ReviewReminder    string   `yaml:"review_reminder"`
	ReviewExpiry      string   `yaml:"review_expiry"`

	// RetrievalCasesPath is the labelled retrieval benchmark the release gate
	// runs on the candidate and the baseline (section retrieval). Optional.
	RetrievalCasesPath string `yaml:"retrieval_cases" json:",omitempty"`
	// NonCriticalRegressionBudget is how many non-critical golden cases
	// (cases) may move from pass to fail in one release before the gate
	// rejects it. Default 0: any regression blocks.
	NonCriticalRegressionBudget int `yaml:"non_critical_regression_budget" json:",omitempty"`

	MaxToolSteps     int          `yaml:"max_tool_steps" json:",omitempty"`
	MaxWallTime      string       `yaml:"max_wall_time" json:",omitempty"`
	MaxEvidenceBytes int          `yaml:"max_evidence_bytes" json:",omitempty"`
	MaxOutputTokens  int          `yaml:"max_output_tokens" json:",omitempty"`
	AllowedPaths     []string     `yaml:"allowed_paths" json:",omitempty"`
	Extractors       []Extractor  `yaml:"extractors" json:",omitempty"`
	Model            *ModelConfig `yaml:"model" json:",omitempty"`
}

// Limits returns the configured budgets. An unset call or token limit is
// returned as zero, so the curator's own default applies (curator.Budget
// Normalize); config is a leaf package and does not repeat those numbers. The
// fetch limit also bounds a source sync, so it keeps its default of 20 here.
func (c Curation) Limits() (calls, fetches, tokens int) {
	calls, fetches, tokens = max(c.MaxModelCalls, 0), c.MaxSourceFetches, max(c.MaxTokens, 0)
	if fetches <= 0 {
		fetches = 20
	}
	return calls, fetches, tokens
}

// WallTime parses max_wall_time. Zero means the default.
func (c Curation) WallTime() (time.Duration, error) {
	if c.MaxWallTime == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(c.MaxWallTime)
	if err != nil || d < time.Second || d > 10*time.Minute {
		return 0, errors.New("curation max_wall_time must be a duration between 1s and 10m")
	}
	return d, nil
}

// Validate checks the agentic curator settings. It does not compile extractor patterns.
// The curator does that when the worker starts.
func (c Curation) Validate() error {
	if _, err := c.WallTime(); err != nil {
		return err
	}
	for _, v := range []int{c.MaxModelCalls, c.MaxSourceFetches, c.MaxTokens, c.MaxToolSteps, c.MaxEvidenceBytes, c.MaxOutputTokens, c.NonCriticalRegressionBudget} {
		if v < 0 {
			return errors.New("curation limits must not be negative")
		}
	}
	if err := c.Model.validate(); err != nil {
		return err
	}
	if c.Model != nil && c.Model.CredentialRef != "" {
		if secretref.Validate(c.Model.CredentialRef, modelKeySchemes()...) != nil {
			return errors.New("curation.model.credential_ref must be env:NAME or file:/absolute/path")
		}
	}
	for _, prefix := range c.AllowedPaths {
		if prefix == "" || strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "..") || strings.HasPrefix(prefix, ".") {
			return errors.New("curation allowed_paths entries must be clean relative prefixes")
		}
	}
	return nil
}

// ReviewWindows returns the review reminder and parking deadlines.
func (c Curation) ReviewWindows() (time.Duration, time.Duration, error) {
	reminder, expiry := 7*24*time.Hour, 30*24*time.Hour
	var err error
	if c.ReviewReminder != "" {
		reminder, err = time.ParseDuration(c.ReviewReminder)
		if err != nil {
			return 0, 0, err
		}
	}
	if c.ReviewExpiry != "" {
		expiry, err = time.ParseDuration(c.ReviewExpiry)
		if err != nil {
			return 0, 0, err
		}
	}
	if reminder <= 0 || expiry <= reminder || c.MaxInvestigations < 0 {
		return 0, 0, errors.New("invalid investigation limits or review windows")
	}
	return reminder, expiry, nil
}

// Stdio binds the local MCP connection to an optional stable actor.
type Stdio struct {
	ActorID string `yaml:"actor_id"`
}

// Traces configures the trusted local import identity and workspace run owners.
type Traces struct {
	OperatorActorID string            `yaml:"operator_actor_id"`
	RunOwners       map[string]string `yaml:"run_owners"`
}

// Experience configures experience ingestion. Ingestion is off unless
// Enabled is set. Zero values select the documented defaults.
type Experience struct {
	Enabled             bool   `yaml:"enabled"`
	MaxBatchBytes       int    `yaml:"max_batch_bytes"`
	MaxEventsPerBatch   int    `yaml:"max_events_per_batch"`
	AllowCorrectionText bool   `yaml:"allow_correction_text"`
	RateEventsPerMinute int    `yaml:"rate_events_per_minute"`
	MaxEventsPerRun     int    `yaml:"max_events_per_run"`
	ClockSkew           string `yaml:"clock_skew"`
	// RetentionDays bounds sanitised content. Zero uses the workspace retention.
	RetentionDays int `yaml:"retention_days"`
	// ReceiptRetentionDays bounds the content-free receipts. Zero means twice
	// the content retention.
	ReceiptRetentionDays int `yaml:"receipt_retention_days"`
}

// Validate rejects negative values and an unparsable clock skew.
func (e Experience) Validate() error {
	for _, v := range []int{e.MaxBatchBytes, e.MaxEventsPerBatch, e.RateEventsPerMinute, e.MaxEventsPerRun, e.RetentionDays, e.ReceiptRetentionDays} {
		if v < 0 {
			return errors.New("experience limits must not be negative")
		}
	}
	if e.ClockSkew != "" {
		d, err := time.ParseDuration(e.ClockSkew)
		if err != nil || d < 0 || d > time.Hour {
			return errors.New("experience clock_skew must be a duration between 0 and 1h")
		}
	}
	return nil
}

// DataAccess configures data-access contracts data-access contract policy. Every field is
// optional. A built-in provider's tools and permissions cannot be changed
// here: only the "other" provider takes operator-defined, read-only tools.
type DataAccess struct {
	// ReviewGrace is how long after a contract's review_due it is still served
	// with a warning (24h to 8760h, default 2160h).
	ReviewGrace string `yaml:"review_grace" json:",omitempty"`
	// Tools registers logical tools for the "other" provider.
	Tools []DataAccessTool `yaml:"tools" json:",omitempty"`
}

// DataAccessTool is one operator-defined read-only logical tool. Permissions
// must end in -read or -query.
type DataAccessTool struct {
	Name        string   `yaml:"name"`
	Permissions []string `yaml:"permissions"`
}

// Grace returns the configured review grace, or zero for the default. Load
// rejects a value outside 24h to 8760h. The data-access contract policy itself
// is built by runtime.DataAccessPolicy, which also checks Tools.
func (d DataAccess) Grace() (time.Duration, error) {
	if d.ReviewGrace == "" {
		return 0, nil
	}
	grace, err := time.ParseDuration(d.ReviewGrace)
	if err != nil || grace < 24*time.Hour || grace > 8760*time.Hour {
		return 0, errors.New("data_access.review_grace must be between 24h and 8760h")
	}
	return grace, nil
}

// Lifecycle configures knowledge lifecycle, authority and conflict
// resolution. Every field is optional. Without this section completeness
// findings for new items are warnings, no source carries authority and every
// conflict is escalated to its owner. Authority is configured here and in the
// source registry. It is never read from a document and never set by a model.
type Lifecycle struct {
	// DefaultOwner and Owners attribute items that do not name an owner.
	DefaultOwner string           `yaml:"default_owner" json:",omitempty"`
	Owners       []LifecycleOwner `yaml:"owners" json:",omitempty"`
	// ReviewLead is how long before review_due a review task opens (default 336h).
	ReviewLead string `yaml:"review_lead" json:",omitempty"`
	// CriticalTypes lists item or concept types whose stale guidance is denied.
	// A data-access page is always critical.
	CriticalTypes []string `yaml:"critical_types" json:",omitempty"`
	// CriticalGrace is how long past review_due critical guidance is served
	// (default 0).
	CriticalGrace string `yaml:"critical_grace" json:",omitempty"`
	// OrdinaryMaxOverdue bounds the warning period of ordinary guidance
	// (default 8760h): stale guidance is never permanent.
	OrdinaryMaxOverdue string                   `yaml:"ordinary_max_overdue" json:",omitempty"`
	ClaimPatterns      []LifecycleClaimPattern  `yaml:"claim_patterns" json:",omitempty"`
	Authority          []LifecycleAuthorityRule `yaml:"authority" json:",omitempty"`
	// StructuredClaims extracts numeric limits, status and enum values, owners,
	// versions and must/never rules in addition to claim_patterns.
	StructuredClaims bool `yaml:"structured_claims" json:",omitempty"`
	// GraphStopEntities lists entity names that make no shares-entity edge in
	// the knowledge graph (ADR 0024), such as a domain-wide "customer".
	GraphStopEntities []string `yaml:"graph_stop_entities" json:",omitempty"`
}

// LifecycleOwner maps a path prefix to an owner.
type LifecycleOwner struct {
	Prefix string `yaml:"prefix" json:"prefix"`
	Owner  string `yaml:"owner" json:"owner"`
}

// Set reports whether any lifecycle field is configured.
func (l Lifecycle) Set() bool {
	return l.DefaultOwner != "" || len(l.Owners) > 0 || l.ReviewLead != "" || len(l.CriticalTypes) > 0 || l.CriticalGrace != "" ||
		l.OrdinaryMaxOverdue != "" || len(l.ClaimPatterns) > 0 || len(l.Authority) > 0 || l.StructuredClaims ||
		len(l.GraphStopEntities) > 0
}

// LifecycleClaimPattern is one operator-defined claim extraction pattern. It
// mirrors lifecycle.ClaimPattern field for field, with the same YAML and JSON
// names, so the release policy digest does not depend on which type holds it.
type LifecycleClaimPattern struct {
	ID        string `json:"id" yaml:"id"`
	Predicate string `json:"predicate" yaml:"predicate"`
	Pattern   string `json:"pattern" yaml:"pattern"`
	// Domain restricts the pattern to items of this domain. Empty means any.
	Domain  string `json:"domain,omitempty" yaml:"domain"`
	Subject string `json:"subject,omitempty" yaml:"subject"`
	// Normalize is exact (default), lower or upper.
	Normalize string `json:"normalize,omitempty" yaml:"normalize"`
}

// LifecycleAuthorityRule gives claims from the listed sources precedence for a
// domain and predicate. It mirrors lifecycle.AuthorityRule.
type LifecycleAuthorityRule struct {
	ID         string   `json:"id" yaml:"id"`
	Domain     string   `json:"domain" yaml:"domain"`
	Predicate  string   `json:"predicate" yaml:"predicate"`
	Sources    []string `json:"sources" yaml:"sources"`
	Precedence int      `json:"precedence" yaml:"precedence"`
}

// LifecycleWindows holds the parsed lifecycle durations. A zero field means
// the lifecycle default.
type LifecycleWindows struct {
	ReviewLead         time.Duration
	CriticalGrace      time.Duration
	OrdinaryMaxOverdue time.Duration
}

// Windows parses and bounds the lifecycle durations. Load rejects a section
// whose durations do not parse. The rest of the policy (patterns, authority
// rules, owners) is validated by runtime.LifecyclePolicy, which builds the
// lifecycle.Policy.
func (l Lifecycle) Windows() (LifecycleWindows, error) {
	var w LifecycleWindows
	for _, field := range []struct {
		name string
		raw  string
		dst  *time.Duration
		min  time.Duration
		zero bool
	}{
		{"review_lead", l.ReviewLead, &w.ReviewLead, 24 * time.Hour, false},
		{"critical_grace", l.CriticalGrace, &w.CriticalGrace, 0, true},
		{"ordinary_max_overdue", l.OrdinaryMaxOverdue, &w.OrdinaryMaxOverdue, 24 * time.Hour, false},
	} {
		if field.raw == "" {
			continue
		}
		d, err := time.ParseDuration(field.raw)
		if err != nil || d < field.min || d > 8760*3*time.Hour || (d == 0 && !field.zero) {
			return LifecycleWindows{}, fmt.Errorf("lifecycle.%s must be a duration of at least %s and at most 26280h", field.name, field.min)
		}
		*field.dst = d
	}
	return w, nil
}

// Feedback configures feedback classification. The deterministic rules
// always run. The optional model classifier is off unless ModelClassifier is
// set, and it also needs curation.model to be enabled with allow_data_transfer,
// because it sends sanitised feedback text to the configured provider.
type Feedback struct {
	ModelClassifier bool `yaml:"model_classifier"`
	// ModelMaxCalls lowers the per-pass provider call ceiling (at most 16).
	ModelMaxCalls int `yaml:"model_max_calls"`
}

// FeedbackMaxModelCalls is the hard ceiling on provider calls in one pass.
const FeedbackMaxModelCalls = 16

// Validate rejects an out-of-range call limit.
func (f Feedback) Validate() error {
	if f.ModelMaxCalls < 0 || f.ModelMaxCalls > FeedbackMaxModelCalls {
		return fmt.Errorf("feedback model_max_calls must be between 0 and %d", FeedbackMaxModelCalls)
	}
	return nil
}

// Learning configures learning discovery proactive gap discovery. Discovery is off unless
// DiscoveryEnabled is set and requires experience ingestion. Zero values select
// the documented defaults. Quotas can be lowered, never raised past the ceiling.
type Learning struct {
	DiscoveryEnabled bool `yaml:"discovery_enabled"`
	// Interval is how often the worker evaluates the experience stream.
	Interval string `yaml:"interval"`
	// Window is the rolling evidence window.
	Window string `yaml:"window"`
	// Grace is how long a candidate outlives its newest signal and window.
	ExpiryGrace string `yaml:"expiry_grace"`
	// Threshold is the number of distinct failed runs with the same signature.
	Threshold int `yaml:"threshold"`
	// CorrectionThreshold is the number of distinct runs with a human
	// correction of the same scoped type.
	CorrectionThreshold int `yaml:"correction_threshold"`
	// MinDistinctActors is how many different actors must contribute.
	MinDistinctActors    int `yaml:"min_distinct_actors"`
	MaxCandidatesPerScan int `yaml:"max_candidates_per_scan"`
	MaxNewGapsPerDay     int `yaml:"max_new_gaps_per_day"`

	// Procedure mining is off by default. See procedure.go.
	ProcedureMiningEnabled bool            `yaml:"procedure_mining_enabled"`
	ProcedureMinRuns       int             `yaml:"procedure_min_runs"`
	ProcedureWindow        string          `yaml:"procedure_window"`
	ProcedureMaxPerDay     int             `yaml:"procedure_max_candidates_per_day"`
	ProcedureTools         []ProcedureTool `yaml:"procedure_tools"`
	// DriftCreatesGap sends eligible source-drift candidates (source connectors) through
	// the same candidate-to-gap outbox as the other kinds. Off by default: a
	// drift candidate is then a visible hypothesis that no one acts on
	// automatically.
	DriftCreatesGap bool `yaml:"drift_creates_gap"`
	// DriftRelevance compares a source change with each item that cites the
	// object: a change that only reformats it, or whose changed lines share
	// no distinctive token with the item, makes no drift candidate for that
	// item. Off by default. Anything the check cannot read stays relevant.
	DriftRelevance bool `yaml:"drift_relevance"`
}

// Learning defaults and hard ceilings.
const (
	LearningDefaultInterval      = 15 * time.Minute
	LearningDefaultWindow        = 7 * 24 * time.Hour
	LearningMaxWindow            = 30 * 24 * time.Hour
	LearningDefaultGrace         = 24 * time.Hour
	LearningDefaultThreshold     = 3
	LearningDefaultCorrections   = 2
	LearningMaxThreshold         = 100
	LearningMaxCandidatesPerScan = 100
	LearningMaxNewGapsPerDay     = 20
)

// Validate rejects values outside the documented bounds.
func (l Learning) Validate() error {
	for name, raw := range map[string]string{"interval": l.Interval, "window": l.Window, "expiry_grace": l.ExpiryGrace} {
		if raw == "" {
			continue
		}
		if _, err := time.ParseDuration(raw); err != nil {
			return fmt.Errorf("learning %s must be a duration", name)
		}
	}
	interval, window, grace := l.Intervals()
	if interval < time.Minute || interval > 24*time.Hour {
		return errors.New("learning interval must be between 1m and 24h")
	}
	if window < time.Hour || window > LearningMaxWindow {
		return errors.New("learning window must be between 1h and 720h")
	}
	if grace < 0 || grace > LearningMaxWindow {
		return errors.New("learning expiry_grace must be between 0 and 720h")
	}
	for name, v := range map[string]int{"threshold": l.Threshold, "correction_threshold": l.CorrectionThreshold} {
		if v != 0 && (v < 2 || v > LearningMaxThreshold) {
			return fmt.Errorf("learning %s must be between 2 and %d", name, LearningMaxThreshold)
		}
	}
	if l.MinDistinctActors < 0 || l.MinDistinctActors > LearningMaxThreshold {
		return errors.New("learning min_distinct_actors is out of range")
	}
	if l.MaxCandidatesPerScan < 0 || l.MaxCandidatesPerScan > LearningMaxCandidatesPerScan {
		return fmt.Errorf("learning max_candidates_per_scan must be at most %d", LearningMaxCandidatesPerScan)
	}
	if l.MaxNewGapsPerDay < 0 || l.MaxNewGapsPerDay > LearningMaxNewGapsPerDay {
		return fmt.Errorf("learning max_new_gaps_per_day must be at most %d", LearningMaxNewGapsPerDay)
	}
	return l.validateProcedure()
}

// Intervals returns the evaluation interval, rolling window and expiry grace
// with defaults applied. Call Validate first.
func (l Learning) Intervals() (interval, window, grace time.Duration) {
	parse := func(raw string, fallback time.Duration) time.Duration {
		if raw == "" {
			return fallback
		}
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fallback
		}
		return d
	}
	return parse(l.Interval, LearningDefaultInterval), parse(l.Window, LearningDefaultWindow), parse(l.ExpiryGrace, LearningDefaultGrace)
}

// Operator is the trusted local publication operator. It is configuration,
// never a request field or a bearer token, so a client credential cannot claim
// it. DatabaseURL connects as the akf_operator role. Prefer the environment
// variable AKF_OPERATOR_DATABASE_URL so the password stays out of the file.
type Operator struct {
	ActorID     string `yaml:"actor_id"`
	DatabaseURL string `yaml:"database_url"`
}

// Database is the pool and statement-timeout configuration.
type Database struct {
	MaxConns            int32         `yaml:"max_conns"`
	StatementTimeout    time.Duration `yaml:"statement_timeout"`
	StatementTimeoutSet bool          `yaml:"-"`
	// Preflight is AKF_DB_PREFLIGHT (file: database.preflight), off unless
	// set. When on, factoryd and factory-worker check the database baseline
	// (PostgreSQL 17 to 19, pgvector 0.8.7 or later, pg_trgm, the text-search
	// configuration, the runtime role and row-level security) and refuse to
	// start on a failure, and kfactory init checks it before and after it
	// migrates. A deployment profile (AKF_PROFILE) turns it on unless it is
	// set explicitly.
	Preflight bool `yaml:"preflight"`
}

// HTTP is the factoryd server timeout configuration.
type HTTP struct {
	ReadTimeout    time.Duration `yaml:"read_timeout"`
	RequestTimeout time.Duration `yaml:"request_timeout"`
	ShutdownBudget time.Duration `yaml:"shutdown_budget"`
}

type fileDatabase struct {
	MaxConns         int    `yaml:"max_conns"`
	StatementTimeout string `yaml:"statement_timeout"`
	Preflight        string `yaml:"preflight"`
}

type fileHTTP struct {
	ReadTimeout    string `yaml:"read_timeout"`
	RequestTimeout string `yaml:"request_timeout"`
	ShutdownBudget string `yaml:"shutdown_budget"`
}

// Publication is the workspace publication policy. Non-skill auto-merge is
// off unless AutoMergeNonSkill is set. Zero limits use the documented caps.
// AKF_AUTO_MERGE_KILL is not a field here: the process environment is the
// only kill switch, and it cannot turn the policy on.
type Publication struct {
	AutoMergeNonSkill bool `yaml:"auto_merge_non_skill"`
	AutoMergeMaxFiles int  `yaml:"auto_merge_max_files"`
	AutoMergeMaxBytes int  `yaml:"auto_merge_max_bytes"`
	// GitHub names where the publisher's GitHub App credentials live.
	GitHub PublicationGitHub `yaml:"github"`
}

// PublicationGitHub holds references to the knowledge repository's GitHub
// App credentials, never the credentials. GITHUB_APP_ID and
// GITHUB_APP_INSTALLATION_ID are identifiers and stay plain variables.
type PublicationGitHub struct {
	// PrivateKeyRef names the App's PEM private key: env:NAME or
	// file:/absolute/path. Empty means DefaultGitHubPrivateKeyRef.
	PrivateKeyRef string `yaml:"private_key_ref"`
}

// DefaultGitHubPrivateKeyRef is the GitHub App private key reference when
// publication.github.private_key_ref is unset.
const DefaultGitHubPrivateKeyRef = "env:GITHUB_APP_PRIVATE_KEY"

func githubKeySchemes() []string { return []string{secretref.SchemeEnv, secretref.SchemeFile} }

// PrivateKey resolves the GitHub App private key through internal/secretref.
// An unset or empty key is an error that names the reference.
func (g PublicationGitHub) PrivateKey(lookup Lookup) (secretref.Secret, error) {
	ref := g.PrivateKeyRef
	if ref == "" {
		ref = DefaultGitHubPrivateKeyRef
	}
	return secretref.Resolve(ref, lookup, githubKeySchemes()...)
}

// Validate rejects a blast-radius limit outside the hard cap and a malformed
// credential reference.
func (p Publication) Validate() error {
	if p.GitHub.PrivateKeyRef != "" && secretref.Validate(p.GitHub.PrivateKeyRef, githubKeySchemes()...) != nil {
		return errors.New("publication.github.private_key_ref must be env:NAME or file:/absolute/path")
	}
	if p.AutoMergeMaxFiles < 0 || p.AutoMergeMaxFiles > 20 {
		return errors.New("publication auto_merge_max_files must be from 0 to 20")
	}
	if p.AutoMergeMaxBytes < 0 || p.AutoMergeMaxBytes > 64<<10 {
		return errors.New("publication auto_merge_max_bytes must be from 0 to 65536")
	}
	return nil
}

// Switches are the process switches that are set only in the environment.
// Load resolves them once, so every process reads the same values.
type Switches struct {
	// PauseIntake is AKF_PAUSE_INTAKE: no new investigation is started and
	// the intake schedules (curation drain, sources, discovery) are paused.
	PauseIntake bool
	// AutoMergeKill is AKF_AUTO_MERGE_KILL, the non-skill auto-merge kill
	// switch. It can only turn auto-merge off.
	AutoMergeKill bool
	// MigrateOnStart is AKF_MIGRATE_ON_START, on unless set to a false value:
	// factoryd migrates through the installer role at start.
	MigrateOnStart bool
	// CurationInterval is CURATION_INTERVAL, the curation drain schedule
	// interval. Default 24h.
	CurationInterval time.Duration
}

// DefaultCurationInterval is the curation drain interval when
// CURATION_INTERVAL is unset.
const DefaultCurationInterval = 24 * time.Hour

func resolveSwitches(lookup Lookup) (Switches, error) {
	var sw Switches
	var err error
	if sw.PauseIntake, err = ParseSwitch("AKF_PAUSE_INTAKE", lookup("AKF_PAUSE_INTAKE"), false); err != nil {
		return Switches{}, err
	}
	if sw.AutoMergeKill, err = ParseSwitch("AKF_AUTO_MERGE_KILL", lookup("AKF_AUTO_MERGE_KILL"), false); err != nil {
		return Switches{}, err
	}
	if sw.MigrateOnStart, err = ParseSwitch("AKF_MIGRATE_ON_START", lookup("AKF_MIGRATE_ON_START"), true); err != nil {
		return Switches{}, err
	}
	sw.CurationInterval = DefaultCurationInterval
	if raw := strings.TrimSpace(lookup("CURATION_INTERVAL")); raw != "" {
		every, err := time.ParseDuration(raw)
		if err != nil || every <= 0 {
			return Switches{}, errors.New("CURATION_INTERVAL must be a positive duration such as 1h")
		}
		sw.CurationInterval = every
	}
	return sw, nil
}

// Config is the resolved process configuration.
type Config struct {
	// Profile is the deployment profile (AKF_PROFILE): empty, retrieval or
	// factory. See profile.go.
	Profile              string
	HTTPAddr             string
	DatabaseURL          string
	InstallerDatabaseURL string
	Database             Database
	HTTP                 HTTP
	Dev                  bool
	Tokens               []Token
	Workspace            Workspace
	Sources              []Source
	Curation             Curation
	ConfigPath           string
	Stdio                Stdio
	Traces               Traces
	Experience           Experience
	Learning             Learning
	Feedback             Feedback
	DataAccess           DataAccess
	Lifecycle            Lifecycle
	Publication          Publication
	ExecutionReplay      ExecutionReplay
	Metrics              Metrics
	Embeddings           Embeddings
	Operator             Operator
	MCP                  MCP
	Identity             Identity
	Retention            Retention
	Audit                Audit
	Review               Review
	Notifications        Notifications
	Switches             Switches
	// Process and Temporal are the environment-only settings of factoryd and
	// factory-worker; Forge bounds the knowledge-repository client.
	Process  Process
	Temporal Temporal
	Forge    Forge
	Warnings []string
	// UnsetTokenEnvs names the token_env variables that were unset, so their
	// tokens were skipped. factoryd refuses to start with any outside AKF_DEV;
	// the worker and kfactory, which load the same file, only warn.
	UnsetTokenEnvs []string
}

type fileConfig struct {
	Profile              string          `yaml:"profile"`
	HTTPAddr             string          `yaml:"http_addr"`
	DatabaseURL          string          `yaml:"database_url"`
	InstallerDatabaseURL string          `yaml:"installer_database_url"`
	Database             fileDatabase    `yaml:"database"`
	HTTP                 fileHTTP        `yaml:"http"`
	Tokens               []Token         `yaml:"tokens"`
	DevTokens            []Token         `yaml:"dev_tokens"`
	Workspace            Workspace       `yaml:"workspace"`
	Sources              []Source        `yaml:"sources"`
	Curation             Curation        `yaml:"curation"`
	Stdio                Stdio           `yaml:"stdio"`
	Traces               Traces          `yaml:"traces"`
	Experience           Experience      `yaml:"experience"`
	Learning             Learning        `yaml:"learning"`
	Feedback             Feedback        `yaml:"feedback"`
	DataAccess           DataAccess      `yaml:"data_access"`
	Lifecycle            Lifecycle       `yaml:"lifecycle"`
	Publication          Publication     `yaml:"publication"`
	ExecutionReplay      ExecutionReplay `yaml:"execution_replay"`
	Metrics              Metrics         `yaml:"metrics"`
	Embeddings           Embeddings      `yaml:"embeddings"`
	Operator             Operator        `yaml:"operator"`
	MCP                  MCP             `yaml:"mcp"`
	Identity             Identity        `yaml:"identity"`
	Retention            Retention       `yaml:"retention"`
	Audit                Audit           `yaml:"audit"`
	Review               Review          `yaml:"review"`
	Notifications        Notifications   `yaml:"notifications"`
}

// portAddr turns the PORT variable that Cloud Run, Knative and similar
// platforms inject into a listen address. An empty value gives "".
func portAddr(port string) string {
	if port == "" {
		return ""
	}
	return ":" + port
}

// Lookup reads an environment variable. Tests replace it.
type Lookup func(string) string

func resolveDatabase(file fileDatabase, lookup Lookup, preflightDefault bool) (Database, error) {
	out := Database{MaxConns: 8}
	raw := lookup("AKF_DB_MAX_CONNS")
	if raw == "" && file.MaxConns != 0 {
		raw = strconv.Itoa(file.MaxConns)
	}
	if raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 2 || n > 200 {
			return Database{}, errors.New("database max_conns must be from 2 to 200")
		}
		out.MaxConns = int32(n) // #nosec G109 -- n is validated to be between 2 and 200
	}
	timeout := lookup("AKF_DB_STATEMENT_TIMEOUT")
	if timeout == "" {
		timeout = file.StatementTimeout
	}
	if timeout != "" {
		d, err := time.ParseDuration(timeout)
		if err != nil || d < 0 {
			return Database{}, errors.New("database statement_timeout must be a duration of 0 or more")
		}
		out.StatementTimeout = d
		out.StatementTimeoutSet = true
	}
	preflight, err := ParseSwitch("AKF_DB_PREFLIGHT", firstNonEmpty(lookup("AKF_DB_PREFLIGHT"), file.Preflight), preflightDefault)
	if err != nil {
		return Database{}, err
	}
	out.Preflight = preflight
	return out, nil
}

func resolveHTTP(file fileHTTP, lookup Lookup) (HTTP, error) {
	read, err := resolveDuration("http read_timeout", firstNonEmpty(lookup("AKF_HTTP_READ_TIMEOUT"), file.ReadTimeout), 30*time.Second)
	if err != nil {
		return HTTP{}, err
	}
	request, err := resolveDuration("http request_timeout", firstNonEmpty(lookup("AKF_HTTP_REQUEST_TIMEOUT"), file.RequestTimeout), 30*time.Second)
	if err != nil {
		return HTTP{}, err
	}
	shutdown, err := resolveDuration("http shutdown_budget", firstNonEmpty(lookup("AKF_HTTP_SHUTDOWN_BUDGET"), file.ShutdownBudget), 0)
	if err != nil {
		return HTTP{}, err
	}
	if shutdown != 0 && shutdown < 3*time.Second {
		return HTTP{}, errors.New("http shutdown_budget must be zero (default) or at least 3s")
	}
	return HTTP{ReadTimeout: read, RequestTimeout: request, ShutdownBudget: shutdown}, nil
}

func resolveDuration(name, raw string, fallback time.Duration) (time.Duration, error) {
	if raw == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("%s must be a duration of 0 or more", name)
	}
	return d, nil
}

// WorkerStatementTimeout is the worker's statement timeout when none is
// configured. It is long enough for batched retention and promotion, and it
// still ends a runaway statement. Candidate staging, the one bulk path, opts
// out per call with postgres.WithStatementTimeout(ctx, 0).
const WorkerStatementTimeout = 5 * time.Minute

// ApplyWorkerDatabaseDefaults gives an unset statement timeout the worker
// default. An explicit value, including 0, is kept. factoryd keeps the 15s
// default applied by Load.
func (c *Config) ApplyWorkerDatabaseDefaults() {
	if !c.Database.StatementTimeoutSet {
		c.Database.StatementTimeout = WorkerStatementTimeout
	}
}

// readConfigSource returns the YAML config bytes: the file at path, or the
// inline AKF_CONFIG_YAML document for platforms that cannot mount a file
// (App Runner, ECS without a volume). Setting both is an error, so the source
// of a setting is never ambiguous. Neither gives nil.
func readConfigSource(path string, lookup Lookup) ([]byte, error) {
	inline := lookup("AKF_CONFIG_YAML")
	switch {
	case path != "" && inline != "":
		return nil, errors.New("set a config file or AKF_CONFIG_YAML, not both")
	case inline != "":
		return []byte(inline), nil
	case path != "":
		raw, err := os.ReadFile(path) // #nosec G304 -- path is the operator config file, not request input
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		return raw, nil
	default:
		return nil, nil
	}
}

// Load reads an optional YAML file and applies environment overrides.
// DevTokens are ignored unless AKF_DEV is 1, true, or yes.
//
// Load validates everything that needs no domain package. The data-access
// and lifecycle policies are built and checked by runtime.LoadConfig, which
// every process uses to load its configuration.
func Load(path string, lookup Lookup) (Config, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	var file fileConfig
	raw, err := readConfigSource(path, lookup)
	if err != nil {
		return Config{}, err
	}
	if raw != nil {
		// Unknown keys fail so a misspelled setting is not silently ignored.
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("parse config: %w", err)
		}
	}
	workspace, err := resolveWorkspace(file.Workspace, lookup)
	if err != nil {
		return Config{}, err
	}
	profile, err := resolveProfile(file.Profile, lookup)
	if err != nil {
		return Config{}, err
	}
	// A hosted profile turns the database preflight on unless it is set
	// explicitly.
	database, err := resolveDatabase(file.Database, lookup, profile != "")
	if err != nil {
		return Config{}, err
	}
	if !database.StatementTimeoutSet {
		database.StatementTimeout = 15 * time.Second
	}
	httpCfg, err := resolveHTTP(file.HTTP, lookup)
	if err != nil {
		return Config{}, err
	}
	embedCfg, err := file.Embeddings.Resolve(lookup)
	if err != nil {
		return Config{}, err
	}
	auditCfg, err := file.Audit.Resolve(lookup)
	if err != nil {
		return Config{}, err
	}
	switches, err := resolveSwitches(lookup)
	if err != nil {
		return Config{}, err
	}
	dev := Truthy(lookup("AKF_DEV"))
	process, err := resolveProcess(lookup, dev)
	if err != nil {
		return Config{}, err
	}
	temporal, err := resolveTemporal(lookup)
	if err != nil {
		return Config{}, err
	}
	forge, err := LoadForge(lookup)
	if err != nil {
		return Config{}, err
	}
	cfg := Config{
		Profile:              profile,
		Switches:             switches,
		Process:              process,
		Temporal:             temporal,
		Forge:                forge,
		HTTPAddr:             firstNonEmpty(lookup("AKF_HTTP_ADDR"), portAddr(lookup("PORT")), file.HTTPAddr, ":8080"),
		DatabaseURL:          firstNonEmpty(lookup("AKF_DATABASE_URL"), file.DatabaseURL),
		InstallerDatabaseURL: firstNonEmpty(lookup("AKF_INSTALLER_DATABASE_URL"), file.InstallerDatabaseURL),
		Database:             database,
		HTTP:                 httpCfg,
		Dev:                  dev,
		Workspace:            workspace,
		Sources:              file.Sources,
		Curation:             file.Curation,
		ConfigPath:           path,
		Stdio:                file.Stdio,
		Traces:               file.Traces,
		Experience:           file.Experience,
		Learning:             file.Learning,
		Feedback:             file.Feedback,
		DataAccess:           file.DataAccess,
		Lifecycle:            file.Lifecycle,
		Publication:          file.Publication,
		ExecutionReplay:      file.ExecutionReplay,
		Metrics:              file.Metrics,
		Embeddings:           embedCfg,
		MCP:                  file.MCP,
		Identity:             file.Identity,
		Retention:            file.Retention,
		Audit:                auditCfg,
		Review:               file.Review,
		Notifications:        file.Notifications,
	}
	cfg.resolveFilePaths(path)
	if err := cfg.MCP.HTTP.Validate(cfg.Dev, cfg.Workspace.ID); err != nil {
		return Config{}, err
	}
	if err := cfg.Identity.Validate(cfg.Dev, cfg.Workspace.ID); err != nil {
		return Config{}, err
	}
	if err := separateAudiences(cfg.Identity, cfg.MCP.HTTP); err != nil {
		return Config{}, err
	}
	if err := cfg.Feedback.Validate(); err != nil {
		return Config{}, err
	}
	if _, err := cfg.DataAccess.Grace(); err != nil {
		return Config{}, err
	}
	if _, err := cfg.Lifecycle.Windows(); err != nil {
		return Config{}, err
	}
	if err := cfg.ExecutionReplay.Validate(cfg.Curation.Model); err != nil {
		return Config{}, err
	}
	if err := cfg.Metrics.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.Review.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.Notifications.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.Experience.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.Learning.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.Curation.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.Publication.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.Retention.Validate(); err != nil {
		return Config{}, err
	}
	seen := map[string]bool{}
	for _, src := range cfg.Sources {
		if err := src.Validate(); err != nil {
			return Config{}, err
		}
		if src.ID != "" {
			if seen[src.ID] {
				return Config{}, fmt.Errorf("duplicate source id %q", src.ID)
			}
			seen[src.ID] = true
		}
	}
	if len(cfg.Lifecycle.Authority) > 0 {
		for _, rule := range cfg.Lifecycle.Authority {
			for _, id := range rule.Sources {
				if !seen[id] {
					return Config{}, fmt.Errorf("lifecycle authority rule %s names source %q, which is not configured", rule.ID, id)
				}
			}
		}
	}
	if cfg.Learning.DiscoveryEnabled && !cfg.Experience.Enabled {
		return Config{}, errors.New("learning discovery requires experience.enabled")
	}
	if cfg.Learning.ProcedureMiningEnabled && !cfg.Learning.DiscoveryEnabled {
		return Config{}, errors.New("learning procedure mining requires learning.discovery_enabled")
	}
	if (cfg.Stdio.ActorID != "" && !domain.ValidClientActorID(cfg.Stdio.ActorID)) ||
		(cfg.Traces.OperatorActorID != "" && !domain.ValidClientActorID(cfg.Traces.OperatorActorID)) {
		return Config{}, errors.New("invalid configured actor id")
	}
	for run, owner := range cfg.Traces.RunOwners {
		if len(run) == 0 || len(run) > 200 || !domain.ValidClientActorID(owner) {
			return Config{}, errors.New("invalid trace run owner binding")
		}
	}
	var warnings []string
	tokens, err := resolveTokens(file.Tokens, lookup, cfg.Dev, &warnings, &cfg.UnsetTokenEnvs)
	if err != nil {
		return Config{}, err
	}
	if cfg.Dev {
		devTokens, err := resolveTokens(file.DevTokens, lookup, true, &warnings, &cfg.UnsetTokenEnvs)
		if err != nil {
			return Config{}, err
		}
		tokens = append(tokens, devTokens...)
	}
	if err := sameWorkspace(workspace.ID, tokens); err != nil {
		return Config{}, err
	}
	var groupAgents []string
	if cfg.MCP.HTTP.Enabled {
		groupAgents = cfg.MCP.HTTP.Auth.GroupAgents
	}
	if err := cfg.Identity.checkGroupActorNamespace(tokens, cfg.MCP.HTTP.Auth.Principals, cfg.Stdio.ActorID, cfg.Traces.OperatorActorID, groupAgents...); err != nil {
		return Config{}, err
	}
	cfg.Tokens = tokens
	cfg.Warnings = warnings
	if err := cfg.validateEgress(lookup); err != nil {
		return Config{}, err
	}
	cfg.Operator = Operator{
		ActorID:     firstNonEmpty(lookup("AKF_OPERATOR_ID"), file.Operator.ActorID),
		DatabaseURL: firstNonEmpty(lookup("AKF_OPERATOR_DATABASE_URL"), file.Operator.DatabaseURL),
	}
	if err := cfg.validateOperator(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// sameWorkspace refuses a credential for a workspace this process does not
// serve. An empty process id is a test config and is not checked.
func sameWorkspace(bound string, tokens []Token) error {
	if bound == "" {
		return nil
	}
	if err := domain.ValidateWorkspaceID(bound); err != nil {
		return err
	}
	for _, token := range tokens {
		if token.WorkspaceID != bound {
			return fmt.Errorf("token workspace %q is not the process workspace %q", token.WorkspaceID, bound)
		}
	}
	return nil
}

func resolveTokens(in []Token, lookup Lookup, dev bool, warnings, unset *[]string) ([]Token, error) {
	out := make([]Token, 0, len(in))
	for _, token := range in {
		resolved := token
		if !dev && token.Token != "" && token.TokenEnv == "" {
			// A literal credential would live in a YAML file that is usually
			// tracked in Git. Outside dev, material comes only from the
			// environment.
			return nil, fmt.Errorf("token for %s/%s is set inline; use token_env, inline tokens are for AKF_DEV=1 only", token.WorkspaceID, token.Role)
		}
		if token.TokenEnv != "" {
			resolved.Token = lookup(token.TokenEnv)
			if resolved.Token == "" {
				*warnings = append(*warnings, fmt.Sprintf("token for %s/%s skipped: %s is unset", token.WorkspaceID, token.Role, token.TokenEnv))
				*unset = append(*unset, token.TokenEnv)
				continue
			}
		}
		if resolved.Token == "" {
			continue
		}
		switch resolved.Role {
		case "agent", "curator", "reviewer":
		default:
			return nil, fmt.Errorf("token role %q is not agent, curator, or reviewer", resolved.Role)
		}
		if !dev && len(resolved.Token) < 32 {
			return nil, fmt.Errorf("token for %s/%s is shorter than 32 bytes", resolved.WorkspaceID, resolved.Role)
		}
		if strings.Contains(resolved.Token, "\n") || strings.Contains(resolved.Token, "\x00") {
			return nil, fmt.Errorf("token for workspace %s contains a control character", resolved.WorkspaceID)
		}
		if err := akfsource.ValidateCallerTags(resolved.AuthzTags); err != nil {
			return nil, fmt.Errorf("token for %s/%s: %w", resolved.WorkspaceID, resolved.Role, err)
		}
		if err := checkTokenWindow(resolved, dev, warnings); err != nil {
			return nil, err
		}
		if resolved.Role == "agent" && resolved.ActorID == "" {
			// Gap reports and gap reads are keyed by actor: without one this
			// credential is refused with actor_required on those routes.
			*warnings = append(*warnings, fmt.Sprintf("agent token for %s has no actor_id: its gap reports and gap reads are refused (actor_required)", resolved.WorkspaceID))
		}
		out = append(out, resolved)
	}
	return out, nil
}

func resolveWorkspace(ws Workspace, lookup Lookup) (Workspace, error) {
	if id := lookup("AKF_WORKSPACE_ID"); id != "" {
		ws.ID = id
	}
	if owner := lookup("GITHUB_KNOWLEDGE_OWNER"); owner != "" {
		ws.KnowledgeOwner = owner
	}
	if repo := lookup("GITHUB_KNOWLEDGE_REPO"); repo != "" {
		ws.KnowledgeRepo = repo
	}
	if root := lookup("AKF_KNOWLEDGE_ROOT"); root != "" {
		ws.KnowledgeRoot = root
	}
	if branch := lookup("AKF_DEFAULT_BRANCH"); branch != "" {
		ws.DefaultBranch = branch
	}
	if dir := lookup("AKF_KNOWLEDGE_DIR"); dir != "" {
		ws.KnowledgeDir = dir
	}
	if ws.KnowledgeDir != "" {
		if ws.KnowledgeOwner != "" || (ws.KnowledgeRepo != "" && ws.KnowledgeRepo != LocalKnowledgeRepo) {
			return Workspace{}, errors.New("set workspace.knowledge_dir or workspace.knowledge_owner and knowledge_repo, not both")
		}
		ws.KnowledgeRepo = LocalKnowledgeRepo
	}
	if ws.KnowledgeOwner == "" {
		if owner, repo, ok := strings.Cut(ws.KnowledgeRepo, "/"); ok && owner != "" && repo != "" && !strings.Contains(repo, "/") {
			ws.KnowledgeOwner = owner
			ws.KnowledgeRepo = repo
		}
	}
	if ws.DefaultBranch == "" {
		ws.DefaultBranch = "main"
	}
	if err := validBranch(ws.DefaultBranch); err != nil {
		return Workspace{}, err
	}
	return ws, nil
}

// LocalKnowledgeRepo is the knowledge_repo a workspace in local mode records.
const LocalKnowledgeRepo = "local"

// Local reports whether the workspace publishes from a folder on disk.
func (w Workspace) Local() bool { return w.KnowledgeDir != "" }

func validBranch(branch string) error {
	if branch == "" || strings.Contains(branch, "..") || strings.ContainsAny(branch, " \t\\") || strings.HasPrefix(branch, "/") {
		return fmt.Errorf("invalid default branch %q", branch)
	}
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// Truthy reports whether an environment switch is on: 1, true, yes or on,
// in any case. Every other value, including an unknown one, is off. Use it
// for a switch whose off position is the safe one, such as AKF_DEV.
func Truthy(value string) bool {
	on, err := ParseSwitch("", value, false)
	return on && err == nil
}

// ParseSwitch reads an environment switch: 1, true, yes or on is on; 0,
// false, no or off is off; empty is def. Any other value is an error that
// names the variable and not the value, so a mistyped safety switch stops the
// process instead of being read as off.
func ParseSwitch(name, value string, def bool) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return def, nil
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	default:
		return false, fmt.Errorf("%s must be one of 1, true, yes, on, 0, false, no or off", name)
	}
}

// validateOperator keeps publication control separate from every client
// identity: the operator cannot also be an agent, curator, reviewer or the
// local stdio actor, and cannot use a platform identity.
func (c Config) validateOperator() error {
	id := c.Operator.ActorID
	if id == "" {
		if c.Operator.DatabaseURL != "" {
			return errors.New("operator database url requires operator.actor_id")
		}
		return nil
	}
	if !domain.ValidOperatorID(id) {
		return errors.New("invalid operator actor id")
	}
	if id == c.Stdio.ActorID {
		return errors.New("operator actor id must differ from the stdio actor id")
	}
	for _, token := range c.Tokens {
		if token.ActorID == id {
			return errors.New("operator actor id must differ from every token actor id")
		}
	}
	for _, p := range c.MCP.HTTP.Auth.Principals {
		if p.ActorID == id {
			return errors.New("operator actor id must differ from every mcp principal actor id")
		}
	}
	return c.Identity.checkOperator(id)
}

// resolveFilePaths makes the relative file paths of a config file work from
// any working directory. A path that exists as written (relative to the
// working directory, as before) is kept; otherwise a relative path that
// exists next to the config file is used. A path found in neither place is
// left unchanged, so the error that follows names what was written.
func (c *Config) resolveFilePaths(configPath string) {
	if configPath == "" {
		return
	}
	dir := filepath.Dir(configPath)
	for _, p := range []*string{&c.Curation.CasesPath, &c.Curation.RetrievalCasesPath, &c.ExecutionReplay.Dataset, &c.Workspace.KnowledgeDir} {
		*p = besideConfig(*p, dir)
	}
}

func besideConfig(path, dir string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	if _, err := os.Stat(path); err == nil {
		return path
	}
	candidate := filepath.Join(dir, path)
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return path
}
