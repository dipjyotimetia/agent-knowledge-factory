package dataaccess

// Format constants.
const (
	// SchemaVersion is the only contract schema version.
	SchemaVersion = 1
	// FrontmatterKey is the OKF extension key that holds the contract.
	FrontmatterKey = "data_access"
	// ConceptType is the OKF concept type of a data-access page.
	ConceptType = "DataAccess"
	// ModeReadOnly is the only access mode.
	ModeReadOnly = "read-only"
	// StrategyRuntime is the only freshness strategy: nothing is cached.
	StrategyRuntime = "query-at-runtime"
	// ScopeWorkspace is the only scope. The first release has no item ACLs.
	ScopeWorkspace = "workspace"
	// ClassShareable is the only classification a published contract may have.
	ClassShareable = "workspace-shareable"
	// ClassRestricted is recognised so it can be refused with a clear code.
	ClassRestricted = "restricted"
	// Notice is returned with every structured contract.
	Notice = "Describes how to query a source. It stores no rows, was not executed and grants no access: the caller must hold its own permission."
)

// Providers is the closed provider enum.
var Providers = []string{"http", "grpc", "postgres", "bigquery", "kafka", "pubsub", "temporal", "observability", "other"}

// Checks is the closed set of expected schema or result checks.
var Checks = []string{"schema-match", "required-fields", "result-shape", "enum-values", "non-empty-result"}

// Contract is the typed data_access metadata of one page. Dates are
// YYYY-MM-DD. Provenance is read from the page, never from the contract.
type Contract struct {
	SchemaVersion  int        `json:"schema_version" yaml:"schema_version"`
	ID             string     `json:"id" yaml:"id"`
	Domain         string     `json:"domain" yaml:"domain"`
	Owner          string     `json:"owner" yaml:"owner"`
	Provider       string     `json:"provider" yaml:"provider"`
	SourceRef      SourceRef  `json:"source_ref" yaml:"source_ref"`
	Access         Access     `json:"access" yaml:"access"`
	Freshness      Freshness  `json:"freshness" yaml:"freshness"`
	Validation     Validation `json:"validation" yaml:"validation"`
	Scope          string     `json:"scope" yaml:"scope"`
	Classification string     `json:"classification" yaml:"classification"`
	Sources        []string   `json:"sources" yaml:"sources"`
	LastReviewed   string     `json:"last_reviewed" yaml:"last_reviewed"`
	ReviewDue      string     `json:"review_due" yaml:"review_due"`
	Limitations    []string   `json:"limitations,omitempty" yaml:"limitations,omitempty"`
	Examples       []Example  `json:"examples,omitempty" yaml:"examples,omitempty"`

	// Provenance lists the page's OKF sources entries. It is filled by the
	// reader and is not part of the stored contract.
	Provenance []SourceEntry `json:"-" yaml:"-"`
}

// SourceRef names a registered source connection and a logical resource in
// it. It is never a URL and never a credential.
type SourceRef struct {
	ConnectionID string `json:"connection_id" yaml:"connection_id"`
	ResourceID   string `json:"resource_id" yaml:"resource_id"`
}

// Access says what may be asked and by whom. Tool is advisory: it names a
// logical tool and says nothing about whether the runtime has it.
type Access struct {
	Tool                string         `json:"tool" yaml:"tool"`
	Mode                string         `json:"mode" yaml:"mode"`
	AuthRef             string         `json:"auth_ref" yaml:"auth_ref"`
	RequiredPermissions []string       `json:"required_permissions" yaml:"required_permissions"`
	Operation           string         `json:"operation,omitempty" yaml:"operation,omitempty"`
	ParameterSchema     map[string]any `json:"parameter_schema" yaml:"parameter_schema"`
}

// Freshness says nothing is cached: the caller asks the source at run time.
type Freshness struct {
	Strategy      string `json:"strategy" yaml:"strategy"`
	MaxAgeSeconds *int   `json:"max_age_seconds,omitempty" yaml:"max_age_seconds,omitempty"`
}

// Validation names the contract that defines the expected result and the
// checks a caller can apply to what it reads back.
type Validation struct {
	ContractRef    string   `json:"contract_ref" yaml:"contract_ref"`
	Revision       string   `json:"revision" yaml:"revision"`
	ContractDigest string   `json:"contract_digest,omitempty" yaml:"contract_digest,omitempty"`
	Checks         []string `json:"checks" yaml:"checks"`
}

// Example is a call shape with placeholder values only.
type Example struct {
	Name       string         `json:"name" yaml:"name"`
	Parameters map[string]any `json:"parameters" yaml:"parameters"`
}

// SourceEntry is one OKF sources entry of the page.
type SourceEntry struct {
	ID       string
	Resource string
}

// Severity of a finding.
type Severity string

// Severities.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Finding is one validation result. Code is stable and low cardinality. Path
// is a contract field path built from fixed names and validated identifiers.
// Message is fixed text. A finding never echoes a value from the document.
type Finding struct {
	Code     string
	Path     string
	Severity Severity
	Message  string
}

func (f Finding) String() string {
	path := f.Path
	if path == "" {
		path = FrontmatterKey
	}
	return string(f.Severity) + " [" + f.Code + "] " + path + ": " + f.Message
}

// Errors returns the error-severity findings.
func Errors(in []Finding) []Finding {
	var out []Finding
	for _, f := range in {
		if f.Severity == SeverityError {
			out = append(out, f)
		}
	}
	return out
}
