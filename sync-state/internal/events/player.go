package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// playerHandler ports cache.handle_event_player
// (cache-trigger-add-queue-20260427-ugc-fields.sql:23-125).
//
// Writes structs.player (including chain UGC username/pfp and guild_rank) +
// structs.player_object(id, id).
//
// Note on guild_rank: the 20260325 handler wrote chain-provided guildRank
// to player.guild_rank. The 20260427 UGC rewrite silently dropped that
// field from jsonb_to_record; the Go port initially copied that omission
// under the incorrect assumption that the membership/permission flow
// would feed player.guild_rank. That flow only writes
// structs.permission_guild_rank (a different table). We restore the
// 20260325 write path here — guildRank is Player field 9 and is still
// emitted on every EventPlayer.
//
// Player is a downstream hub: player.guild_id flows to player_address.guild_id
// via PG triggers. The block-level event order ensures player events
// commit before planet / address events in the same block (we honor the
// chain's emit order, which already gets this right).
type playerHandler struct{}

func (playerHandler) CompositeKey() string {
	return "structs.structs.EventPlayer.player"
}

const playerUpsertSQL = `
INSERT INTO structs.player (
    id, index, creator, primary_address, guild_id,
    substation_id, planet_id, fleet_id, guild_rank,
    username, pfp, pfp_client_render_attributes,
    created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, NOW(), NOW())
ON CONFLICT (id) DO UPDATE
   SET primary_address              = EXCLUDED.primary_address,
       guild_id                     = EXCLUDED.guild_id,
       substation_id                = EXCLUDED.substation_id,
       planet_id                    = EXCLUDED.planet_id,
       fleet_id                     = EXCLUDED.fleet_id,
       guild_rank                   = EXCLUDED.guild_rank,
       username                     = EXCLUDED.username,
       pfp                          = EXCLUDED.pfp,
       pfp_client_render_attributes = EXCLUDED.pfp_client_render_attributes,
       updated_at                   = NOW()
 WHERE structs.player.primary_address              IS DISTINCT FROM EXCLUDED.primary_address
    OR structs.player.guild_id                     IS DISTINCT FROM EXCLUDED.guild_id
    OR structs.player.substation_id                IS DISTINCT FROM EXCLUDED.substation_id
    OR structs.player.planet_id                    IS DISTINCT FROM EXCLUDED.planet_id
    OR structs.player.fleet_id                     IS DISTINCT FROM EXCLUDED.fleet_id
    OR structs.player.guild_rank                   IS DISTINCT FROM EXCLUDED.guild_rank
    OR structs.player.username                     IS DISTINCT FROM EXCLUDED.username
    OR structs.player.pfp                          IS DISTINCT FROM EXCLUDED.pfp
    OR structs.player.pfp_client_render_attributes IS DISTINCT FROM EXCLUDED.pfp_client_render_attributes
 RETURNING OLD.id IS NULL, OLD.guild_id, OLD.substation_id,
           OLD.primary_address IS DISTINCT FROM NEW.primary_address,
           OLD.username IS DISTINCT FROM NEW.username,
           OLD.guild_id IS DISTINCT FROM NEW.guild_id,
           OLD.substation_id IS DISTINCT FROM NEW.substation_id`

// playerAddressGuildPropagateSQL ports cache.UDPATE_ADDRESS_GUILD (note
// the typo in the SQL function name; the trigger name is the canonical
// UPDATE_ADDRESS_GUILD_ID — cache-system.sql:1113-1126).
//
// SQL trigger is AFTER UPDATE only and gates on NEW.guild_id <> OLD.guild_id.
// We mirror that: only run when prev row existed AND guild_id changed.
// For first-INSERT case, address rows for this player will get the
// guild_id from their own EventAddress / EventAddressAssociation
// handlers; no propagation needed yet.
const playerAddressGuildPropagateSQL = `
UPDATE structs.player_address
   SET guild_id = $2
 WHERE player_id = $1
   AND guild_id IS DISTINCT FROM $2`

func (playerHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.Player](raw)
	if err != nil {
		return err
	}
	if p.ID == "" {
		return fmt.Errorf("player: empty id")
	}

	var prevGuild, prevStation *string
	var created, primaryChanged, nameChanged, guildChanged, stationChanged bool
	err = tx.QueryRow(ctx, playerUpsertSQL,
		p.ID,
		p.Index.Int64(),
		payload.NullableText(p.Creator),
		payload.NullableText(p.PrimaryAddress),
		payload.NullableText(p.GuildID),
		payload.NullableText(p.SubstationID),
		payload.NullableText(p.PlanetID),
		payload.NullableText(p.FleetID),
		p.GuildRank.PgValue(),
		payload.NullableText(p.Name),
		payload.NullableText(p.PFP),
		payload.NullableText(p.PFPClientRenderAttributes),
	).Scan(&created, &prevGuild, &prevStation, &primaryChanged, &nameChanged, &guildChanged, &stationChanged)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("player upsert id=%s: %w", p.ID, err)
	}
	if err := upsertPlayerObject(ctx, tx, p.ID, p.ID); err != nil {
		return err
	}

	if !created && guildChanged {
		if _, err := tx.Exec(ctx, playerAddressGuildPropagateSQL, p.ID, payload.NullableText(p.GuildID)); err != nil {
			return fmt.Errorf("player_address guild propagate player=%s prev=%q new=%q: %w",
				p.ID, derefStr(prevGuild), p.GuildID, err)
		}
	}
	if created || primaryChanged {
		bctx.Dirty.Player(p.ID)
		bctx.Dirty.Address(p.PrimaryAddress)
	} else if nameChanged || guildChanged {
		bctx.Dirty.PlayerLabel(p.ID)
	}
	// A move can change a guild's set of distinct shared stations even
	// when the player remains a member of the same guild.
	if created || guildChanged || stationChanged {
		bctx.Dirty.GuildMetrics(derefStr(prevGuild))
		bctx.Dirty.GuildMetrics(p.GuildID)
	}
	if created || stationChanged {
		bctx.Dirty.Substation(derefStr(prevStation))
		bctx.Dirty.Substation(p.SubstationID)
	}
	return nil
}
