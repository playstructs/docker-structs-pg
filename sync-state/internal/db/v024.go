package db

import (
	"context"
	"fmt"
	"strings"

	"sync-state/internal/protocol"
)

// Check readiness and ledger support before starting the writer, even when
// the first block it will process still uses the previous protocol.
func CheckV024Schema(ctx context.Context, q schemaQuerier) error {
	var ready bool
	err := q.QueryRow(ctx, `SELECT
      position('sync_state.v024_activation_valid' IN pg_get_functiondef('structs.api_readiness(text[])'::regprocedure))>0
      AND has_function_privilege('sync_state.v024_activation_valid(text,text)','EXECUTE')
      AND (SELECT count(*)=5 FROM pg_enum WHERE enumtypid='structs.ledger_action'::regtype
          AND enumlabel IN ('purchase','sale','ibc_sent','ibc_received','ibc_refunded'))
      AND has_table_privilege('sync_state.staking_ledger_gaps','SELECT')
      AND has_table_privilege('structs.ibc_packet_event','INSERT')
      AND has_column_privilege('structs.ibc_packet_event','local_address','INSERT')
      AND has_column_privilege('structs.ibc_packet_event','local_amount','INSERT')
      AND to_regclass('structs.ibc_packet_ledger_leg_idx') IS NOT NULL
      AND has_table_privilege('view.ibc_ledger','SELECT')
      AND has_table_privilege('view.provider_revenue_shortfall','SELECT')
      AND to_regclass('structs.struct_lifecycle_sale_idx') IS NOT NULL
      AND has_table_privilege('view.active_raid','SELECT')
      AND has_table_privilege('structs.player','SELECT')
      AND NOT EXISTS (SELECT FROM structs.stat_rollup_metric m WHERE NOT
          has_column_privilege(m.stat_table,'sample_order','INSERT'))
      AND to_regclass('structs.ibc_unmatched_movement_idx') IS NOT NULL
      AND to_regclass('structs.fleet_away_planet_idx') IS NOT NULL
      AND has_table_privilege('view.player_power_v024','SELECT')
      AND has_table_privilege('structs.fleet_depot_skipped','INSERT')
      AND has_function_privilege('structs.is_depot_struct(text,structs.ledger_action)','EXECUTE')
      AND has_table_privilege('sync_state.v024_event','INSERT')
      AND has_table_privilege('sync_state.v024_contract','UPDATE')
      AND has_table_privilege('structs.fleet_depot_listing','UPDATE')
      AND has_column_privilege('structs.fleet_depot_receipt','payment_event_index','INSERT')
      AND has_table_privilege('view.planet_queue','SELECT')
      AND has_table_privilege('structs.production_clock','UPDATE')
      AND has_column_privilege('structs.production_clock','submicrosecond_nanos','UPDATE')
      AND has_table_privilege('structs.provider_recovery','INSERT')
      AND has_table_privilege('view.grid','SELECT')`).Scan(&ready)
	if err != nil {
		return fmt.Errorf("check Sqitch v024-gameplay: %w", err)
	}
	if !ready {
		return fmt.Errorf("missing Sqitch v024-gameplay or indexer grants")
	}
	return nil
}

// A legacy cursor is never evidence of migration. Write coverage in the
// block transaction, and advance only from the immediate predecessor.
func RecordV024Coverage(ctx context.Context, q Querier, chainID string, height int64, hash string) error {
	if !protocol.V024Active(chainID, height) {
		return nil
	}
	hash = strings.ToUpper(hash)
	var statement string
	if height == protocol.V024TestnetHeight {
		statement = `INSERT INTO sync_state.v024_contract
            (chain_id,activation_height,activation_hash,last_height,last_block_hash)
            SELECT $1::text,$2::bigint,$3::text,$2,$3
            WHERE sync_state.v024_activation_valid($1,$3)
            ON CONFLICT DO NOTHING`
	} else {
		statement = `UPDATE sync_state.v024_contract SET last_height=$2::bigint, last_block_hash=$3
            WHERE chain_id=$1 AND last_height=$2::bigint-1`
	}
	tag, err := q.Exec(ctx, statement, chainID, height, hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		if height == protocol.V024TestnetHeight {
			return fmt.Errorf("cannot certify v0.24 activation at %d: check pre-block clock receipt, Command Ship build difficulty and existing coverage", height)
		}
		return fmt.Errorf("missing contiguous v0.24 event coverage at %d; restore the last complete checkpoint", height)
	}
	return nil
}

// Run before startup backfills. Do not let a pruned source, explicit start,
// or old writer hide the loss of even one block of state transitions.
func RequireV024Coverage(ctx context.Context, q Querier, cursor Cursor, start int64) error {
	if cursor.ChainID != protocol.TestnetChainID {
		return nil
	}
	if max(start, cursor.LastHeight) >= protocol.V024TestnetHeight && start != cursor.LastHeight+1 {
		return fmt.Errorf("v0.24 requires contiguous replay from %d, got start %d", cursor.LastHeight+1, start)
	}
	var last int64
	var hash string
	var clockHeight int64
	var installed bool
	err := q.QueryRow(ctx, `SELECT COALESCE(v.last_height,0),COALESCE(v.last_block_hash,''),
         COALESCE(p.height,0), COALESCE(p.block_time=$2 AND
            sync_state.v024_activation_valid(v.chain_id,v.activation_hash),false)
         FROM (VALUES(1)) seed(n) LEFT JOIN sync_state.v024_contract v ON v.chain_id=$1
         LEFT JOIN structs.production_clock p ON p.chain_id=$1`, cursor.ChainID, cursor.LastBlockTime).Scan(&last, &hash, &clockHeight, &installed)
	if err != nil {
		return err
	}
	if cursor.LastHeight < protocol.V024TestnetHeight && last == 0 && clockHeight == 0 {
		return nil
	}
	if !installed || clockHeight != last || last != cursor.LastHeight || !strings.EqualFold(hash, cursor.LastBlockHash) {
		return fmt.Errorf("cursor at %d lacks matching v0.24 coverage and production clock; restore the last complete checkpoint", cursor.LastHeight)
	}
	return nil
}
