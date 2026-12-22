package events

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/buffers"
	"sync-state/internal/payload"
)

// raidHandler ports cache.handle_event_raid — final form in
// cache-trigger-add-queue-20260226-add-seized-ore-better.sql:5-43.
//
// Upserts a single structs.planet_raid row keyed on planet_id. The
// `IS DISTINCT FROM` guard fires only on (fleet_id, status) changes,
// matching the SQL exactly — seized_ore-only updates are intentionally
// not gated.
//
// PLANET_ACTIVITY: emits the timeline row directly. The dropped
// PLANET_ACTIVITY_RAID_STATUS trigger (cache-system.sql:1196) used to do
// this. Ordinary status changes emit only on an upsert
// (matching PG's AFTER INSERT OR UPDATE semantics — UPDATEs whose WHERE
// guard filtered them out do NOT fire the trigger in PG, so we use
// rows-affected to mirror that behavior exactly).
type raidHandler struct{}

func (raidHandler) CompositeKey() string {
	return "structs.structs.EventRaid.eventRaidDetail"
}

const raidUpsertSQL = `
INSERT INTO structs.planet_raid (fleet_id, planet_id, status, seized_ore, updated_at)
VALUES ($1, $2, $3, $4, NOW())
ON CONFLICT (planet_id) DO UPDATE
   SET fleet_id   = EXCLUDED.fleet_id,
       status     = EXCLUDED.status,
       seized_ore = EXCLUDED.seized_ore,
       updated_at = EXCLUDED.updated_at
 WHERE structs.planet_raid.fleet_id IS DISTINCT FROM EXCLUDED.fleet_id
    OR structs.planet_raid.status   IS DISTINCT FROM EXCLUDED.status`

func (raidHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.Raid](raw)
	if err != nil {
		return err
	}
	if p.PlanetID == "" {
		return fmt.Errorf("raid: empty planetId")
	}
	// Raid completion sends the winner home first. The keeper announces
	// the successor (initiated, possibly shieldsVulnerable) before reporting
	// the old fleet's success. Preserve that winner in the timeline without
	// replacing the successor in the one-row-per-planet snapshot.
	if f := bctx.Fleets; f != nil {
		if p.Status == "initiated" {
			if f.initiated == nil {
				f.initiated = make(map[string]string)
			}
			f.initiated[p.PlanetID] = p.FleetID
		}
		if p.Status == "raidSuccessful" {
			if next := f.initiated[p.PlanetID]; next != "" && next != p.FleetID {
				return emitRaidStatusActivity(ctx, tx, bctx, p)
			}
		}
	}
	tag, err := tx.Exec(ctx, raidUpsertSQL,
		nullIfEmpty(p.FleetID),
		p.PlanetID,
		nullIfEmpty(p.Status),
		p.SeizedOre.PgValue(),
	)
	if err != nil {
		return fmt.Errorf("raid upsert planet=%s: %w", p.PlanetID, err)
	}

	if tag.RowsAffected() > 0 {
		if err := emitRaidStatusActivity(ctx, tx, bctx, p); err != nil {
			return fmt.Errorf("raid: emit planet_activity planet=%s: %w", p.PlanetID, err)
		}
	}
	return nil
}

// emitRaidStatusActivity ports cache.PLANET_ACTIVITY_RAID_STATUS
// (cache-system.sql:1182-1194). One planet_activity row whose detail
// jsonb extends the trigger's jsonb_build_object with seized_ore (the
// EventRaid payload already carries it in the same tx as the status
// change, so no cross-event lookup is needed). Uses bctx.BlockTime
// instead of NOW() so replays and backfills land at the correct
// historical timestamp (TimescaleDB hypertable partitioning).
func emitRaidStatusActivity(ctx context.Context, tx pgx.Tx, bctx BlockContext, p payload.Raid) error {
	detail, err := json.Marshal(map[string]any{
		"planet_id":  p.PlanetID,
		"fleet_id":   p.FleetID,
		"status":     p.Status,
		"seized_ore": p.SeizedOre.String(),
	})
	if err != nil {
		return fmt.Errorf("detail marshal: %w", err)
	}
	bctx.Buf.PlanetActivity = append(bctx.Buf.PlanetActivity, buffers.PlanetActivityRow{
		Time:        bctx.BlockTime.UTC(),
		PlanetID:    p.PlanetID,
		Category:    "raid_status",
		Detail:      detail,
		BlockHeight: bctx.Height,
	})
	_ = ctx
	return nil
}
