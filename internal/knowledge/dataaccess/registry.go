package dataaccess

// SourceInfo is what the source registry says about one registered
// connection. Allowed is the source connectors permission decision for the source as a
// whole: shareable, attested, checked and not revoked. Reason is a stable
// code and never carries a URL or credential.
type SourceInfo struct {
	// ConnectionID is the registered source id.
	ConnectionID string
	Provider     string
	Allowed      bool
	Reason       string
}

// Registry is a read-only snapshot of the source registry. Implementations
// answer from stored state and never contact a provider.
type Registry interface {
	// Connection resolves a registered source id or its stable connection UUID.
	Connection(ref string) (SourceInfo, bool)
	// ResolveResource maps a cited OKF source resource to the registered
	// source that covers it.
	ResolveResource(resource string) (connectionID string, ok bool)
}

// StaticRegistry is an in-memory Registry for tests and for snapshots built
// from stored state.
type StaticRegistry struct {
	Connections map[string]SourceInfo
	Resources   map[string]string
}

// Connection implements Registry.
func (r StaticRegistry) Connection(ref string) (SourceInfo, bool) {
	info, ok := r.Connections[ref]
	return info, ok
}

// ResolveResource implements Registry.
func (r StaticRegistry) ResolveResource(resource string) (string, bool) {
	id, ok := r.Resources[resource]
	return id, ok
}
