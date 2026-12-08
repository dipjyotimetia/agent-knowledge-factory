package sources

import (
	"context"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/knowledge/dataaccess"
	"github.com/jackc/pgx/v5"
)

// ContractLocation is the link location of a data-access contract's
// source_ref. It names a logical resource of a registered source and is never
// a URL. The source-level permission decision applies to it, so revoking or
// denying the source withdraws every contract that names it.
func ContractLocation(resourceID string) string { return "contract://" + resourceID }

// DataAccessRegistry snapshots the registry for validating data-access
// contracts. resources are the OKF source resources the contracts cite. The
// snapshot answers from stored state with the one KF-31 permission decision
// (source_access_allowed) and never contacts a provider.
func (s Store) DataAccessRegistry(ctx context.Context, resources []string) (dataaccess.Registry, error) {
	var reg dataaccess.Registry
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		reg, err = DataAccessRegistryTx(ctx, tx, s.Workspace, resources)
		return err
	})
	return reg, err
}

// DataAccessRegistryTx is DataAccessRegistry inside the caller's transaction.
func DataAccessRegistryTx(ctx context.Context, tx pgx.Tx, workspace string, resources []string) (dataaccess.Registry, error) {
	conns, err := loadConnections(ctx, tx, workspace, false)
	if err != nil {
		return nil, err
	}
	out := dataaccess.StaticRegistry{Connections: map[string]dataaccess.SourceInfo{}, Resources: map[string]string{}}
	for _, c := range conns {
		d, err := DecideTx(ctx, tx, workspace, Ref{SourceID: c.SourceID})
		if err != nil {
			return nil, err
		}
		info := dataaccess.SourceInfo{ConnectionID: c.SourceID, Provider: c.Provider, Allowed: d.Allowed, Reason: d.Reason}
		out.Connections[c.SourceID] = info
		out.Connections[c.ID] = info
	}
	objects := &objectLookup{ctx: ctx, tx: tx, workspace: workspace}
	for _, resource := range resources {
		ref, ok := Resolve(resource, conns, objects.known)
		if objects.err != nil {
			return nil, objects.err
		}
		if ok {
			out.Resources[resource] = ref.SourceID
		}
	}
	return out, nil
}
