package config

import (
	"reflect"
	"strings"
	"testing"
)

func aclSource(provider, acl string, tags ...string) Source {
	return Source{ID: "s", Provider: provider, ACL: acl, DefaultAuthzTags: tags}
}

func TestSourceACLModes(t *testing.T) {
	cases := []struct {
		src            Source
		enforced, open bool
	}{
		{aclSource("github", ""), false, false},
		{aclSource("github", "workspace"), false, false},
		{aclSource("github", "mapped"), true, false},
		{aclSource("github", "workspace-open"), false, true},
		{aclSource("sharepoint", ""), true, false},
		{aclSource("sharepoint", "workspace"), false, false},
		{aclSource("sharepoint", "workspace-open"), false, true},
	}
	for _, c := range cases {
		if got := c.src.ACLEnforced(); got != c.enforced {
			t.Errorf("%s/%q enforced=%v", c.src.Provider, c.src.ACL, got)
		}
		if got := c.src.ACLUntaggedOpen(); got != c.open {
			t.Errorf("%s/%q open=%v", c.src.Provider, c.src.ACL, got)
		}
		if err := c.src.validateACL(); err != nil {
			t.Errorf("%s/%q: %v", c.src.Provider, c.src.ACL, err)
		}
	}
}

func TestSourceACLValidation(t *testing.T) {
	bad := map[string]Source{
		"unknown mode":         aclSource("github", "open"),
		"sharepoint defaults":  aclSource("sharepoint", "", "group:finance"),
		"open with defaults":   aclSource("notion", "workspace-open", "group:finance"),
		"fail-closed tag":      aclSource("slack", "", "acl:unknown"),
		"display name":         aclSource("github", "", "Finance Team"),
		"too many tags":        aclSource("github", "", strings.Split(strings.Repeat("group:x,", 33), ",")[:33]...),
		"custom provider tags": aclSource("confluence", "", "group:finance"),
	}
	for name, src := range bad {
		if err := src.validateACL(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	ok := aclSource("notion", "", "Group:Finance", "group:finance", "user:abc")
	if err := ok.validateACL(); err != nil {
		t.Fatal(err)
	}
	if got := ok.DefaultTags(); !reflect.DeepEqual(got, []string{"group:finance", "user:abc"}) {
		t.Fatalf("normalized defaults: %v", got)
	}
	if aclSource("github", "").DefaultTags() != nil {
		t.Fatal("unset defaults are not nil")
	}
}
