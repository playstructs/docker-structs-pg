package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/buffers"
	"sync-state/internal/payload"
)

// fleetHandler ports cache.handle_event_fleet
// (cache-trigger-add-queue-20260121-bigly-refactor.sql:321-430).
// UPSERT structs.fleet + structs.player_object(id, owner).
//
// The fleet's map column is a single jsonb assembled from the four ambit
// sub-objects (space/air/land/water). We build it in Go so we can compare
// it with structs.fleet.map via IS DISTINCT FROM and skip no-op updates.
//
// Also emits the fleet_depart + fleet_arrive planet_activity rows that
// the dropped PLANET_ACTIVITY_FLEET_MOVE trigger (cache-system.sql:1201-1262)
// used to write. The Go port fixes TWO long-standing bugs in the SQL
// trigger — see emitFleetMoveActivity.
//
// On top of that it emits struct_defense_remove / struct_defense_add for
// the planetary defenses the fleet carries — behavior with no SQL-trigger
// ancestor. See emitFleetDefensePresence.
type fleetHandler struct{}

func (fleetHandler) CompositeKey() string {
	return "structs.structs.EventFleet.fleet"
}

const fleetUpsertSQL = `
INSERT INTO structs.fleet (
    id, owner, map,
    space_slots, air_slots, land_slots, water_slots,
    location_type, location_id, status,
    location_list_forward, location_list_backward, command_struct,
    created_at, updated_at
) VALUES ($1, $2, $3::jsonb, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, NOW(), NOW())
ON CONFLICT (id) DO UPDATE
   SET owner                 = EXCLUDED.owner,
       map                   = EXCLUDED.map,
       location_type         = EXCLUDED.location_type,
       location_id           = EXCLUDED.location_id,
       status                = EXCLUDED.status,
       location_list_forward = EXCLUDED.location_list_forward,
       location_list_backward = EXCLUDED.location_list_backward,
       command_struct        = EXCLUDED.command_struct,
       updated_at            = NOW()
 WHERE structs.fleet.owner                  IS DISTINCT FROM EXCLUDED.owner
    OR structs.fleet.map                    IS DISTINCT FROM EXCLUDED.map
    OR structs.fleet.location_type          IS DISTINCT FROM EXCLUDED.location_type
    OR structs.fleet.location_id            IS DISTINCT FROM EXCLUDED.location_id
    OR structs.fleet.status                 IS DISTINCT FROM EXCLUDED.status
    OR structs.fleet.location_list_forward  IS DISTINCT FROM EXCLUDED.location_list_forward
    OR structs.fleet.location_list_backward IS DISTINCT FROM EXCLUDED.location_list_backward
    OR structs.fleet.command_struct         IS DISTINCT FROM EXCLUDED.command_struct`

const fleetPrevSelectSQL = `
SELECT location_id, status
  FROM structs.fleet
 WHERE id = $1`

func (fleetHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.Fleet](raw)
	if err != nil {
		return err
	}
	if p.ID == "" {
		return fmt.Errorf("fleet: empty id")
	}

	var (
		prevExists              bool
		prevLocID, prevStatusDB *string
	)
	err = tx.QueryRow(ctx, fleetPrevSelectSQL, p.ID).Scan(&prevLocID, &prevStatusDB)
	switch {
	case err == nil:
		prevExists = true
	case errors.Is(err, pgx.ErrNoRows):
		// fresh fleet; no movement to emit
	default:
		return fmt.Errorf("fleet prev id=%s: %w", p.ID, err)
	}

	mapJSON := buildAmbitMap(p.Space, p.Air, p.Land, p.Water)
	if _, err := tx.Exec(ctx, fleetUpsertSQL,
		p.ID,
		payload.NullableText(p.Owner),
		string(mapJSON),
		p.SpaceSlots.Int64(),
		p.AirSlots.Int64(),
		p.LandSlots.Int64(),
		p.WaterSlots.Int64(),
		payload.NullableText(p.LocationType),
		payload.NullableText(p.LocationID),
		payload.NullableText(p.Status),
		payload.NullableText(p.LocationListForward),
		payload.NullableText(p.LocationListBackward),
		payload.NullableText(p.CommandStruct),
	); err != nil {
		return fmt.Errorf("fleet upsert id=%s: %w", p.ID, err)
	}
	if err := upsertPlayerObject(ctx, tx, p.ID, p.Owner); err != nil {
		return err
	}

	if prevExists {
		prevLoc := derefStr(prevLocID)
		prevStat := derefStr(prevStatusDB)
		if err := emitFleetMoveActivity(ctx, tx, bctx, p, prevLoc, prevStat); err != nil {
			return fmt.Errorf("fleet: emit move id=%s: %w", p.ID, err)
		}
	}
	return nil
}

// emitFleetMoveActivity ports cache.PLANET_ACTIVITY_FLEET_MOVE
// (cache-system.sql:1201-1262), with TWO intentional fixes to bugs
// in the original SQL — both clearly typos that the existing UI silently
// tolerates:
//
//  1. The depart-side seq was sourced from NEW.location_id (the arrival
//     planet) but assigned to planet_id = OLD.location_id (the departure
//     planet). Result: the departure planet's seq counter never
//     advanced, and multiple departs from the same planet collided on
//     identical seqs.  We fix it: seq is per-planet (matches planet_id).
//
//  2. The arrive-side fleet_list enrichment (recursive CTE) was assigned
//     `INTO old_move_detail` instead of `new_move_detail`. The INSERT
//     for fleet_arrive then used the un-enriched `new_move_detail`,
//     so fleet_arrive events for `status='away'` arrivals were always
//     missing fleet_list. We fix it: the enrichment lands on the
//     correct variable.
//
// Both fixes are additive (more accurate seq, more complete detail);
// nothing downstream should regress from them.
func emitFleetMoveActivity(ctx context.Context, tx pgx.Tx, bctx BlockContext, p payload.Fleet, prevLocID, prevStatus string) error {
	// SQL guard: OLD.location_id IS NOT NULL AND OLD.location_id <> ''
	// AND (OLD.location_id <> NEW.location_id)
	if prevLocID == "" || prevLocID == p.LocationID {
		return nil
	}
	if err := emitFleetMoveSide(ctx, tx, bctx, p.ID, prevLocID, prevStatus, "fleet_depart"); err != nil {
		return fmt.Errorf("depart: %w", err)
	}
	if err := emitFleetDefensePresence(ctx, tx, bctx, p.ID, prevLocID,
		"struct_defense_remove"); err != nil {
		return fmt.Errorf("depart defenses: %w", err)
	}
	if err := emitFleetMoveSide(ctx, tx, bctx, p.ID, p.LocationID, p.Status, "fleet_arrive"); err != nil {
		return fmt.Errorf("arrive: %w", err)
	}
	if err := emitFleetDefensePresence(ctx, tx, bctx, p.ID, p.LocationID,
		"struct_defense_add"); err != nil {
		return fmt.Errorf("arrive defenses: %w", err)
	}
	return nil
}

// FleetActivity holds only the current operation. A move can commit before
// the former tail or the promoted head. Keep the original activity slots and
// enrich them from the final links before the next message can move a fleet.
type FleetActivity struct {
	moves     []fleetMove
	initiated map[string]string // planet -> new raid head announced by this operation
}

type fleetMove struct {
	row     int
	fleetID string
}

type fleetMoveDetail struct {
	FleetID string   `json:"fleet_id"`
	Status  string   `json:"fleet_status"`
	Queue   []string `json:"fleet_list,omitempty"`
}

// Resolve all affected queues together. Only walk reciprocal links on the
// same planet. A head has no predecessor and every descendant has exactly
// one, so a corrupt disconnected cycle cannot be entered from the head.
const fleetMoveListSQL = `
WITH RECURSIVE visitors AS (
    SELECT location_id, id, location_list_backward, 1 AS depth
      FROM structs.fleet
     WHERE location_id = ANY($1::varchar[]) AND location_type = 'planet'
       AND status = 'away' AND coalesce(location_list_forward, '') = '' AND id <> ''
    UNION ALL
    SELECT f.location_id, f.id, f.location_list_backward, v.depth + 1
      FROM visitors v JOIN structs.fleet f
        ON f.id = nullif(v.location_list_backward, '') AND f.location_list_forward = v.id
       AND f.location_id = v.location_id AND f.location_type = 'planet' AND f.status = 'away'
)
SELECT location_id, array_agg(id ORDER BY depth, id) FROM visitors GROUP BY location_id`

func (f *FleetActivity) Finish(ctx context.Context, tx pgx.Tx, buf *buffers.Buffer) error {
	clear(f.initiated)
	if len(f.moves) == 0 {
		return nil
	}
	planets := make([]string, len(f.moves))
	for i, m := range f.moves {
		planets[i] = buf.PlanetActivity[m.row].PlanetID
	}
	rows, err := tx.Query(ctx, fleetMoveListSQL, planets)
	if err != nil {
		return fmt.Errorf("fleet_list lookup: %w", err)
	}
	defer rows.Close()
	queues := make(map[string][]string, len(planets))
	for rows.Next() {
		var planet string
		var queue []string
		if err := rows.Scan(&planet, &queue); err != nil {
			return err
		}
		queues[planet] = queue
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, m := range f.moves {
		row := &buf.PlanetActivity[m.row]
		row.Detail = payload.MustMarshal(fleetMoveDetail{FleetID: m.fleetID, Status: "away", Queue: queues[row.PlanetID]})
	}
	f.moves = f.moves[:0]
	return nil
}

func emitFleetMoveSide(ctx context.Context, tx pgx.Tx, bctx BlockContext, fleetID, planetID, status, category string) error {
	if planetID == "" {
		return nil
	}
	row := buffers.PlanetActivityRow{
		Time:        bctx.BlockTime.UTC(),
		PlanetID:    planetID,
		Category:    category,
		BlockHeight: bctx.Height,
	}
	if status != "away" {
		row.Detail = payload.MustMarshal(fleetMoveDetail{FleetID: fleetID, Status: status})
		bctx.Buf.PlanetActivity = append(bctx.Buf.PlanetActivity, row)
		return nil
	}
	m := fleetMove{row: len(bctx.Buf.PlanetActivity), fleetID: fleetID}
	bctx.Buf.PlanetActivity = append(bctx.Buf.PlanetActivity, row)
	if bctx.Fleets == nil {
		// Isolated handler calls have no message boundary.
		return (&FleetActivity{moves: []fleetMove{m}}).Finish(ctx, tx, bctx.Buf)
	}
	bctx.Fleets.moves = append(bctx.Fleets.moves, m)
	return nil
}

// fleetPlanetaryDefensesSQL lists the planetary defense relationships a
// moving fleet carries for one planet: the defender rides the fleet, the
// protected struct sits on that planet. is_planetary is the pre-computed
// flag, so this never re-derives location_type per row.
//
// Anchoring on the protected struct's planet is what keeps a raid quiet
// in between: a planet-located protected struct never moves, so a fleet
// that leaves home matches only on its home planet and never on the
// enemy planets it hops through. That also makes an ownership or
// fleet-status filter redundant — this predicate is strictly narrower.
const fleetPlanetaryDefensesSQL = `
SELECT d.defending_struct_id, d.protected_struct_id
  FROM structs.struct_defender d
  JOIN structs.struct ds ON ds.id = d.defending_struct_id
  JOIN structs.struct ps ON ps.id = d.protected_struct_id
 WHERE d.is_planetary
   AND ds.location_type = 'fleet'
   AND ds.location_id   = $1
   AND ps.location_type = 'planet'
   AND ps.location_id   = $2
   AND NOT ds.is_destroyed
   AND NOT ps.is_destroyed
 ORDER BY d.defending_struct_id`

// fleetDefensePair is one carried defense relationship.
type fleetDefensePair struct{ defender, protected string }

// fleetPlanetaryDefenses collects carried defenses before their activity
// rows are buffered by the caller.
func fleetPlanetaryDefenses(ctx context.Context, tx pgx.Tx, fleetID, planetID string) ([]fleetDefensePair, error) {
	rows, err := tx.Query(ctx, fleetPlanetaryDefensesSQL, fleetID, planetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var pairs []fleetDefensePair
	for rows.Next() {
		var p fleetDefensePair
		if err := rows.Scan(&p.defender, &p.protected); err != nil {
			return nil, err
		}
		pairs = append(pairs, p)
	}
	return pairs, rows.Err()
}

// emitFleetDefensePresence emits one defense event per planetary defense
// the fleet carries for planetID — struct_defense_remove as the fleet
// leaves, struct_defense_add as it returns.
//
// Category and detail are identical to the chain-driven defense events in
// struct_attribute.go, so the webapp handles these with no change and
// cannot tell the two apart. structs.struct_defender is deliberately left
// untouched: the chain keeps the relationship across the move, so this is
// a presence signal only.
func emitFleetDefensePresence(ctx context.Context, tx pgx.Tx, bctx BlockContext, fleetID, planetID, category string) error {
	if planetID == "" {
		return nil
	}
	pairs, err := fleetPlanetaryDefenses(ctx, tx, fleetID, planetID)
	if err != nil {
		return fmt.Errorf("planetary defenses fleet=%s planet=%s: %w", fleetID, planetID, err)
	}
	for _, p := range pairs {
		if err := insertStructAttrActivity(ctx, tx, bctx, planetID, category, map[string]any{
			"defender_struct_id":  p.defender,
			"protected_struct_id": p.protected,
		}); err != nil {
			return fmt.Errorf("%s defender=%s planet=%s: %w", category, p.defender, planetID, err)
		}
	}
	return nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// buildAmbitMap assembles {space, air, land, water} as a JSON object.
// Mirrors the SQL handler's jsonb_build_object('space', v.space) || ...
// pattern. nil sub-values become JSON null literals.
func buildAmbitMap(space, air, land, water json.RawMessage) []byte {
	m := map[string]json.RawMessage{
		"space": ensureRaw(space),
		"air":   ensureRaw(air),
		"land":  ensureRaw(land),
		"water": ensureRaw(water),
	}
	return payload.MustMarshal(m)
}

func ensureRaw(r json.RawMessage) json.RawMessage {
	if len(r) == 0 {
		return json.RawMessage("null")
	}
	return r
}
