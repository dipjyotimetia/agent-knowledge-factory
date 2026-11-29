package dataaccess

import (
	"fmt"
	"sort"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/okf"
)

// IsDataAccess reports whether an OKF concept is a data-access page. The
// legacy spelling data-access is accepted as the index accepts it.
func IsDataAccess(c okf.Concept) bool {
	return c.Type == ConceptType || c.Type == "data-access"
}

// FromConcept extracts the structured contract of a page. has is false when
// the page carries no data_access key: that is a legacy advisory page, not an
// invalid one. Provenance is the page's own sources entries.
func FromConcept(c okf.Concept) (contract Contract, has bool, findings []Finding) {
	raw, has := c.Extensions[FrontmatterKey]
	if !has {
		return Contract{}, false, nil
	}
	contract, findings = Parse(raw)
	contract.Provenance = []SourceEntry{}
	for _, src := range c.Sources {
		if !src.Ignored && src.ID != "" && src.Resource != "" {
			contract.Provenance = append(contract.Provenance, SourceEntry{ID: src.ID, Resource: src.Resource})
		}
	}
	return contract, true, findings
}

// CheckConcept parses and validates the contract of one data-access concept.
// has is false for a legacy advisory page.
func CheckConcept(c okf.Concept, reg Registry, pol Policy) (contract Contract, has bool, findings []Finding) {
	contract, has, findings = FromConcept(c)
	if !has || len(findings) > 0 {
		return contract, has, findings
	}
	return contract, true, Validator{}.Validate(contract, reg, pol)
}

// Entry is one structured contract found in a bundle.
type Entry struct {
	Path     string
	Status   string
	Contract Contract
	Findings []Finding
}

// Report is the result of checking every data-access page of a bundle.
type Report struct {
	// Diagnostics use the OKF shape so callers can print them with the
	// bundle's own diagnostics.
	Diagnostics []okf.Diagnostic
	Contracts   []Entry
	// Legacy lists data-access pages with no structured metadata. They are
	// advisory: served as before, never presented as validated contracts.
	Legacy []string
}

// Failed reports whether any diagnostic is an error.
func (r Report) Failed() bool {
	for _, d := range r.Diagnostics {
		if d.Severity == okf.SeverityError {
			return true
		}
	}
	return false
}

// Needs reports whether the bundle holds at least one structured contract, so
// a caller knows whether a registry is required to check it.
func (r Report) Needs() bool { return len(r.Contracts) > 0 }

// hardCodes stay errors even on a draft or deprecated page: content a
// contract must never carry is refused wherever it appears.
var hardCodes = map[string]bool{
	"credential-in-contract": true, "url-not-allowed": true, "executable-template": true, "sql-statement": true,
	"raw-rows": true, "customer-literal": true, "destructive-access": true, "write-mode": true, "wildcard-access": true,
	"free-form-parameter": true, "unknown-field": true, "invalid-type": true, "size-limit": true,
}

// CheckBundle validates every data-access page of a loaded bundle. reg may be
// nil for a structural check (the registry-unchecked warning then appears on
// each contract). A draft or deprecated page is not served, so its
// non-content findings are warnings: it can be committed while it is worked
// on. Contract ids must be unique in the bundle.
func CheckBundle(b *okf.Bundle, reg Registry, pol Policy) Report {
	var r Report
	owners := map[string]string{}
	concepts := append([]okf.Concept(nil), b.Concepts...)
	sort.Slice(concepts, func(i, j int) bool { return concepts[i].Path < concepts[j].Path })
	for _, c := range concepts {
		if !IsDataAccess(c) {
			if _, has := c.Extensions[FrontmatterKey]; has {
				r.add(c.Path, errf("wrong-type", FrontmatterKey, "data_access is only valid on a concept of type %s", ConceptType))
			}
			continue
		}
		contract, has, findings := CheckConcept(c, reg, pol)
		if !has {
			r.Legacy = append(r.Legacy, c.Path)
			r.Diagnostics = append(r.Diagnostics, okf.Diagnostic{Path: c.Path, Severity: okf.SeverityWarning,
				Message: "[legacy-unstructured] data-access page has no data_access metadata: advisory only, not a validated contract"})
			continue
		}
		if first, dup := owners[contract.ID]; dup && contract.ID != "" {
			findings = append(findings, errf("duplicate-id", FrontmatterKey+".id", "the id is already used by another contract in this bundle (%s)", first))
		} else if contract.ID != "" {
			owners[contract.ID] = c.Path
		}
		served := c.Status == "stable" && !c.StatusUnknown
		for i := range findings {
			if !served && findings[i].Severity == SeverityError && !hardCodes[findings[i].Code] {
				findings[i].Severity = SeverityWarning
			}
		}
		r.Contracts = append(r.Contracts, Entry{Path: c.Path, Status: c.Status, Contract: contract, Findings: findings})
		for _, f := range findings {
			r.add(c.Path, f)
		}
	}
	return r
}

func (r *Report) add(path string, f Finding) {
	sev := okf.SeverityWarning
	if f.Severity == SeverityError {
		sev = okf.SeverityError
	}
	loc := f.Path
	if loc == "" {
		loc = FrontmatterKey
	}
	r.Diagnostics = append(r.Diagnostics, okf.Diagnostic{Path: path, Severity: sev,
		Message: fmt.Sprintf("[%s] %s: %s", f.Code, loc, f.Message)})
}

// ResourcesOf lists the OKF source resources the data-access pages of a
// bundle cite, for building a registry snapshot.
func ResourcesOf(b *okf.Bundle) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range b.Concepts {
		if !IsDataAccess(c) {
			continue
		}
		for _, src := range c.Sources {
			if !src.Ignored && src.Resource != "" && !seen[src.Resource] {
				seen[src.Resource] = true
				out = append(out, src.Resource)
			}
		}
	}
	sort.Strings(out)
	return out
}

// ReviewExpiry returns the instant after which the contract is no longer
// served, and false when review_due is not a date.
func (c Contract) ReviewExpiry(pol Policy) (time.Time, bool) {
	due, err := parseDate(c.ReviewDue)
	if err != nil {
		return time.Time{}, false
	}
	return pol.Expiry(due), true
}

// ReviewOverdue reports whether review_due has passed at now.
func (c Contract) ReviewOverdue(now time.Time) bool {
	due, err := parseDate(c.ReviewDue)
	return err == nil && !now.Before(due.Add(24*time.Hour))
}
