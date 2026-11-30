package dataaccess

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// DefaultReviewGrace is how long after review_due a contract is still served
// with a warning. Past it the contract is not publishable and is not served.
const DefaultReviewGrace = 90 * 24 * time.Hour

// Tool is a registered logical tool name. A tool name is advisory: it says
// which kind of read a contract describes. It does not say the runtime has it.
type Tool struct {
	Name        string
	Provider    string
	Permissions []string
}

// Policy is the workspace's data-access policy. The zero value is the default
// policy: the built-in read-only tool catalogue, a 90 day review grace and
// the real clock.
type Policy struct {
	// Now is the clock. Zero means time.Now.
	Now time.Time
	// ReviewGrace is the time after review_due before a contract expires.
	// Zero means DefaultReviewGrace.
	ReviewGrace time.Duration
	// OperatorTools registers logical tools for the "other" provider. A
	// built-in provider cannot be extended or widened here.
	OperatorTools []Tool
}

// DefaultPolicy returns the policy with the real clock.
func DefaultPolicy() Policy { return Policy{} }

func (p Policy) clock() time.Time {
	if p.Now.IsZero() {
		return time.Now().UTC()
	}
	return p.Now.UTC()
}

func (p Policy) grace() time.Duration {
	if p.ReviewGrace <= 0 {
		return DefaultReviewGrace
	}
	return p.ReviewGrace
}

// Expiry is the instant after which a contract reviewed due at due is no
// longer served.
func (p Policy) Expiry(due time.Time) time.Time { return due.Add(24*time.Hour + p.grace()) }

// Check validates the operator tool registrations: names, provider, read-only
// permissions, and no destructive vocabulary.
func (p Policy) Check() error {
	seen := map[string]bool{}
	for _, t := range p.OperatorTools {
		if !toolRE.MatchString(t.Name) || t.Provider != "other" {
			return fmt.Errorf("operator tool %q must be a logical name for the other provider", t.Name)
		}
		if seen[t.Name] {
			return fmt.Errorf("operator tool %q is registered twice", t.Name)
		}
		seen[t.Name] = true
		if len(t.Permissions) == 0 || len(t.Permissions) > 8 {
			return fmt.Errorf("operator tool %q needs between 1 and 8 permissions", t.Name)
		}
		if destructive(t.Name) != "" || wildcard(t.Name) {
			return fmt.Errorf("operator tool %q is not a read-only logical name", t.Name)
		}
		for _, perm := range t.Permissions {
			if !permRE.MatchString(perm) || destructive(perm) != "" || wildcard(perm) {
				return fmt.Errorf("operator tool %q has permission %q that is not read-only", t.Name, perm)
			}
			if !strings.HasSuffix(perm, "-read") && !strings.HasSuffix(perm, "-query") {
				return fmt.Errorf("operator tool %q permission %q must end in -read or -query", t.Name, perm)
			}
		}
	}
	return nil
}

func (p Policy) tool(name string) (Tool, bool) {
	for _, spec := range providerSpecs {
		for _, t := range spec.tools {
			if t == name {
				return Tool{Name: name, Provider: spec.name, Permissions: spec.permissions}, true
			}
		}
	}
	for _, t := range p.OperatorTools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

var (
	toolRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}\.[a-z][a-z0-9_-]{0,31}$`)
	permRE = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+){1,3}$`)
)

// Words that make a name, operation or permission something other than a
// read. They are matched as whole separator-delimited tokens.
var destructiveWords = map[string]bool{
	"write": true, "writes": true, "delete": true, "drop": true, "truncate": true, "insert": true, "update": true,
	"upsert": true, "produce": true, "publish": true, "send": true, "create": true, "alter": true, "grant": true,
	"revoke": true, "admin": true, "exec": true, "execute": true, "merge": true, "put": true, "post": true,
	"patch": true, "remove": true, "purge": true, "reset": true, "all": true, "owner": true, "root": true,
	"terminate": true, "cancel": true, "commit": true, "ack": true, "nack": true,
}

var (
	tokenSplit = regexp.MustCompile(`[^A-Za-z0-9]+`)
	camelSplit = regexp.MustCompile(`([a-z0-9])([A-Z])`)
)

// destructive returns the first destructive word in s, or "". Words are split
// on separators and on camel case, so DeleteEntry and delete_entry both match.
func destructive(s string) string {
	for _, tok := range tokenSplit.Split(strings.ToLower(camelSplit.ReplaceAllString(s, "$1 $2")), -1) {
		if destructiveWords[tok] {
			return tok
		}
	}
	return ""
}

func wildcard(s string) bool {
	return strings.ContainsAny(s, "*?%") || strings.Contains(s, "..")
}
