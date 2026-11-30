// SPDX-License-Identifier: AGPL-3.0-only

package resources

import (
	"context"
	"github.com/jackc/pgx/v5"
)

// PrepareProviderChange runs in the account configuration transaction before its
// UPDATE. Lock in the same account-first order as sync writers and reject a stale
// provider read. Administrative provider changes invalidate sync generations in
// this transaction; they do not run as collection jobs. Deletion also cascades
// relations and emits the transactional events installed by migration 019.
func PrepareProviderChange(ctx context.Context, tx pgx.Tx, workspace, account int64, previous, next string) error {
	if tx == nil || workspace <= 0 || account <= 0 || previous == "" || next == "" {
		return ErrInvalid
	}
	var id int64
	if err := tx.QueryRow(ctx, `SELECT id FROM cloud_accounts WHERE workspace_id=$1 AND id=$2 AND provider=$3 FOR UPDATE`, workspace, account, previous).Scan(&id); err != nil {
		return err
	}
	if previous == next {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM resources WHERE workspace_id=$1 AND account_id=$2 AND provider=$3`, workspace, account, previous)
	return err
}
