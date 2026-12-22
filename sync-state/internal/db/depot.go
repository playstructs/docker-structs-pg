package db

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// ConfirmDepotSkips runs only at activation, after all events and before the
// custody audit. Missing both records does not prove a migration exception.
// Query the exact marker at H only for those guilds, stopping at the first
// unsupported gap. A partial pair always fails the subsequent custody audit.
func ConfirmDepotSkips(ctx context.Context, q Querier, client *rpc.Client) error {
	const h = protocol.V024TestnetHeight
	const chain = protocol.TestnetChainID
	rows, err := q.Query(ctx, `
        SELECT g.id FROM structs.guild g
        WHERE NOT EXISTS (SELECT FROM structs.fleet_depot d WHERE d.guild_id=g.id)
          AND NOT EXISTS (SELECT FROM structs.vault v WHERE v.owner_id='12-'||substr(g.id,3))
        ORDER BY g.id`)
	if err != nil {
		return err
	}
	guilds, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(guilds) == 0 {
		return err
	}
	if client == nil {
		return fmt.Errorf("missing fleet depot for %s and no RPC to confirm migration exception", guilds[0])
	}
	// Bound total RPC wait while holding the activation transaction open.
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for _, id := range guilds {
		if err := client.FleetDepotSkipped(probe, id, h); err != nil {
			return fmt.Errorf("missing fleet depot for %s: %w", id, err)
		}
	}
	_, err = q.Exec(ctx, `
        INSERT INTO structs.fleet_depot_skipped(guild_id,chain_id,block_height,evidence)
        SELECT id,$1,$2,'/store/structs/key FleetDepot/skipped/'||id||'=01'
        FROM unnest($3::varchar[]) AS g(id)
        ON CONFLICT (guild_id) DO NOTHING`, chain, h, guilds)
	return err
}

// CheckDepotCustody checks both sides of each restricted vault association.
// Pass nil for the exhaustive activation or offline audit. Include guilds
// even when neither event arrived. A confirmed skip and a provisioned depot
// are mutually exclusive. New guilds cannot claim a migration exception.
func CheckDepotCustody(ctx context.Context, q Querier, ids []string) error {
	// Stream the bounded set of identities with the existing integrity check.
	// A matching owner ID alone cannot detect a misattributed vault address.
	const validate = `
        SELECT s.id, v.address,
               EXISTS (SELECT FROM structs.fleet_depot d WHERE d.id=s.id)
           AND NOT EXISTS (SELECT FROM structs.fleet_depot_skipped k WHERE k.guild_id='0-'||substr(s.id,4))
           AND (SELECT count(*) FROM structs.fleet_depot_listing l WHERE l.depot_id=s.id)=12
        FROM scope s LEFT JOIN structs.vault v ON v.owner_id=s.id`
	const all = `WITH scope AS (
            SELECT owner_id AS id FROM structs.vault WHERE owner_id LIKE '12-%'
            UNION SELECT id FROM structs.fleet_depot
            UNION SELECT '12-'||substr(g.id,3) FROM structs.guild g
            WHERE NOT EXISTS (SELECT FROM structs.fleet_depot_skipped k
                WHERE k.guild_id=g.id AND k.chain_id=$1 AND k.block_height=$2)
        )`
	const touched = `WITH scope AS (SELECT unnest($1::varchar[]) AS id)`
	var rows pgx.Rows
	var err error
	switch {
	case ids == nil:
		rows, err = q.Query(ctx, all+validate, protocol.TestnetChainID, protocol.V024TestnetHeight)
	case len(ids) == 0:
		return nil
	default:
		rows, err = q.Query(ctx, touched+validate, ids)
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var address *string
		var complete bool
		if err := rows.Scan(&id, &address, &complete); err != nil {
			return err
		}
		if !complete || address == nil || *address != protocol.VaultAddress(id) {
			return fmt.Errorf("incomplete or inconsistent fleet depot custody or listings for %s", id)
		}
	}
	return rows.Err()
}
