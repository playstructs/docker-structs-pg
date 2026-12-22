package events

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// planetHandler ports cache.handle_event_planet
// (cache-trigger-add-queue-20260427-ugc-fields.sql:312-419).
// UPSERT structs.planet + structs.player_object + conditional
// structs.planet.name UPDATE (only when chain sends non-empty name).
type planetHandler struct{}

func (planetHandler) CompositeKey() string {
	return "structs.structs.EventPlanet.planet"
}

const planetUpsertSQL = `
INSERT INTO structs.planet (
    id, max_ore, creator, owner, map,
    space_slots, air_slots, land_slots, water_slots,
    status, location_list_start, location_list_end,
    sector, location_list_count, location_list_extra, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5::jsonb, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, NOW(), NOW())
ON CONFLICT (id) DO UPDATE
   SET sector              = EXCLUDED.sector,
       owner               = EXCLUDED.owner,
       map                 = EXCLUDED.map,
       status              = EXCLUDED.status,
       location_list_start = EXCLUDED.location_list_start,
       location_list_end   = EXCLUDED.location_list_end,
       location_list_count = EXCLUDED.location_list_count,
       location_list_extra = EXCLUDED.location_list_extra,
       updated_at          = NOW()
 WHERE structs.planet.sector IS DISTINCT FROM EXCLUDED.sector
    OR structs.planet.owner               IS DISTINCT FROM EXCLUDED.owner
    OR structs.planet.map                 IS DISTINCT FROM EXCLUDED.map
    OR structs.planet.status              IS DISTINCT FROM EXCLUDED.status
    OR structs.planet.location_list_start IS DISTINCT FROM EXCLUDED.location_list_start
    OR structs.planet.location_list_end   IS DISTINCT FROM EXCLUDED.location_list_end
    OR structs.planet.location_list_count IS DISTINCT FROM EXCLUDED.location_list_count
    OR structs.planet.location_list_extra IS DISTINCT FROM EXCLUDED.location_list_extra`

// planetNameUpdateSQL matches the SQL handler exactly: only update when
// chain sent a non-empty name AND it differs from existing.
const planetNameUpdateSQL = `
UPDATE structs.planet
   SET name       = $2,
       updated_at = NOW()
 WHERE id = $1
   AND name IS DISTINCT FROM $2`

func (planetHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.Planet](raw)
	if err != nil {
		return err
	}
	if p.ID == "" {
		return fmt.Errorf("planet: empty id")
	}
	switch p.Sector.Int64() {
	case 0, 127, 999, 44:
	default:
		return fmt.Errorf("planet: invalid sector %d", p.Sector.Int64())
	}
	if bctx.V024Active() && (p.LocationListLast == nil || p.LocationListCount == nil || p.LocationListExtra == nil) {
		return fmt.Errorf("planet: incomplete visitor queue for %s", p.ID)
	}
	if p.LocationListLast != nil {
		p.LocationListEnd = *p.LocationListLast
	}
	var count, extra any
	if p.LocationListCount != nil {
		count = p.LocationListCount.PgValue()
	}
	if p.LocationListExtra != nil {
		extra = p.LocationListExtra.PgValue()
	}
	mapJSON := buildAmbitMap(p.Space, p.Air, p.Land, p.Water)
	if err := upsertWorkTarget(ctx, tx, bctx, planetUpsertSQL, p.ID, p.LocationListStart, 0, p.RaidOpening,
		p.ID,
		p.MaxOre.Int64(),
		payload.NullableText(p.Creator),
		payload.NullableText(p.Owner),
		string(mapJSON),
		p.SpaceSlots.Int64(),
		p.AirSlots.Int64(),
		p.LandSlots.Int64(),
		p.WaterSlots.Int64(),
		payload.NullableText(p.Status),
		payload.NullableText(p.LocationListStart),
		payload.NullableText(p.LocationListEnd),
		p.Sector.Int64(), count, extra,
	); err != nil {
		return fmt.Errorf("planet upsert id=%s: %w", p.ID, err)
	}
	if err := upsertPlayerObject(ctx, tx, p.ID, p.Owner); err != nil {
		return err
	}

	if p.Name != "" {
		if _, err := tx.Exec(ctx, planetNameUpdateSQL, p.ID, p.Name); err != nil {
			return fmt.Errorf("planet name id=%s: %w", p.ID, err)
		}
	}
	return nil
}
