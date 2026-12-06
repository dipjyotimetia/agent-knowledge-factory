package config

import (
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// Source ACL modes. Both modes are default-deny for tagged objects: an object
// that carries authz_tags is hidden from a caller whose tags do not overlap,
// including a caller (or a gate) that presents no tags. They differ in how an
// object without a provider ACL claim is stored:
//
//   - workspace (default except SharePoint): an object the connector makes
//     no claim about is stored untagged and stays visible to the workspace.
//     A tagged object is visible only to an overlapping caller.
//   - mapped (SharePoint default): the connector must supply principals. An
//     object with none is stored as acl:unknown, which no caller can hold.
const (
	ACLWorkspace = "workspace"
	ACLMapped    = "mapped"
)

func (s Source) validateACL() error {
	switch s.ACL {
	case "", ACLWorkspace, ACLMapped:
	default:
		return fmt.Errorf("source %s: acl must be workspace or mapped", s.ID)
	}
	if len(s.DefaultAuthzTags) == 0 {
		return nil
	}
	switch s.Provider {
	case "", "github", "notion", "slack":
	default:
		return fmt.Errorf("source %s: default_authz_tags is for providers without an ACL API; %s maps its own permissions", s.ID, s.Provider)
	}
	if len(s.DefaultAuthzTags) > akfsource.MaxAuthzTags {
		return fmt.Errorf("source %s: default_authz_tags has more than %d tags", s.ID, akfsource.MaxAuthzTags)
	}
	if err := akfsource.ValidateCallerTags(s.DefaultAuthzTags); err != nil {
		return fmt.Errorf("source %s: default_authz_tags: %w", s.ID, err)
	}
	return nil
}

// ACLEnforced reports whether the connector's principals are required.
// SharePoint maps permissions by default. An explicit acl: workspace stores
// an object without a claim untagged.
func (s Source) ACLEnforced() bool {
	return s.ACL == ACLMapped || (s.ACL == "" && s.Provider == "sharepoint")
}

// ACLUntaggedOpen reports whether a caller that presents no authz tags may
// read a tagged object of this source. No mode allows it: it is always false
// and remains only for the source registry's acl_untagged_open column.
func (s Source) ACLUntaggedOpen() bool {
	return false
}

// DefaultTags is the normalized static tag set of a source whose provider
// has no ACL API. Nil when unset.
func (s Source) DefaultTags() []string {
	if len(s.DefaultAuthzTags) == 0 {
		return nil
	}
	return akfsource.NormalizeTags(s.DefaultAuthzTags)
}
