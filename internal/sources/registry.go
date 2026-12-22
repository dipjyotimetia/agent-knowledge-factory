package sources

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/audit"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/config"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/github"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/storage/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ConnectionID is the stable identifier of a source in a workspace. It
// namespaces by workspace and source id, so two sources that expose the same
// path never share a connection.
func ConnectionID(workspace, sourceID string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("akf-source/"+workspace+"/"+sourceID)).String()
}

// Built-in provider names, as they appear in configuration and in
// source_connections.provider.
const (
	ProviderGitHub     = "github"
	ProviderNotion     = "notion"
	ProviderSlack      = "slack"
	ProviderSharePoint = "sharepoint"
)

// providerTraits is what this package needs to know about a provider besides
// its connector. A provider registered through akfsource that is not listed
// in traits gets unknownTraits, which fails closed.
type providerTraits struct {
	// withdrawOnDelete: the owner's deletion of an object withdraws the
	// knowledge that cites it.
	withdrawOnDelete bool
	// perObjectACL: the connector sets Permission.AuthzTags per object, so a
	// stored snapshot (which does not carry them) is never reused and every
	// upsert is refetched.
	perObjectACL bool
	// staticTags: the provider has no ACL API, so a changed
	// default_authz_tags set is applied to its stored objects at once.
	staticTags bool
	// probe is the location the source-level permission check asks about,
	// or "" for the source itself.
	probe func(config.Source) string
}

var traits = map[string]providerTraits{
	ProviderGitHub: {staticTags: true},
	ProviderNotion: {withdrawOnDelete: true, staticTags: true, probe: func(src config.Source) string {
		if len(src.Paths) > 0 {
			return "notion://" + src.Paths[0]
		}
		return ""
	}},
	ProviderSlack: {withdrawOnDelete: true, staticTags: true, probe: func(src config.Source) string {
		return "slack://" + src.Channel + "/0.0"
	}},
	ProviderSharePoint: {withdrawOnDelete: true, perObjectACL: true},
}

// unknownTraits fails closed: always refetch, never retag from static
// configuration.
var unknownTraits = providerTraits{perObjectACL: true}

// providerName is the configured provider, GitHub when unset.
func providerName(provider string) string {
	if provider == "" {
		return ProviderGitHub
	}
	return provider
}

func traitsOf(provider string) providerTraits {
	if t, ok := traits[providerName(provider)]; ok {
		return t
	}
	return unknownTraits
}

// probeLocation is the location a source-level permission check names.
func probeLocation(src config.Source) string {
	if t := traitsOf(src.Provider); t.probe != nil {
		return t.probe(src)
	}
	return ""
}

// Identity is the provider and connection a source id names. Changing it for
// an existing id is refused.
func Identity(src config.Source) (provider, ref string, scope Scope) {
	provider = providerName(src.Provider)
	scope = Scope{AllowPaths: append([]string(nil), src.AllowPaths...), Roots: append([]string(nil), src.Paths...)}
	switch provider {
	case ProviderGitHub:
		scope.Owner, scope.Repo = strings.ToLower(src.Owner), strings.ToLower(src.Repo)
		scope.Roots = nil
		ref = "github:" + scope.Owner + "/" + scope.Repo
	case ProviderNotion:
		scope.Host = hostOf(src.BaseURL, "api.notion.com")
		ref = "notion:" + scope.Host
	case ProviderSlack:
		scope.Host, scope.Channel = hostOf(src.BaseURL, "slack.com"), src.Channel
		scope.Roots = nil
		ref = "slack:" + scope.Host + "/" + src.Channel
	case ProviderSharePoint:
		site := src.SiteID
		if site == "" {
			site = src.SiteHost + src.SitePath
		}
		scope.Host = hostOf(src.BaseURL, "graph.microsoft.com")
		scope.Roots = []string{site}
		scope.Roots = append(scope.Roots, src.DriveIDs...)
		ref = "sharepoint:" + strings.ToLower(src.TenantID) + "/" + site
	default:
		ref = provider + ":unsupported"
	}
	return provider, ref, scope
}

func hostOf(raw, fallback string) string {
	if raw == "" {
		return fallback
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fallback
	}
	return strings.ToLower(u.Host)
}

// WithdrawsOnDelete reports whether the owner's deletion of an object at this
// provider withdraws knowledge that cites it. A deleted Git file is a drift
// signal: its blob stays addressable at the pinned commit. A deleted Notion
// page or Slack message was removed by its owner.
func WithdrawsOnDelete(provider string) bool {
	return traitsOf(provider).withdrawOnDelete
}

// RegisterResult counts what Reconcile did. It holds no content.
type RegisterResult struct {
	Registered int
	Updated    int
	Retired    int
	Revoked    int
	Rejected   []string
}

// Store reads and writes the registry for one workspace.
type Store struct {
	DB        *postgres.DB
	Workspace string
	Now       func() time.Time
}

func (s Store) now() time.Time { return ingestion.UTCNow(s.Now) }

// Reconcile makes the registry equal the configuration. A source that
// disappears from the configuration, or stops being shareable, is revoked in
// the same transaction that records the change. A source whose provider
// connection changed under the same id is refused and revoked.
func (s Store) Reconcile(ctx context.Context, cfg []config.Source) (RegisterResult, error) {
	var res RegisterResult
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "source-registry:"+s.Workspace); err != nil {
			return err
		}
		existing, err := loadConnections(ctx, tx, s.Workspace, true)
		if err != nil {
			return err
		}
		byID := map[string]Connection{}
		for _, c := range existing {
			byID[c.SourceID] = c
		}
		configured := map[string]bool{}
		sorted := append([]config.Source(nil), cfg...)
		slices.SortFunc(sorted, func(a, b config.Source) int { return strings.Compare(a.ID, b.ID) })
		now := s.now()
		for _, src := range sorted {
			configured[src.ID] = true
			provider, ref, scope := Identity(src)
			old, found := byID[src.ID]
			if found && (old.Provider != provider || old.ConnectionRef != ref) {
				res.Rejected = append(res.Rejected, src.ID)
				if _, err := RevokeTx(ctx, tx, s.Workspace, RevokeRequest{SourceID: src.ID, Kind: KindSourceRemoved, Reason: "identity-changed", Actor: "source-registry", Purge: true}); err != nil {
					return err
				}
				res.Revoked++
				continue
			}
			until, err := src.ShareableExpiry()
			if err != nil {
				return err
			}
			var untilPtr *time.Time
			if !until.IsZero() {
				untilPtr = &until
			}
			raw, err := json.Marshal(scope)
			if err != nil {
				return err
			}
			digest := configDigest(src, provider, ref, raw)
			class := defaultClass(src)
			if !found {
				if _, err := tx.Exec(ctx, `INSERT INTO source_connections(id,workspace_id,provider,scope,credential_ref,source_id,connection_ref,mode,
					default_classification,workspace_shareable,shareable_until,permission_ttl_seconds,poll_interval_seconds,withdraw_on_delete,config_digest,acl_enforced,webhook_secret_ref,updated_at)
					VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
					ConnectionID(s.Workspace, src.ID), s.Workspace, provider, raw, src.CredentialRef, src.ID, ref, src.SourceMode(), class,
					src.WorkspaceShareable, untilPtr, int(src.TTL().Seconds()), int(src.Poll().Seconds()), WithdrawsOnDelete(provider), digest, src.ACLEnforced(), src.WebhookSecretRef, now); err != nil {
					return err
				}
				res.Registered++
				continue
			}
			withdrawn := old.Shareable && (!src.WorkspaceShareable || (!until.IsZero() && until.Before(now)))
			if withdrawn {
				if _, err := RevokeTx(ctx, tx, s.Workspace, RevokeRequest{SourceID: src.ID, Kind: KindShareabilityWithdrawn, Reason: "shareability-withdrawn", Actor: "source-registry", Purge: true}); err != nil {
					return err
				}
				res.Revoked++
			}
			tag, err := tx.Exec(ctx, `UPDATE source_connections SET scope=$3,credential_ref=$4,mode=$5,default_classification=$6,workspace_shareable=$7,
				shareable_until=$8,permission_ttl_seconds=$9,poll_interval_seconds=$10,withdraw_on_delete=$11,retired_at=NULL,updated_at=$12,config_digest=$13,acl_enforced=$14,webhook_secret_ref=$15
				WHERE workspace_id=$1 AND source_id=$2 AND (config_digest<>$13 OR retired_at IS NOT NULL)`,
				s.Workspace, src.ID, raw, src.CredentialRef, src.SourceMode(), class, src.WorkspaceShareable, untilPtr,
				int(src.TTL().Seconds()), int(src.Poll().Seconds()), WithdrawsOnDelete(provider), now, digest, src.ACLEnforced(), src.WebhookSecretRef)
			if err != nil {
				return err
			}
			if tag.RowsAffected() > 0 {
				res.Updated++
				if err := retagStatic(ctx, tx, s.Workspace, provider, src); err != nil {
					return err
				}
				if err := reclassifyTx(ctx, tx, s.Workspace, src); err != nil {
					return err
				}
			}
		}
		for _, old := range existing {
			if old.Retired || configured[old.SourceID] {
				continue
			}
			if _, err := RevokeTx(ctx, tx, s.Workspace, RevokeRequest{SourceID: old.SourceID, Kind: KindSourceRemoved, Reason: "source-removed", Actor: "source-registry", Purge: true}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE source_connections SET retired_at=$3,updated_at=$3 WHERE workspace_id=$1 AND source_id=$2`, s.Workspace, old.SourceID, now); err != nil {
				return err
			}
			res.Retired++
			res.Revoked++
		}
		if res.Registered+res.Updated+res.Retired > 0 {
			_, err = audit.Append(ctx, tx, s.Workspace, audit.Event{Actor: "source-registry", Action: "sources-reconciled", ObjectType: "workspace", ObjectID: s.Workspace,
				Details: map[string]any{"registered": res.Registered, "updated": res.Updated, "retired": res.Retired, "revoked": res.Revoked}})
		}
		return err
	})
	if err != nil {
		return res, fmt.Errorf("reconcile sources: %w", err)
	}
	return res, nil
}

func configDigest(src config.Source, provider, ref string, scope []byte) string {
	// cannot fail: the struct holds only strings, ints, bools, bytes and string maps.
	raw, _ := json.Marshal(struct {
		P, R, M, C string
		S          []byte
		Sh         bool
		U          string
		T, I       int
		Cl         map[string]string
		ACL        bool
		Hook       string
		Tags       []string `json:",omitempty"`
	}{provider, ref, src.SourceMode(), src.CredentialRef, scope, src.WorkspaceShareable, src.ShareableUntil, int(src.TTL().Seconds()), int(src.Poll().Seconds()), src.Classification, src.ACLEnforced(), src.WebhookSecretRef,
		src.DefaultTags()})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// retagStatic applies a changed static tag set to the stored objects of a
// provider that has no ACL API, so adding or removing default_authz_tags
// takes effect without waiting for each object to change. The tags are what
// a sync would store for an object without a provider claim. SharePoint and
// any other provider that maps its own permissions per object is left alone.
func retagStatic(ctx context.Context, tx pgx.Tx, workspace, provider string, src config.Source) error {
	if !traitsOf(provider).staticTags {
		return nil
	}
	tags := objectTags(src, nil)
	_, err := tx.Exec(ctx, `UPDATE source_objects SET authz_tags=$3, updated_at=clock_timestamp()
		WHERE workspace_id=$1 AND source_id=$2 AND authz_tags IS DISTINCT FROM $3::text[]`, workspace, src.ID, tags)
	return err
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func loadConnections(ctx context.Context, q queryer, workspace string, includeRetired bool) ([]Connection, error) {
	rows, err := q.Query(ctx, `SELECT id::text, source_id, provider, connection_ref, mode, default_classification, workspace_shareable, shareable_until,
		permission_ttl_seconds, poll_interval_seconds, withdraw_on_delete, retired_at IS NOT NULL, scope
		FROM source_connections WHERE workspace_id=$1 AND source_id IS NOT NULL AND ($2 OR retired_at IS NULL) ORDER BY source_id`, workspace, includeRetired)
	if err != nil {
		return nil, fmt.Errorf("load connections: %w", err)
	}
	defer rows.Close()
	var out []Connection
	for rows.Next() {
		var c Connection
		var ttl, poll int
		var raw []byte
		if err := rows.Scan(&c.ID, &c.SourceID, &c.Provider, &c.ConnectionRef, &c.Mode, &c.Classification, &c.Shareable, &c.ShareableUntil,
			&ttl, &poll, &c.WithdrawOnDelete, &c.Retired, &raw); err != nil {
			return nil, fmt.Errorf("scan connection: %w", err)
		}
		c.TTL, c.PollInterval = time.Duration(ttl)*time.Second, time.Duration(poll)*time.Second
		if err := json.Unmarshal(raw, &c.Scope); err != nil {
			return nil, fmt.Errorf("decode connection scope: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Connections lists the active registered sources.
func (s Store) Connections(ctx context.Context) ([]Connection, error) {
	var out []Connection
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = loadConnections(ctx, tx, s.Workspace, false)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("list connections: %w", err)
	}
	return out, nil
}

var githubBlob = regexp.MustCompile(`^https://github\.com/([^/]+)/([^/]+)/blob/([0-9a-f]{40})/(.+)$`)

// githubPath is the path of a github://owner/repo/path location.
func githubPath(location string) (string, bool) {
	rest, ok := strings.CutPrefix(location, "github://")
	parts := strings.SplitN(rest, "/", 3)
	if !ok || len(parts) != 3 {
		return "", false
	}
	return parts[2], true
}

// Resolve maps a knowledge item's cited resource to a registered source
// object. It never contacts the provider. A resource that no registered,
// active source claims is not resolved. known reports whether a tracked
// source has stored an object; its error is returned, and the caller fails
// closed on it.
func Resolve(resource string, conns []Connection, known func(sourceID, location string) (bool, error)) (Ref, bool, error) {
	var provider, owner, repo, path, rev, location string
	m := githubBlob.FindStringSubmatch(resource)
	switch {
	case m != nil:
		provider, owner, repo, rev, path = ProviderGitHub, strings.ToLower(m[1]), strings.ToLower(strings.TrimSuffix(m[2], ".git")), m[3], m[4]
		location = "github://" + m[1] + "/" + m[2] + "/" + path
	case strings.HasPrefix(resource, "github://"):
		parts := strings.SplitN(strings.TrimPrefix(resource, "github://"), "/", 3)
		if len(parts) != 3 {
			return Ref{}, false, nil
		}
		provider, owner, repo, path, location = ProviderGitHub, strings.ToLower(parts[0]), strings.ToLower(parts[1]), parts[2], resource
	case strings.HasPrefix(resource, "notion://"):
		provider, location = ProviderNotion, resource
	case strings.HasPrefix(resource, "slack://"):
		provider, location = ProviderSlack, resource
	case strings.HasPrefix(resource, "sharepoint://"):
		provider, location = ProviderSharePoint, resource
	default:
		return Ref{}, false, nil
	}
	if strings.Contains(location, "..") || strings.ContainsAny(location, "\\ \t\n") {
		return Ref{}, false, nil
	}
	for _, c := range conns {
		if c.Retired || c.Provider != provider {
			continue
		}
		switch provider {
		case ProviderGitHub:
			if c.Scope.Owner != owner || c.Scope.Repo != repo {
				continue
			}
			for _, prefix := range c.Scope.AllowPaths {
				if github.PathUnder(path, prefix) {
					return Ref{SourceID: c.SourceID, Location: location, Version: rev}, true, nil
				}
			}
		case ProviderNotion:
			id := strings.TrimPrefix(location, "notion://")
			if slices.Contains(c.Scope.Roots, id) {
				return Ref{SourceID: c.SourceID, Location: location}, true, nil
			}
			if c.Mode == "tracked" && known != nil {
				ok, err := known(c.SourceID, location)
				if err != nil {
					return Ref{}, false, err
				}
				if ok {
					return Ref{SourceID: c.SourceID, Location: location}, true, nil
				}
			}
		case ProviderSlack:
			if strings.HasPrefix(location, "slack://"+c.Scope.Channel+"/") {
				return Ref{SourceID: c.SourceID, Location: location}, true, nil
			}
		case ProviderSharePoint:
			ok, err := sharePointOwns(c, location, known)
			if err != nil {
				return Ref{}, false, err
			}
			if ok {
				return Ref{SourceID: c.SourceID, Location: location}, true, nil
			}
		}
	}
	return Ref{}, false, nil
}

// sharePointOwns reports whether a SharePoint location belongs to a source.
// The connector writes two shapes: sharepoint://sites/<site>/pages/<page> and
// sharepoint://drives/<drive>/items/<item>. A page of the configured site id
// and an item of a configured drive id resolve from the scope alone. A site
// named by host and path, or a drive discovered from the site, has ids the
// scope does not hold, so those resolve only when the source's own sync has
// stored the object. Any other shape, or a foreign site or drive, does not
// resolve.
func sharePointOwns(c Connection, location string, known func(sourceID, location string) (bool, error)) (bool, error) {
	if len(c.Scope.Roots) == 0 {
		return false, nil
	}
	parts := strings.Split(strings.TrimPrefix(location, "sharepoint://"), "/")
	if len(parts) != 4 || parts[1] == "" || parts[3] == "" {
		return false, nil
	}
	switch {
	case parts[0] == "sites" && parts[2] == "pages":
		if parts[1] == c.Scope.Roots[0] {
			return true, nil
		}
	case parts[0] == "drives" && parts[2] == "items":
		if slices.Contains(c.Scope.Roots[1:], parts[1]) {
			return true, nil
		}
	default:
		return false, nil
	}
	if known == nil {
		return false, nil
	}
	return known(c.SourceID, location)
}

// objectExists reports whether a source object is registered in the
// workspace. A query error is returned, never read as "not registered".
func objectExists(ctx context.Context, tx pgx.Tx, workspace, sourceID, location string) (bool, error) {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_objects WHERE workspace_id=$1 AND source_id=$2 AND location=$3)`,
		workspace, sourceID, location).Scan(&ok); err != nil {
		return false, fmt.Errorf("look up source object: %w", err)
	}
	return ok, nil
}

// objectKnown is Resolve's known callback over objectExists in tx.
func objectKnown(ctx context.Context, tx pgx.Tx, workspace string) func(sourceID, location string) (bool, error) {
	return func(sourceID, location string) (bool, error) {
		return objectExists(ctx, tx, workspace, sourceID, location)
	}
}
