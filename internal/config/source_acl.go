package config

import (
	"fmt"

	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
)

// Source ACL modes. Every mode hides an object that carries authz_tags from
// a caller whose tags do not overlap. They differ in how an object without a
// provider ACL claim is stored and in who may read a tagged object without
// presenting tags:
//
//   - workspace (default except SharePoint): an object the connector makes
//     no claim about is stored untagged and stays visible to the workspace.
//     A tagged object is visible only to an overlapping caller.
//   - mapped (SharePoint default): the connector must supply principals. An
//     object with none is stored as acl:unknown, which no caller can hold.
//   - workspace-open: the decision before migration 032. A caller that
//     presents no tags sees tagged objects too, and so do the publication
//     gate, evaluation and rollback, which run without tags. Operators set it
//     knowingly, only for a source whose content is meant for every
//     workspace member.
const (
	ACLWorkspace     = "workspace"
	ACLMapped        = "mapped"
	ACLWorkspaceOpen = "workspace-open"
)

func (s Source) validateACL() error {
	switch s.ACL {
	case "", ACLWorkspace, ACLMapped, ACLWorkspaceOpen:
	default:
		return fmt.Errorf("source %s: acl must be workspace, mapped or workspace-open", s.ID)
	}
	if len(s.DefaultAuthzTags) == 0 {
		return nil
	}
	switch s.Provider {
	case "", "github", "notion", "slack":
	default:
		return fmt.Errorf("source %s: default_authz_tags is for providers without an ACL API; %s maps its own permissions", s.ID, s.Provider)
	}
	if s.ACL == ACLWorkspaceOpen {
		return fmt.Errorf("source %s: default_authz_tags cannot be combined with acl: workspace-open", s.ID)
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
// SharePoint maps permissions by default. An explicit acl: workspace or
// acl: workspace-open stores an object without a claim untagged.
func (s Source) ACLEnforced() bool {
	return s.ACL == ACLMapped || (s.ACL == "" && s.Provider == "sharepoint")
}

// ACLUntaggedOpen reports whether a caller that presents no authz tags may
// read a tagged object of this source. Only acl: workspace-open says yes.
func (s Source) ACLUntaggedOpen() bool {
	return s.ACL == ACLWorkspaceOpen
}

// DefaultTags is the normalized static tag set of a source whose provider
// has no ACL API. Nil when unset.
func (s Source) DefaultTags() []string {
	if len(s.DefaultAuthzTags) == 0 {
		return nil
	}
	return akfsource.NormalizeTags(s.DefaultAuthzTags)
}
