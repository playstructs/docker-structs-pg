package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"sync-state/internal/lcd"
	"sync-state/internal/protocol"
)

// This optional diagnostic uses the same repeatable-read snapshot as the SQL
// checks. Never fetch v024-only resources on a legacy cursor, or write a live
// response into historical state. Match the protobuf JSON types exactly.
func verifyV024Snapshot(ctx context.Context, in Inputs, height int64, counts map[string]any) error {
	if in.SnapshotURL == "" || !protocol.V024Active(in.ChainID, height) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	c := lcd.Client{BaseURL: in.SnapshotURL, HTTP: &http.Client{Timeout: 15 * time.Second}}
	if err := c.ValidateChain(ctx, in.ChainID); err != nil {
		return err
	}
	var w struct{ Window json.RawMessage }
	if err := c.Get(ctx, "/structs/production/window", height, &w); err != nil {
		return err
	}
	var matches bool
	if err := in.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM view.production_window WHERE height=$1 AND chain_id=$2 AND
      $3::jsonb @> jsonb_build_object('chainId',chain_id,'height',height::text,'day',day::text,
       'version',version,'deadline',deadline::text,'work',work::text,'limit',score_limit::text,'requiredBits',required_bits,
       'rules',jsonb_build_object('windowSeconds',window_seconds,'work',work::text,'mineSteps',mine_steps,'refineSteps',refine_steps)))`, height, in.ChainID, w.Window).Scan(&matches); err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("production window mismatch at %d", height)
	}
	var depots []json.RawMessage
	err := c.Pages(ctx, "/structs/fleet-depot", "depots", height, 100, func(raw json.RawMessage) error {
		depots = append(depots, raw)
		return nil
	})
	if err != nil {
		return err
	}
	if depots == nil {
		depots = []json.RawMessage{}
	}
	raw, err := json.Marshal(depots)
	if err != nil {
		return err
	}
	var missing, unknown int
	if err := in.Pool.QueryRow(ctx, depotSnapshotSQL, raw, height).Scan(&missing, &unknown); err != nil {
		return err
	}
	counts["v024_depots"] = len(depots)
	counts["v024_depot_differences"] = missing
	counts["v024_depot_spendable_unknown"] = unknown
	if missing != 0 {
		return fmt.Errorf("%d missing, unexpected or inconsistent depot rows at %d", missing, height)
	}
	return nil
}

// SpendableCoin may be lower than the bank balance of an adopted vesting
// account. Compare the bounded spendable amount only where it is known.
const depotSnapshotSQL = `
WITH chain AS (
    SELECT x#>>'{depot,id}' AS id,x,count(*) OVER (PARTITION BY x#>>'{depot,id}') AS copies
    FROM jsonb_array_elements($1::jsonb) x
), local AS (
    SELECT d.id,d.spendable,
      jsonb_build_object('height',$2::bigint::text,'guildId',d.guild_id,'denom',d.denom,
        'vaultAddress',d.vault_address,'supply',d.supply::text,'draw',d.draw::text,
        'shortage',d.shortage::text,'closing',d.closing,
        'depot',jsonb_build_object('id',d.id,'substationId',coalesce(d.substation_id,''),
          'listings',(SELECT jsonb_agg(jsonb_build_object('typeId',l.type_id::text,'bid',l.bid::text,
            'ask',l.ask::text,'stock',l.stock::text,'maximum',l.maximum::text))
             FROM structs.fleet_depot_listing l WHERE l.depot_id=d.id))) AS expected
    FROM view.fleet_depot d
)
SELECT count(*) FILTER (WHERE c.id IS NULL OR l.id IS NULL OR copies<>1 OR NOT (c.x @> l.expected)
        OR jsonb_array_length(c.x#>'{depot,listings}') IS DISTINCT FROM 12
        OR (l.spendable IS NOT NULL AND c.x->>'balance' IS DISTINCT FROM l.spendable::text)),
       count(*) FILTER (WHERE l.id IS NOT NULL AND l.spendable IS NULL)
FROM chain c FULL JOIN local l USING(id)`
