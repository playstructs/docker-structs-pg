package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// EventAddress approves an address. EventAddressAssociation also conveys
// revocations and can precede its player, in which case we ignore it.
type addressHandler struct{}

func (addressHandler) CompositeKey() string {
	return "structs.structs.EventAddress.address"
}

// A revoked address can be registered to a player in another guild without
// any change to either player. Both event types must refresh the guild.
// RETURNING OLD captures the previous owner for projection invalidation
// without a second lookup. An unchanged association returns no rows.
const addressUpsertSQL = `
INSERT INTO structs.player_address AS a (address, player_id, guild_id, status, created_at, updated_at)
SELECT $1::varchar, $2::varchar, p.guild_id, $3::varchar, NOW(), NOW()
FROM (VALUES ($2::varchar)) AS owner(id)
LEFT JOIN structs.player p ON p.id = owner.id
WHERE NOT $4::boolean OR p.id IS NOT NULL
ON CONFLICT (address) DO UPDATE
   SET status     = EXCLUDED.status,
       player_id  = EXCLUDED.player_id,
       guild_id   = EXCLUDED.guild_id,
       updated_at = EXCLUDED.updated_at
 WHERE (a.status, a.player_id, a.guild_id)
       IS DISTINCT FROM (EXCLUDED.status, EXCLUDED.player_id, EXCLUDED.guild_id)
RETURNING OLD.player_id`

func upsertAddress(ctx context.Context, tx pgx.Tx, bctx BlockContext, address, playerID, status string, requirePlayer bool) error {
	var previous *string
	err := tx.QueryRow(ctx, addressUpsertSQL, address, playerID, status, requirePlayer).Scan(&previous)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("address upsert addr=%s pid=%s: %w", address, playerID, err)
	}
	bctx.Dirty.Address(address)
	if previous != nil {
		bctx.Dirty.Player(*previous)
	}
	bctx.Dirty.Player(playerID)
	return nil
}

func (addressHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.Address](raw)
	if err != nil {
		return err
	}
	if p.Address == "" {
		return fmt.Errorf("address: empty address")
	}
	return upsertAddress(ctx, tx, bctx, p.Address, p.PlayerID, "approved", false)
}
