package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// GenesisLogRow mirrors sync_state.genesis_log. Pointer-free since every
// column is NOT NULL.
type GenesisLogRow struct {
	ChainID        string
	AppliedAt      time.Time
	Source         string
	GenesisTime    time.Time
	SHA256         string
	RowsPerSection map[string]int64
	TotalRows      int64
}

// ReadGenesisLog returns the row for chainID, or (nil, nil) when no row
// exists yet (genesis not applied). Verification can also run before
// genesis_log exists. Ingest and init-genesis check the schema first.
func ReadGenesisLog(ctx context.Context, q Querier, chainID string) (*GenesisLogRow, error) {
	var (
		row     GenesisLogRow
		rpsJSON []byte
	)
	err := q.QueryRow(ctx, `
		SELECT chain_id, applied_at, source, genesis_time, sha256, rows_per_section, total_rows
		  FROM sync_state.genesis_log
		 WHERE chain_id = $1
	`, chainID).Scan(
		&row.ChainID, &row.AppliedAt, &row.Source, &row.GenesisTime,
		&row.SHA256, &rpsJSON, &row.TotalRows,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if isUndefinedTable(err) {
			return nil, nil
		}
		return nil, err
	}
	if len(rpsJSON) > 0 {
		row.RowsPerSection = make(map[string]int64)
		if err := json.Unmarshal(rpsJSON, &row.RowsPerSection); err != nil {
			return nil, fmt.Errorf("genesis_log: decode rows_per_section: %w", err)
		}
	}
	return &row, nil
}

// WriteGenesisLog inserts or replaces the genesis_log row for chainID.
// The Apply path calls this inside the same tx that does the inserts so
// either both land or neither does — operators can re-run init-genesis
// safely without worrying about half-applied state.
func WriteGenesisLog(ctx context.Context, tx pgx.Tx, row GenesisLogRow) error {
	rps, err := json.Marshal(row.RowsPerSection)
	if err != nil {
		return fmt.Errorf("genesis_log: encode rows_per_section: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO sync_state.genesis_log
			(chain_id, applied_at, source, genesis_time, sha256, rows_per_section, total_rows)
		VALUES ($1, NOW(), $2, $3, $4, $5, $6)
		ON CONFLICT (chain_id) DO UPDATE
		   SET applied_at = EXCLUDED.applied_at,
			   source = EXCLUDED.source,
			   genesis_time = EXCLUDED.genesis_time,
			   sha256 = EXCLUDED.sha256,
			   rows_per_section = EXCLUDED.rows_per_section,
			   total_rows = EXCLUDED.total_rows
	`, row.ChainID, row.Source, row.GenesisTime, row.SHA256, rps, row.TotalRows)
	return err
}

// DeleteGenesisLedgerRows removes the previous load before reapplying
// genesis. Apply holds the projection writer lock across this check and
// the replacement. A first import needs only SELECT and INSERT on ledger.
//
// structs.ledger now carries a nullable source-event identity; genesis
// rows populate it (chain_id, tx_index=-1, msg_index=-1, event_index
// sequential) so they participate in the unique index. This DELETE is
// still keyed on action='genesis' because that tag is the import's
// idempotency unit.
func DeleteGenesisLedgerRows(ctx context.Context, tx pgx.Tx) (int64, error) {
	var existing, canDelete bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM structs.ledger WHERE action = 'genesis'),
		       has_table_privilege('structs.ledger', 'DELETE')`).Scan(&existing, &canDelete)
	if err != nil || !existing {
		return 0, err
	}
	if !canDelete {
		return 0, errors.New("existing genesis rows require an operator with DELETE on structs.ledger to reapply genesis")
	}
	tag, err := tx.Exec(ctx, `DELETE FROM structs.ledger WHERE action = 'genesis'`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// isUndefinedTable identifies PostgreSQL's undefined_table SQLSTATE.
func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return true
	}
	return false
}
