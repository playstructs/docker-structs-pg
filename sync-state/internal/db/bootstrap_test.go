package db

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestSyncStateSchemaReadOnly(t *testing.T) {
	pool, ctx := connectPool(t), context.Background()
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE structs_indexer`); err != nil {
		t.Fatal(err)
	}
	if err := CheckSyncStateSchema(ctx, tx); err != nil {
		t.Fatal(err)
	}
}

func TestSyncStateSchemaIncomplete(t *testing.T) {
	pool, ctx := connectPool(t), context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		ALTER TABLE sync_state.genesis_log RENAME TO missing_genesis_log;
		ALTER TABLE sync_state.handler_error_log RENAME COLUMN severity TO missing_severity`); err != nil {
		t.Fatal(err)
	}
	err = CheckSyncStateSchema(ctx, tx)
	if err == nil || !strings.Contains(err.Error(), "genesis_log") || !strings.Contains(err.Error(), "handler_error_log.severity") {
		t.Fatalf("expected both missing prerequisites, got %v", err)
	}
}

func TestGenesisLedgerRestrictedWriter(t *testing.T) {
	pool, ctx := connectPool(t), context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE structs_indexer`); err != nil {
		t.Fatal(err)
	}
	var superuser, canDelete, existing bool
	if err := tx.QueryRow(ctx, `
		SELECT rolsuper, has_table_privilege('structs.ledger', 'DELETE'),
		       EXISTS (SELECT 1 FROM structs.ledger WHERE action = 'genesis')
		FROM pg_roles WHERE rolname = current_user`).Scan(&superuser, &canDelete, &existing); err != nil {
		t.Fatal(err)
	}
	if superuser {
		t.Skip("requires a non-superuser structs_indexer")
	}
	if canDelete {
		t.Fatal("restricted writer has ledger DELETE")
	}
	if !existing {
		if n, err := DeleteGenesisLedgerRows(ctx, tx); err != nil || n != 0 {
			t.Fatalf("first genesis import: deleted=%d err=%v", n, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO structs.ledger (address, amount_p, block_height, action, direction, denom)
			VALUES ('genesis-test', 1, 0, 'genesis', 'credit', 'ualpha')`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := DeleteGenesisLedgerRows(ctx, tx); err == nil || !strings.Contains(err.Error(), "operator") {
		t.Fatalf("expected operator-only replacement, got %v", err)
	}
}
