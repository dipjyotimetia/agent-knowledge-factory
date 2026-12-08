package sources

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Status is the metadata-only health of one registered source. It holds no
// content, URL, cursor or credential. LagSeconds is the time since the last
// successful scan: the metric an alert should watch.
type Status struct {
	SourceID        string     `json:"source_id"`
	Provider        string     `json:"provider"`
	Mode            string     `json:"mode"`
	Classification  string     `json:"classification"`
	Shareable       bool       `json:"workspace_shareable"`
	ShareableUntil  *time.Time `json:"shareable_until,omitempty"`
	Retired         bool       `json:"retired"`
	Allowed         bool       `json:"allowed"`
	AccessState     string     `json:"access_state"`
	AccessReason    string     `json:"access_reason,omitempty"`
	AccessExpiresAt *time.Time `json:"access_expires_at,omitempty"`
	Scanning        bool       `json:"scanning"`
	LastScanAt      *time.Time `json:"last_scan_at,omitempty"`
	LastSuccessAt   *time.Time `json:"last_success_at,omitempty"`
	LagSeconds      int64      `json:"lag_seconds"`
	LastError       string     `json:"last_error_code,omitempty"`
	Failures        int        `json:"consecutive_failures"`
	Scans           int64      `json:"scans"`
	FullRescans     int64      `json:"full_rescans"`
	Flag            string     `json:"flag,omitempty"`
	Objects         int        `json:"objects"`
	Tombstones      int        `json:"tombstones"`
	Rejected        int        `json:"rejected_changes"`
	Revocations     int        `json:"revocations"`
}

// Status lists every registered source.
func (s Store) Status(ctx context.Context) ([]Status, error) {
	var out []Status
	err := s.DB.WithWorkspace(ctx, s.Workspace, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT c.source_id, c.provider, c.mode, c.default_classification, c.workspace_shareable, c.shareable_until, c.retired_at IS NOT NULL,
			source_access_allowed(c.workspace_id, c.source_id, ''),
			coalesce(a.state,'none'), coalesce(a.reason_code,''), a.expires_at,
			coalesce(k.scanning,false), k.last_scan_at, k.last_success_at, coalesce(k.last_error_code,''), coalesce(k.consecutive_failures,0), coalesce(k.scans,0),
			coalesce(k.full_rescans,0), coalesce(k.flag,''),
			(SELECT count(*) FROM source_objects o WHERE o.workspace_id=c.workspace_id AND o.source_id=c.source_id AND o.state='active'),
			(SELECT count(*) FROM source_objects o WHERE o.workspace_id=c.workspace_id AND o.source_id=c.source_id AND o.state='deleted'),
			(SELECT count(*) FROM source_changes x WHERE x.workspace_id=c.workspace_id AND x.source_id=c.source_id AND x.state='rejected'),
			(SELECT count(*) FROM revocation_events r WHERE r.workspace_id=c.workspace_id AND r.source_id=c.source_id)
			FROM source_connections c
			LEFT JOIN source_access_state a ON (a.workspace_id,a.source_id)=(c.workspace_id,c.source_id)
			LEFT JOIN source_checkpoints k ON (k.workspace_id,k.source_id)=(c.workspace_id,c.source_id)
			WHERE c.workspace_id=$1 AND c.source_id IS NOT NULL ORDER BY c.source_id`, s.Workspace)
		if err != nil {
			return err
		}
		defer rows.Close()
		now := s.now()
		for rows.Next() {
			var st Status
			if err := rows.Scan(&st.SourceID, &st.Provider, &st.Mode, &st.Classification, &st.Shareable, &st.ShareableUntil, &st.Retired, &st.Allowed,
				&st.AccessState, &st.AccessReason, &st.AccessExpiresAt, &st.Scanning, &st.LastScanAt, &st.LastSuccessAt, &st.LastError, &st.Failures,
				&st.Scans, &st.FullRescans, &st.Flag, &st.Objects, &st.Tombstones, &st.Rejected, &st.Revocations); err != nil {
				return err
			}
			if st.LastSuccessAt != nil {
				st.LagSeconds = int64(now.Sub(*st.LastSuccessAt).Seconds())
			} else {
				st.LagSeconds = -1
			}
			out = append(out, st)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("source status: %w", err)
	}
	return out, nil
}
