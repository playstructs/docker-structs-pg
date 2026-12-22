package verify

import (
	"context"
	"fmt"

	"sync-state/internal/protocol"
)

// verifyProviderState compares the latest commercial terms with the last
// applied full or compact ledger in the same repeatable-read snapshot. The
// archive lookups use the provider snapshot and event primary-key indexes.
// A valid outstanding recovery is allowed after its offering is deleted.
func verifyProviderState(ctx context.Context, in Inputs, height int64, counts map[string]any) error {
	if !protocol.V024Active(in.ChainID, height) {
		return nil
	}
	var providers, recoveries int64
	err := in.Pool.QueryRow(ctx, `
WITH live AS (
    SELECT p.*, f.terms, CASE e.event_type
        WHEN 'structs.structs.EventProvider' THEN e.payload->'provider'
        WHEN 'structs.structs.EventProviderLedger' THEN e.payload
    END AS ledger
    FROM structs.provider p
    LEFT JOIN LATERAL (
        SELECT payload->'provider' AS terms FROM sync_state.v024_event
        WHERE chain_id=$1 AND event_type='structs.structs.EventProvider'
          AND payload->'provider'->>'id'=p.id AND block_height <= $2
        ORDER BY block_height DESC,phase DESC,tx_index DESC,event_index DESC LIMIT 1
    ) f ON TRUE
    LEFT JOIN sync_state.economy_event_position pos ON pos.family='provider' AND pos.entity_id=p.id
    LEFT JOIN sync_state.v024_event e ON e.chain_id=$1 AND e.block_height=pos.height
        AND e.phase=pos.phase AND e.tx_index=pos.tx_index AND e.event_index=pos.event_index
        AND e.block_height <= $2
)
SELECT
  (SELECT count(*) FROM live
   WHERE terms IS NULL OR ledger IS NULL
      OR owner IS DISTINCT FROM terms->>'owner'
      OR rate_amount IS DISTINCT FROM (terms->'rate'->>'amount')::numeric
      OR rate_denom IS DISTINCT FROM terms->'rate'->>'denom'
      OR rate_capacity IS DISTINCT FROM GREATEST((terms->>'rateCapacity')::numeric,1)
      OR closing IS DISTINCT FROM (terms->>'closing')::boolean
      OR id IS DISTINCT FROM COALESCE(ledger->>'providerId',ledger->>'id')
      OR collateral_reserve IS DISTINCT FROM COALESCE(NULLIF(ledger->>'collateralReserve','')::numeric,0)
      OR pending_earnings IS DISTINCT FROM COALESCE(NULLIF(ledger->>'pendingEarnings','')::numeric,0)
      OR reserve_set_aside IS DISTINCT FROM (ledger->>'reserveSetAside')::boolean),
  (SELECT count(*) FROM structs.provider_recovery r
   WHERE r.deleted_height>$2 OR EXISTS (SELECT FROM structs.provider p WHERE p.id=r.provider_id)
      OR NOT EXISTS (SELECT FROM structs.sweep_incomplete s
                     WHERE s.chain_id=$1 AND s.provider_id=r.provider_id AND s.operation='delete'
                       AND s.height=r.deleted_height AND s.source IN (r.collateral_address,r.earnings_address)))`,
		in.ChainID, height).Scan(&providers, &recoveries)
	if err != nil {
		return err
	}
	counts["provider_snapshot_differences"] = providers
	counts["invalid_provider_recoveries"] = recoveries
	if providers+recoveries != 0 {
		return fmt.Errorf("%d provider snapshot differences and %d invalid recoveries", providers, recoveries)
	}
	return nil
}
