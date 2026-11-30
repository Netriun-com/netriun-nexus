// SPDX-License-Identifier: AGPL-3.0-only

// Package events reads the durable catalog log and fans out notification wakeups.
// NOTIFY is never event content or an authoritative replay cursor.
package events

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Store struct {
	db        *pgxpool.Pool
	retention time.Duration
}

func NewStore(db *pgxpool.Pool, retention time.Duration) *Store {
	return &Store{db: db, retention: retention}
}

type Event struct {
	ID          int64     `json:"id"`
	WorkspaceID int64     `json:"workspace_id"`
	AccountID   int64     `json:"account_id"`
	Type        string    `json:"type"`
	Service     string    `json:"service"`
	Region      string    `json:"region"`
	ResourceID  *int64    `json:"resource_id"`
	Version     *int64    `json:"version"`
	Success     *bool     `json:"success,omitempty"`
	ErrorCode   string    `json:"error_code,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}
type Batch struct {
	Events []Event
	Head   int64
	Reset  bool
}

// Read uses one snapshot for retention bounds, high water and the bounded batch.
// Cursor gaps are legal (other accounts/workspaces and rolled-back IDs). A cursor
// outside retained authorized bounds resets; zero explicitly requests replay.
// A nil after starts at the current authorized head, without historical replay.
func (s *Store) Read(ctx context.Context, workspace int64, accounts []int64, after *int64) (Batch, error) {
	out := Batch{Events: []Event{}}
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer tx.Rollback(context.Background())
	var first int64
	var expired bool
	position := int64(0)
	if after != nil {
		position = *after
	}
	err = tx.QueryRow(ctx, `SELECT COALESCE(min(id),0),COALESCE(max(id),0),EXISTS(SELECT 1 FROM resource_events old WHERE old.workspace_id=$1 AND old.account_id=ANY($2) AND old.id=$4 AND old.created_at<transaction_timestamp()-$3::bigint*interval '1 microsecond') FROM resource_events WHERE workspace_id=$1 AND account_id=ANY($2) AND created_at>=transaction_timestamp()-$3::bigint*interval '1 microsecond'`, workspace, accounts, s.retention.Microseconds(), position).Scan(&first, &out.Head, &expired)
	if err != nil {
		return out, err
	}
	if after == nil {
		return out, tx.Commit(ctx)
	}
	if expired || *after > out.Head || (*after > 0 && *after < first) {
		out.Reset = true
		return out, tx.Commit(ctx)
	}
	rows, err := tx.Query(ctx, `SELECT id,workspace_id,account_id,type,service,region,resource_id,version,success,error_code,created_at FROM resource_events WHERE workspace_id=$1 AND account_id=ANY($2) AND id>$3 AND id<=$4 AND created_at>=transaction_timestamp()-$5::bigint*interval '1 microsecond' ORDER BY id LIMIT 1001`, workspace, accounts, *after, out.Head, s.retention.Microseconds())
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.WorkspaceID, &e.AccountID, &e.Type, &e.Service, &e.Region, &e.ResourceID, &e.Version, &e.Success, &e.ErrorCode, &e.CreatedAt); err != nil {
			rows.Close()
			return out, err
		}
		out.Events = append(out.Events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	if len(out.Events) > 1000 {
		out.Reset = true
		out.Events = []Event{}
	}
	return out, tx.Commit(ctx)
}
