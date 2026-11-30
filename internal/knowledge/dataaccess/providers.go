package dataaccess

import "regexp"

type operationRule int

const (
	opForbidden operationRule = iota
	opOptional
	opRequired
)

// providerSpec is the provider-specific contract: the logical read tool, the
// permission vocabulary, what names a resource, and how an operation is named.
// Resource and operation ids are logical. They map to registered contract
// metadata (a topic, a service, a view) and never to a host or a path on a
// host.
type providerSpec struct {
	name          string
	tools         []string
	permissions   []string
	resource      *regexp.Regexp
	resourceLabel string
	operation     operationRule
	operationRE   *regexp.Regexp
	// schemaCheck requires the schema-match check: a topic is only usable with
	// the schema that describes its messages.
	schemaCheck bool
}

var (
	logicalID  = regexp.MustCompile(`^[a-z][a-z0-9._-]{1,127}$`)
	topicID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	identifier = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,127}$`)
	viewName   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}(?:\.[a-z][a-z0-9_]{0,62}){0,2}$`)
	grpcMethod = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)*/[A-Za-z][A-Za-z0-9_]*$`)
	httpRead   = regexp.MustCompile(`^(?:GET|HEAD) /[A-Za-z0-9._~/{}:-]{0,200}$`)
)

var providerSpecs = map[string]providerSpec{
	"http": {name: "http", tools: []string{"http.get"}, permissions: []string{"http-read"}, resource: logicalID,
		resourceLabel: "logical API id", operation: opRequired, operationRE: httpRead},
	"grpc": {name: "grpc", tools: []string{"grpc.call"}, permissions: []string{"grpc-read"}, resource: logicalID,
		resourceLabel: "logical service id", operation: opRequired, operationRE: grpcMethod},
	"postgres": {name: "postgres", tools: []string{"postgres.read"}, permissions: []string{"table-read", "view-read"}, resource: logicalID,
		resourceLabel: "logical database id", operation: opRequired, operationRE: viewName},
	"bigquery": {name: "bigquery", tools: []string{"bigquery.read"}, permissions: []string{"table-read", "view-read"}, resource: logicalID,
		resourceLabel: "logical dataset id", operation: opRequired, operationRE: viewName},
	"kafka": {name: "kafka", tools: []string{"kafka.consume"}, permissions: []string{"topic-read"}, resource: topicID,
		resourceLabel: "topic", operation: opOptional, operationRE: identifier, schemaCheck: true},
	"pubsub": {name: "pubsub", tools: []string{"pubsub.pull"}, permissions: []string{"subscription-read"}, resource: topicID,
		resourceLabel: "subscription", operation: opOptional, operationRE: identifier, schemaCheck: true},
	"temporal": {name: "temporal", tools: []string{"temporal.query"}, permissions: []string{"workflow-query"}, resource: logicalID,
		resourceLabel: "workflow or task queue id", operation: opRequired, operationRE: identifier},
	"observability": {name: "observability", tools: []string{"observability.query"}, permissions: []string{"signal-read"}, resource: logicalID,
		resourceLabel: "logical signal source id", operation: opRequired, operationRE: identifier},
	"other": {name: "other", resource: logicalID, resourceLabel: "logical resource id", operation: opRequired, operationRE: identifier},
}
