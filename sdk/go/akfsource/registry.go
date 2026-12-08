package akfsource

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// HostConfig is the non-secret configuration plus the already-resolved
// credential a builder receives. Token is secret material. A builder must
// not log it, put it in a URL, or return it.
type HostConfig struct {
	SourceID       string
	BaseURL        string
	Token          string
	Owner          string
	Repo           string
	PinSHA         string
	TrackedRef     string
	Channel        string
	Hosts          []string
	Roots          []string
	Paths          []string
	AllowPaths     []string
	ClassByPrefix  map[string]string
	Classification string
	MaxBytes       int
	MaxEntries     int
	Tracked        bool
	OverlapSeconds int
	Budget         RequestBudget
	AllowLoopback  bool
	Sleep          func(context.Context, time.Duration) error
	Now            func() time.Time
	// Extra holds non-secret provider options such as a tenant id or site id.
	Extra map[string]string
}

// Builder constructs a connector. It performs no network call.
type Builder func(HostConfig) (Connector, error)

var (
	regMu    sync.RWMutex
	builders = map[string]Builder{}
)

// Register adds a provider builder. A second registration of the same name
// replaces the first. The name is the config provider value, such as
// "github". An empty name is refused.
func Register(provider string, build Builder) error {
	if provider == "" || build == nil {
		return errors.New("connector provider is incomplete")
	}
	regMu.Lock()
	defer regMu.Unlock()
	builders[provider] = build
	return nil
}

// Build constructs the connector registered for provider.
func Build(provider string, cfg HostConfig) (Connector, error) {
	if provider == "" {
		provider = "github"
	}
	regMu.RLock()
	build := builders[provider]
	regMu.RUnlock()
	if build == nil {
		return nil, fmt.Errorf("unsupported source provider %q", provider)
	}
	return build(cfg)
}

// Registered reports whether provider has a builder. An empty provider is
// the GitHub builder.
func Registered(provider string) bool {
	if provider == "" {
		provider = "github"
	}
	regMu.RLock()
	defer regMu.RUnlock()
	_, ok := builders[provider]
	return ok
}
