package dataaccess

import (
	"encoding/json"
	"strings"
	"time"
)

// View is the typed, safe metadata that search and get return for a
// contract. It is rebuilt from the validated Contract, never from raw
// frontmatter, so nothing the validator did not accept can reach a caller.
type View struct {
	Contract
	// Status is the page's OKF status.
	Status string `json:"status"`
	// ReviewOverdue is set when review_due has passed. The contract is still
	// served inside the grace period and the caller should treat it with care.
	ReviewOverdue bool `json:"review_overdue,omitempty"`
	// Notice says what a contract is and is not.
	Notice string `json:"notice"`
}

// NewView builds the view of a validated contract.
func NewView(c Contract, status string, now time.Time) *View {
	c.Provenance = nil
	return &View{Contract: c, Status: status, ReviewOverdue: c.ReviewOverdue(now), Notice: Notice}
}

// Metadata is the form stored under the index item's metadata.
func (v *View) Metadata() map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

// ViewFromMetadata is the inverse of Metadata. It fails closed: a value that
// does not decode strictly yields nil, and the caller returns no structured
// field rather than a partial one.
func ViewFromMetadata(raw any) *View {
	if raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(encoded)))
	dec.DisallowUnknownFields()
	var v View
	if err := dec.Decode(&v); err != nil || v.ID == "" {
		return nil
	}
	return &v
}

// SearchTerms are the field-specific words indexed for a contract, so a query
// can find it by domain, owner, provider, resource, tool, contract or id.
// They carry identifiers only.
func (c Contract) SearchTerms() string {
	parts := []string{c.ID, c.Domain, c.Owner, c.Provider, c.SourceRef.ConnectionID, c.SourceRef.ResourceID,
		c.Access.Tool, c.Access.Operation, c.Validation.ContractRef}
	parts = append(parts, c.Access.RequiredPermissions...)
	parts = append(parts, PropertyNames(c.Access.ParameterSchema)...)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n")
}
