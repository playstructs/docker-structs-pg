package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/buffers"
	"sync-state/internal/objecttype"
	"sync-state/internal/payload"
)

// structAttributeHandler ports cache.handle_event_struct_attribute, final
// form in cache-trigger-add-queue-20260207-add-destroyed-block.sql:5-93.
//
// attributeId grammar: "{attrType}-{objectTypeId}-{objectIndex}[-{subIndex}]"
//
//   - attrType        (split_part 1) — 0..6 (label table below).
//   - objectTypeId    (split_part 2) — 0..11 (objecttype labels).
//   - objectIndex     (split_part 3) — numeric index for the struct.
//   - subIndex        (split_part 4) — optional, defaults to 0.
//
// "" or numeric 0 → UPSERT val=0 (keep-zero), except v0.24 paired defense
// clears and attrType 1 (status):
// a clear is ignored so corpses keep the destroyed bit for STRUCT_SWEEP_DELAY
// (/api/struct/player/{id} uses COALESCE(sa_status.val, 0)). If the upsert
// actually wrote (rowcount > 0):
//
//   - attrType 0 (health) → append to stat_struct_health (including the
//     zero sentinel so consumers see the clear).
//   - attrType 1 (status) → append to stat_struct_status AND, if
//     bit 32 (destroyed flag) is set, UPDATE structs.struct
//     setting is_destroyed=true and destroyed_block=bctx.Height.
//   - attrType 5 with oldVal > 0 and newVal == 0 → struct_defense_remove.
//
// Note on destroyed_block: the SQL reads
// `(SELECT height FROM structs.current_block LIMIT 1)`. We use
// bctx.Height instead — it's the height of the block currently being
// processed, which is exactly what current_block will be set to once
// the per-block tx commits. No race, no extra round trip.
type structAttributeHandler struct{}

func (structAttributeHandler) CompositeKey() string {
	return "structs.structs.EventStructAttribute.structAttributeRecord"
}

// structAttrLabels mirrors the SQL CASE on lines 57-65 of the 20260207
// migration. Indexed by attrType (split_part 1).
var structAttrLabels = [...]string{
	"health",               // 0
	"status",               // 1
	"blockStartBuild",      // 2
	"blockStartOreMine",    // 3 leftover after v0.21.0; live clock is planet attr 12
	"blockStartOreRefine",  // 4 leftover after v0.21.0; live clock is planet attr 13
	"protectedStructIndex", // 5
	"typeCount",            // 6
}

// structDestroyedBit is the status bitmask that, when set, indicates the
// struct has been destroyed. Same constant the SQL uses on line 82
// (`(value & 32) > 0`) and the same bit view-struct.sql:51 keys
// `view.struct_status.destroyed` off of.
const structDestroyedBit = 32

// PostgreSQL 18 RETURNING OLD captures the previous value in the same
// statement as the write. A new row starts at zero; unchanged rows return
// no result and produce no stats or activity.
const structAttributeUpsertSQL = `
INSERT INTO structs.struct_attribute (
    id, object_id, object_type, sub_index, attribute_type, val, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, NOW())
ON CONFLICT (id) DO UPDATE
   SET val        = EXCLUDED.val,
       updated_at = EXCLUDED.updated_at
 WHERE structs.struct_attribute.val IS DISTINCT FROM EXCLUDED.val
 RETURNING CASE WHEN OLD.id IS NULL THEN '0' ELSE trunc(OLD.val)::text END`

// stat_struct_health / stat_struct_status emits move through the
// per-block buffer (see internal/buffers); the legacy SQL constants
// were removed when the bulk-COPY path landed.

// structDestroyedUpdateSQL applies the destruction stamp when a status
// upsert lands a value with bit 32 set. A lifecycle receipt can already
// have stamped the row in the same block.
const structDestroyedUpdateSQL = `
UPDATE structs.struct
   SET is_destroyed     = TRUE,
       destroyed_block  = $2
 WHERE id = $1 AND (is_destroyed IS NOT TRUE OR destroyed_block IS DISTINCT FROM $2)`

func (structAttributeHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.StructAttribute](raw)
	if err != nil {
		return err
	}
	if p.AttributeID == "" {
		return fmt.Errorf("struct_attribute: empty attributeId")
	}
	attrType, objTypeID, objIndex, subIndex, err := parseStructAttributeID(p.AttributeID)
	if err != nil {
		return fmt.Errorf("struct_attribute: %w", err)
	}

	rawObjectID := strconv.Itoa(objTypeID) + "-" + strconv.Itoa(objIndex)

	// Empty or "0" → val 0; keep the row so updated_since sees clears.
	val, err := parseAttributeValue(p.Value)
	if err != nil {
		return fmt.Errorf("struct_attribute: invalid val %q for id=%s: %w", p.Value, p.AttributeID, err)
	}

	if bctx.Work != nil && objTypeID == int(objecttype.Struct) && (attrType == 2 || (attrType == 1 && val == 1)) {
		bctx.Work.targets[rawObjectID] = struct{}{}
	}
	if bctx.V024Active() && attrType == 1 && objTypeID == int(objecttype.Struct) {
		fresh, err := recordHull(ctx, tx, bctx, rawObjectID, "status", payload.Uint64(val).PgValue(), nil, raw)
		if err != nil || !fresh {
			return err
		}
	}

	// The keeper sends a pair-specific clear before clearing the reverse
	// index. The unscoped zero cannot identify the former target. Ignore
	// it so it neither recreates a deleted row nor erases a newer link.
	if bctx.V024Active() && attrType == 5 && objTypeID == int(objecttype.Struct) && val == 0 {
		return nil
	}

	// Status clear would make /api/struct/player/{id} report COALESCE(0)
	// as alive/unbuilt during STRUCT_SWEEP_DELAY. Leave the last status.
	if attrType == 1 && val == 0 {
		return nil
	}

	objTypeLabel := ""
	if k, ok := objecttype.FromID(objTypeID); ok {
		objTypeLabel = k.Label()
	}
	attrLabel := structAttrLabelFor(attrType)

	var oldText string
	err = tx.QueryRow(ctx, structAttributeUpsertSQL,
		p.AttributeID,
		rawObjectID,
		nullIfEmpty(objTypeLabel),
		subIndex,
		nullIfEmpty(attrLabel),
		payload.Uint64(val).PgValue(),
	).Scan(&oldText)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("struct_attribute upsert id=%s: %w", p.AttributeID, err)
	}
	oldVal, err := parseAttributeValue(oldText)
	if err != nil {
		return fmt.Errorf("struct_attribute prev id=%s: %w", p.AttributeID, err)
	}

	switch attrType {
	case 0: // health (including zero sentinel on clear)
		bctx.Buf.StatStructHealth = append(bctx.Buf.StatStructHealth, buffers.StatRow{
			Time:        bctx.BlockTime.UTC(),
			ObjectIndex: objIndex,
			Value:       strconv.FormatUint(val, 10),
			BlockHeight: bctx.Height,
		})
	case 1: // status
		bctx.Buf.StatStructStatus = append(bctx.Buf.StatStructStatus, buffers.StatRow{
			Time:        bctx.BlockTime.UTC(),
			ObjectIndex: objIndex,
			Value:       strconv.FormatUint(val, 10),
			BlockHeight: bctx.Height,
		})
		if val&structDestroyedBit != 0 {
			tag, err := tx.Exec(ctx, structDestroyedUpdateSQL, rawObjectID, bctx.Height)
			if err != nil {
				return fmt.Errorf("struct_attribute destroy stamp id=%s: %w", rawObjectID, err)
			}
			if tag.RowsAffected() > 0 {
				if err := clearDestroyedDefenses(ctx, tx, bctx, rawObjectID); err != nil {
					return err
				}
			}
		}
	}

	if err := emitStructAttributeActivity(ctx, tx, bctx, attrType, oldVal, val, rawObjectID); err != nil {
		return fmt.Errorf("struct_attribute: emit activity id=%s: %w", p.AttributeID, err)
	}
	return nil
}

// emitStructAttributeActivity is the INSERT/UPDATE side of
// PLANET_ACTIVITY_STRUCT_ATTRIBUTE (cache-trigger-planet-activity-
// struct-attribute-20260118-fix-bad-location.sql:50-132). Each case is
// the SQL trigger's per-attribute_type branch, ported 1:1 with the
// IS NOT NULL guard the SQL added in the 20260118 fix.
//
// Note: the SQL omits a struct_health row on val-zero (we send "value=0"
// only as a stat). We match. protectedStructIndex going to 0 still emits
// struct_defense_remove via the oldVal > 0 branch below.
func emitStructAttributeActivity(ctx context.Context, tx pgx.Tx, bctx BlockContext, attrType int, oldVal, newVal uint64, structID string) error {
	switch attrType {
	case 0: // health
		if newVal == 0 {
			return nil // zero is stat-only; matches legacy SQL
		}
		return emitStructAttributeOnStructPlanet(ctx, tx, bctx, structID, "struct_health", map[string]any{
			"struct_id":  structID,
			"health":     newVal,
			"health_old": oldVal,
		})
	case 1: // status
		return emitStructAttributeOnStructPlanet(ctx, tx, bctx, structID, "struct_status", map[string]any{
			"struct_id":  structID,
			"status":     newVal,
			"status_old": oldVal,
		})
	case 2: // blockStartBuild
		return emitStructAttributeOnStructPlanet(ctx, tx, bctx, structID, "struct_block_build_start", map[string]any{
			"struct_id": structID,
			"block":     newVal,
		})
	case 3, 4:
		// v0.21.0: ore mine/refine clocks live on planet attrs 12/13.
		// Struct attrs 3/4 are still upserted (including val=0 clears) so
		// leftover rows stay addressable, but they no longer emit grass.
		return nil
	case 5: // protectedStructIndex
		if oldVal > 0 {
			if err := emitStructDefenseRemove(ctx, tx, bctx, oldVal, structID); err != nil {
				return err
			}
		}
		if newVal > 0 {
			if err := emitStructDefenseAdd(ctx, tx, bctx, newVal, structID); err != nil {
				return err
			}
		}
	case 6: // typeCount — SQL says "Nothing to do here"
	}
	return nil
}

// emitStructAttributeOnStructPlanet anchors the activity on the planet
// the struct currently sits on. Uses getActivityLocationID (Go port of
// structs.GET_ACTIVITY_LOCATION_ID). Honors the SQL's IS NOT NULL guard:
// if the struct isn't yet known to the indexer (no planet resolution),
// skip the emit cleanly — SQL would NULL-trip and silently lose the row.
func emitStructAttributeOnStructPlanet(ctx context.Context, tx pgx.Tx, bctx BlockContext, structID, category string, detail map[string]any) error {
	planetID, err := getActivityLocationID(ctx, tx, structID)
	if err != nil {
		return fmt.Errorf("resolve planet for struct=%s: %w", structID, err)
	}
	if planetID == "" {
		return nil
	}
	return insertStructAttrActivity(ctx, tx, bctx, planetID, category, detail)
}

// emitStructDefenseRemove / emitStructDefenseAdd emit defense events
// anchored on the planet of the *protected* struct (not the defender).
// The protected struct ID is reconstructed as "5-{val}" — same string
// concat the SQL does (`'5-' || OLD.val` / `'5-' || NEW.val`).
func emitStructDefenseRemove(ctx context.Context, tx pgx.Tx, bctx BlockContext, protectedIndex uint64, defenderStructID string) error {
	protectedStructID := "5-" + strconv.FormatUint(protectedIndex, 10)
	planetID, err := getActivityLocationID(ctx, tx, protectedStructID)
	if err != nil {
		return fmt.Errorf("resolve planet for protected=%s: %w", protectedStructID, err)
	}
	if planetID == "" {
		return nil
	}
	return bufferDefenseRemoval(ctx, tx, bctx, planetID, defenderStructID, protectedStructID)
}

func bufferDefenseRemoval(ctx context.Context, tx pgx.Tx, bctx BlockContext, planetID, defenderStructID, protectedStructID string) error {
	return insertStructAttrActivity(ctx, tx, bctx, planetID, "struct_defense_remove", map[string]any{
		"defender_struct_id":  defenderStructID,
		"protected_struct_id": protectedStructID,
	})
}

func emitStructDefenseAdd(ctx context.Context, tx pgx.Tx, bctx BlockContext, protectedIndex uint64, defenderStructID string) error {
	protectedStructID := "5-" + strconv.FormatUint(protectedIndex, 10)
	planetID, err := getActivityLocationID(ctx, tx, protectedStructID)
	if err != nil {
		return fmt.Errorf("resolve planet for protected=%s: %w", protectedStructID, err)
	}
	if planetID == "" {
		return nil
	}
	return insertStructAttrActivity(ctx, tx, bctx, planetID, "struct_defense_add", map[string]any{
		"defender_struct_id":  defenderStructID,
		"protected_struct_id": protectedStructID,
	})
}

func insertStructAttrActivity(ctx context.Context, tx pgx.Tx, bctx BlockContext, planetID, category string, detail map[string]any) error {
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("detail marshal: %w", err)
	}
	bctx.Buf.PlanetActivity = append(bctx.Buf.PlanetActivity, buffers.PlanetActivityRow{
		Time:        bctx.BlockTime.UTC(),
		PlanetID:    planetID,
		Category:    category,
		Detail:      detailJSON,
		BlockHeight: bctx.Height,
	})
	return nil
}

// parseStructAttributeID splits "{attrType}-{objTypeId}-{objIndex}[-{subIndex}]"
// into ints. subIndex is optional and defaults to 0 (matches the SQL CASE
// on line 55: `WHEN ” THEN 0 ELSE … END`).
func parseStructAttributeID(id string) (attrType, objTypeID, objIndex, subIndex int, err error) {
	a := splitPart(id, "-", 1)
	b := splitPart(id, "-", 2)
	c := splitPart(id, "-", 3)
	d := splitPart(id, "-", 4)
	if a == "" || b == "" || c == "" {
		return 0, 0, 0, 0, fmt.Errorf("attributeId %q: expected at least three dash-separated parts", id)
	}
	if attrType, err = strconv.Atoi(a); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("attributeId %q: attrType: %w", id, err)
	}
	if objTypeID, err = strconv.Atoi(b); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("attributeId %q: objTypeId: %w", id, err)
	}
	if objIndex, err = strconv.Atoi(c); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("attributeId %q: objIndex: %w", id, err)
	}
	if d == "" {
		subIndex = 0
	} else if subIndex, err = strconv.Atoi(d); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("attributeId %q: subIndex: %w", id, err)
	}
	return
}

// structAttrLabelFor returns the SQL CASE label for the given attrType,
// or "" if out of range (paired with nullIfEmpty for SQL-NULL parity).
func structAttrLabelFor(attrType int) string {
	if attrType < 0 || attrType >= len(structAttrLabels) {
		return ""
	}
	return structAttrLabels[attrType]
}
