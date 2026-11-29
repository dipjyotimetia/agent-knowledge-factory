package dataaccess

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Validator checks a contract as metadata only. It never executes a query,
// calls a tool, opens a connection or fetches a URL. The only outside state it
// consults is the Registry snapshot the caller hands it.
type Validator struct{}

// Validate returns every finding for c. A nil registry skips the checks that
// need the source registry and the result then says so with a
// registry-unchecked warning, so callers that require the registry (the
// publication gate) can refuse it. An empty result means the contract is
// valid under pol.
func (Validator) Validate(c Contract, reg Registry, pol Policy) []Finding {
	v := &run{c: c, reg: reg, pol: pol, now: pol.clock(), seen: map[string]bool{}}
	v.contract()
	return v.out
}

var (
	idRE          = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}[a-z0-9]$`)
	domainRE      = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	ownerRE       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	connectionRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,62}$`)
	authRefRE     = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}[a-z0-9]$`)
	contractRefRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	revisionRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	digestRE      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	sourceIDRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	exampleName   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	placeholderRE = regexp.MustCompile(`^<[a-z][a-z0-9_-]{0,47}>$`)
	reasonRE      = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)
)

type run struct {
	c    Contract
	reg  Registry
	pol  Policy
	now  time.Time
	out  []Finding
	seen map[string]bool
}

func (v *run) err(code, path, format string, args ...any) {
	v.add(errf(code, path, format, args...))
}

func (v *run) warn(code, path, format string, args ...any) {
	v.add(warnf(code, path, format, args...))
}

func (v *run) add(f Finding) {
	key := f.Code + "\x00" + f.Path + "\x00" + string(f.Severity)
	if v.seen[key] {
		return
	}
	v.seen[key] = true
	v.out = append(v.out, f)
}

func (v *run) contract() {
	c := v.c
	p := FrontmatterKey + "."
	if c.SchemaVersion != SchemaVersion {
		v.err("schema-version", p+"schema_version", "schema_version must be %d", SchemaVersion)
	}
	v.identity(p)
	spec, known := providerSpecs[c.Provider]
	switch {
	case c.Provider == "":
		v.err("missing-field", p+"provider", "provider is required")
	case !known:
		v.err("unknown-provider", p+"provider", "provider is not one of the supported providers")
	}
	v.sourceRef(p, spec, known)
	v.access(p, spec, known)
	v.freshness(p)
	v.validation(p, spec, known)
	v.visibility(p)
	v.sources(p)
	v.review(p)
	v.notes(p)
	v.scan()
	if v.reg != nil {
		v.registry(p)
	} else {
		v.warn("registry-unchecked", p+"source_ref", "the source registry was not consulted: source_ref and sources are unverified")
	}
}

func (v *run) identity(p string) {
	c := v.c
	check := func(name, value string, re *regexp.Regexp) {
		switch {
		case value == "":
			v.err("missing-field", p+name, "%s is required", name)
		case !re.MatchString(value):
			v.err("invalid-"+name, p+name, "%s is not a stable lowercase identifier", name)
		}
	}
	check("id", c.ID, idRE)
	check("domain", c.Domain, domainRE)
	check("owner", c.Owner, ownerRE)
}

func (v *run) sourceRef(p string, spec providerSpec, known bool) {
	ref := v.c.SourceRef
	switch {
	case ref.ConnectionID == "":
		v.err("missing-field", p+"source_ref.connection_id", "connection_id is required")
	case !connectionRE.MatchString(ref.ConnectionID):
		v.err("source-ref-invalid", p+"source_ref.connection_id", "connection_id must be a registered source id, not a URL or credential")
	}
	switch {
	case ref.ResourceID == "":
		v.err("missing-field", p+"source_ref.resource_id", "resource_id is required")
	case wildcard(ref.ResourceID):
		v.err("wildcard-access", p+"source_ref.resource_id", "a resource id must name one resource, not a pattern")
	case known && !spec.resource.MatchString(ref.ResourceID):
		v.err("source-ref-invalid", p+"source_ref.resource_id", "resource_id is not a valid %s", spec.resourceLabel)
	case !known && !logicalID.MatchString(ref.ResourceID):
		v.err("source-ref-invalid", p+"source_ref.resource_id", "resource_id is not a logical resource id")
	}
}

func (v *run) access(p string, spec providerSpec, known bool) {
	a := v.c.Access
	ap := p + "access."
	switch {
	case a.Mode == "":
		v.err("missing-field", ap+"mode", "mode is required")
	case a.Mode != ModeReadOnly:
		v.err("write-mode", ap+"mode", "mode must be %s", ModeReadOnly)
	}
	v.tool(ap, spec, known)
	switch {
	case a.AuthRef == "":
		v.err("missing-field", ap+"auth_ref", "auth_ref is required")
	case strings.ContainsAny(a.AuthRef, ":/@") || secretNamed(a.AuthRef):
		v.err("credential-in-contract", ap+"auth_ref", "auth_ref must be a logical policy name, not a credential or credential reference")
	case !authRefRE.MatchString(a.AuthRef):
		v.err("invalid-auth-ref", ap+"auth_ref", "auth_ref is not a logical policy name")
	}
	v.operation(ap, spec, known)
	if len(a.ParameterSchema) == 0 {
		v.err("missing-field", ap+"parameter_schema", "parameter_schema is required")
	} else {
		for _, f := range ValidateParameterSchema(a.ParameterSchema) {
			v.add(f)
		}
	}
}

func (v *run) tool(ap string, spec providerSpec, known bool) {
	a := v.c.Access
	if a.Tool == "" {
		v.err("missing-field", ap+"tool", "tool is required")
		return
	}
	if wildcard(a.Tool) || !toolRE.MatchString(a.Tool) {
		v.err("invalid-tool", ap+"tool", "tool must be a registered logical tool name")
		return
	}
	if w := destructive(a.Tool); w != "" {
		v.err("destructive-access", ap+"tool", "a tool name must not describe a write or an administrative action")
		return
	}
	tool, ok := v.pol.tool(a.Tool)
	switch {
	case !ok:
		v.err("invalid-tool", ap+"tool", "tool is not a registered logical tool")
		return
	case known && tool.Provider != spec.name:
		v.err("tool-provider-mismatch", ap+"tool", "tool belongs to another provider")
		return
	}
	if len(a.RequiredPermissions) == 0 || len(a.RequiredPermissions) > 8 {
		v.err("missing-field", ap+"required_permissions", "required_permissions needs between 1 and 8 entries")
		return
	}
	allowed := map[string]bool{}
	for _, perm := range tool.Permissions {
		allowed[perm] = true
	}
	dup := map[string]bool{}
	for _, perm := range a.RequiredPermissions {
		switch {
		case dup[perm]:
			v.err("unknown-permission", ap+"required_permissions", "a permission is listed twice")
		case wildcard(perm) || destructive(perm) != "":
			v.err("destructive-access", ap+"required_permissions", "a permission must be a read permission and not a pattern")
		case !allowed[perm]:
			v.err("unknown-permission", ap+"required_permissions", "a permission is not one the tool's provider defines")
		}
		dup[perm] = true
	}
}

func (v *run) operation(ap string, spec providerSpec, known bool) {
	op := v.c.Access.Operation
	rule := opRequired
	if known {
		rule = spec.operation
	}
	switch {
	case op == "" && rule == opRequired:
		v.err("missing-operation", ap+"operation", "this provider needs a logical operation, method or view")
		return
	case op == "":
		return
	case rule == opForbidden:
		v.err("invalid-operation", ap+"operation", "this provider takes no operation")
		return
	case wildcard(op):
		v.err("wildcard-access", ap+"operation", "an operation must name one logical operation, not a pattern")
		return
	case known && spec.name != "http" && destructive(op) != "":
		v.err("destructive-access", ap+"operation", "an operation must be a read")
		return
	case known && !spec.operationRE.MatchString(op):
		v.err("invalid-operation", ap+"operation", "operation does not match the %s operation format", spec.name)
		return
	case !known && !identifier.MatchString(op):
		v.err("invalid-operation", ap+"operation", "operation is not a logical identifier")
	}
}

func (v *run) freshness(p string) {
	f := v.c.Freshness
	fp := p + "freshness."
	switch {
	case f.Strategy == "":
		v.err("missing-field", fp+"strategy", "strategy is required")
	case f.Strategy != StrategyRuntime:
		v.err("invalid-freshness", fp+"strategy", "strategy must be %s: contracts never cache data", StrategyRuntime)
	}
	if f.MaxAgeSeconds != nil && (*f.MaxAgeSeconds < 1 || *f.MaxAgeSeconds > 366*24*3600) {
		v.err("invalid-freshness", fp+"max_age_seconds", "max_age_seconds must be between 1 and 31622400")
	}
}

func (v *run) validation(p string, spec providerSpec, known bool) {
	val := v.c.Validation
	vp := p + "validation."
	switch {
	case val.ContractRef == "":
		v.err("missing-field", vp+"contract_ref", "contract_ref is required")
	case !contractRefRE.MatchString(val.ContractRef):
		v.err("invalid-validation", vp+"contract_ref", "contract_ref is not a logical contract id")
	}
	switch {
	case val.Revision == "":
		v.err("missing-field", vp+"revision", "revision is required")
	case !revisionRE.MatchString(val.Revision):
		v.err("invalid-validation", vp+"revision", "revision is not a revision label")
	}
	if val.ContractDigest != "" && !digestRE.MatchString(val.ContractDigest) {
		v.err("invalid-validation", vp+"contract_digest", "contract_digest must be sha256:<64 hex>")
	}
	if len(val.Checks) == 0 || len(val.Checks) > len(Checks) {
		v.err("missing-field", vp+"checks", "checks needs at least one expected schema or result check")
		return
	}
	have := map[string]bool{}
	for _, check := range val.Checks {
		if !contains(Checks, check) {
			v.err("invalid-check", vp+"checks", "a check is not one of the supported checks")
			continue
		}
		if have[check] {
			v.err("invalid-check", vp+"checks", "a check is listed twice")
		}
		have[check] = true
	}
	if known && spec.schemaCheck && !have["schema-match"] {
		v.err("missing-schema-check", vp+"checks", "a %s contract needs the schema-match check", spec.name)
	}
}

func (v *run) visibility(p string) {
	c := v.c
	switch {
	case c.Scope == "":
		v.err("missing-field", p+"scope", "scope is required")
	case c.Scope != ScopeWorkspace:
		v.err("invalid-scope", p+"scope", "scope must be %s", ScopeWorkspace)
	}
	switch c.Classification {
	case "":
		v.err("missing-field", p+"classification", "classification is required")
	case ClassShareable:
	case ClassRestricted:
		v.err("classification-not-publishable", p+"classification", "a restricted contract must not enter a workspace-wide index")
	default:
		v.err("invalid-classification", p+"classification", "classification must be %s", ClassShareable)
	}
}

func (v *run) sources(p string) {
	c := v.c
	if len(c.Sources) == 0 || len(c.Sources) > 8 {
		v.err("missing-field", p+"sources", "sources needs between 1 and 8 authoritative source ids")
		return
	}
	byID := map[string]SourceEntry{}
	for _, e := range c.Provenance {
		byID[e.ID] = e
	}
	dup := map[string]bool{}
	for i, id := range c.Sources {
		path := fmt.Sprintf("%ssources[%d]", p, i)
		switch {
		case !sourceIDRE.MatchString(id):
			v.err("invalid-source-id", path, "a source id must name an entry of this page's sources")
		case dup[id]:
			v.err("invalid-source-id", path, "a source id is listed twice")
		case c.Provenance != nil && byID[id].Resource == "":
			v.err("source-not-in-page", path, "the page has no sources entry with this id and a resource")
		}
		dup[id] = true
	}
}

func (v *run) review(p string) {
	c := v.c
	last, lerr := parseDate(c.LastReviewed)
	due, derr := parseDate(c.ReviewDue)
	if c.LastReviewed == "" {
		v.err("missing-field", p+"last_reviewed", "last_reviewed is required")
	} else if lerr != nil {
		v.err("invalid-date", p+"last_reviewed", "last_reviewed must be a YYYY-MM-DD date")
	}
	if c.ReviewDue == "" {
		v.err("missing-field", p+"review_due", "review_due is required")
	} else if derr != nil {
		v.err("invalid-date", p+"review_due", "review_due must be a YYYY-MM-DD date")
	}
	if lerr != nil || derr != nil {
		return
	}
	if !due.After(last) {
		v.err("review-order", p+"review_due", "review_due must be after last_reviewed")
	}
	if last.After(v.now.Add(24 * time.Hour)) {
		v.err("review-future", p+"last_reviewed", "last_reviewed is in the future")
	}
	switch {
	case !v.now.Before(v.pol.Expiry(due)):
		v.err("review-expired", p+"review_due", "the review is overdue beyond the grace period, so the contract is not publishable and is withdrawn")
	case !v.now.Before(due.Add(24 * time.Hour)):
		v.warn("review-overdue", p+"review_due", "the review is overdue: re-confirm the contract against its source")
	}
}

func (v *run) notes(p string) {
	c := v.c
	if len(c.Limitations) > 8 {
		v.err("size-limit", p+"limitations", "at most 8 limitations")
	}
	for i, l := range c.Limitations {
		if strings.TrimSpace(l) == "" || len(l) > 300 {
			v.err("invalid-limitation", fmt.Sprintf("%slimitations[%d]", p, i), "a limitation is a sentence of at most 300 bytes")
		}
	}
	if len(c.Examples) > 4 {
		v.err("size-limit", p+"examples", "at most 4 examples")
	}
	props := map[string]bool{}
	for _, name := range PropertyNames(c.Access.ParameterSchema) {
		props[name] = true
	}
	for i, ex := range c.Examples {
		path := fmt.Sprintf("%sexamples[%d]", p, i)
		if !exampleName.MatchString(ex.Name) {
			v.err("invalid-example", path+".name", "an example needs a short lowercase name")
		}
		names := make([]string, 0, len(ex.Parameters))
		for name := range ex.Parameters {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			s, isStr := ex.Parameters[name].(string)
			switch {
			case !props[name]:
				v.err("invalid-example", path+".parameters", "an example parameter is not defined by the parameter schema")
			case !isStr || !placeholderRE.MatchString(s):
				v.err("customer-literal", path+".parameters", "an example value must be a placeholder such as <event-id>, never a real value")
			}
		}
	}
}

// scan walks every string of the contract, keys included. It is the backstop
// for credentials, URLs, queries, templates and data values anywhere.
func (v *run) scan() {
	raw, err := json.Marshal(v.c)
	if err != nil {
		v.err("invalid-type", "", "the contract cannot be encoded")
		return
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		v.err("invalid-type", "", "the contract cannot be decoded")
		return
	}
	var walk func(node any, path string)
	walk = func(node any, path string) {
		switch t := node.(type) {
		case string:
			if code := scanText(t); code != "" {
				v.err(code, path, "the value holds content a contract must not carry")
			}
		case []any:
			for i, item := range t {
				walk(item, fmt.Sprintf("%s[%d]", path, i))
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				child := path + "." + k
				if !safeName.MatchString(k) {
					child = path + ".?"
				}
				if code := scanText(k); code != "" {
					v.err(code, child, "a field name holds content a contract must not carry")
				}
				walk(t[k], child)
			}
		}
	}
	walk(generic, FrontmatterKey)
}

func (v *run) registry(p string) {
	c := v.c
	info, ok := v.reg.Connection(c.SourceRef.ConnectionID)
	switch {
	case !ok:
		v.err("source-unregistered", p+"source_ref.connection_id", "the connection is not a registered source of this workspace")
	case !info.Allowed:
		reason := "denied"
		if reasonRE.MatchString(info.Reason) {
			reason = info.Reason
		}
		v.err("source-not-shareable", p+"source_ref.connection_id", "the source is not shareable and approved now (%s)", reason)
	}
	if c.Provenance == nil {
		return
	}
	byID := map[string]SourceEntry{}
	for _, e := range c.Provenance {
		byID[e.ID] = e
	}
	matched := false
	for i, id := range c.Sources {
		entry, found := byID[id]
		if !found || entry.Resource == "" {
			continue
		}
		path := fmt.Sprintf("%ssources[%d]", p, i)
		conn, resolved := v.reg.ResolveResource(entry.Resource)
		if !resolved {
			v.err("source-unregistered", path, "the cited source resource is not covered by a registered source")
			continue
		}
		cited, cok := v.reg.Connection(conn)
		if !cok || !cited.Allowed {
			v.err("source-not-shareable", path, "a cited source is not shareable and approved now")
			continue
		}
		if ok && cited.ConnectionID == info.ConnectionID {
			matched = true
		}
	}
	if ok && !matched {
		v.err("source-mismatch", p+"source_ref.connection_id", "no cited source belongs to the connection the contract names")
	}
}

func parseDate(s string) (time.Time, error) { return time.Parse(dateLayout, s) }

func contains(list []string, s string) bool {
	for _, item := range list {
		if item == s {
			return true
		}
	}
	return false
}
