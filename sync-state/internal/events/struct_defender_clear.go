package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// structDefenderClearHandler ports cache.handle_event_struct_defender_clear
// (cache-trigger-add-queue-20260121-bigly-refactor.sql:865-883).
//
// Legacy events delete two rows:
//  1. structs.struct_defender WHERE defending_struct_id = $1
//  2. structs.struct_attribute WHERE id = '5-' || $1
//
// The struct_attribute side-effect mirrors the SQL handler exactly. The
// '5-' prefix is the attribute type id for defender-related grid state
// (see structs.GET_OBJECT_TYPE). Phase 4's struct_attribute handler also
// touches these ids — we don't coordinate with it here because both
// handlers are idempotent DELETEs/UPSERTs of distinct row sets.
//
// The keeper may leave incoming registrations behind after a casualty.
// clearDestroyedDefenses removes these from the gameplay projection. A
// subsequent explicit clear only emits activity for a still-present link.
type structDefenderClearHandler struct{}

func (structDefenderClearHandler) CompositeKey() string {
	return "structs.structs.EventStructDefenderClear.structDefenderClearDetail"
}

const structDefenderClearDefenderSQL = `
DELETE FROM structs.struct_defender WHERE defending_struct_id = $1`

const structDefenderClearAttributeSQL = `
DELETE FROM structs.struct_attribute WHERE id = '5-' || $1`

const structDefenderClearPrevValSQL = `
SELECT trunc(val)::text FROM structs.struct_attribute WHERE id = '5-' || $1`

func (structDefenderClearHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.StructDefenderClear](raw)
	if err != nil {
		return err
	}
	if p.DefendingStructID == "" {
		return fmt.Errorf("struct_defender_clear: empty defending_struct_id")
	}

	if bctx.V024Active() {
		// A replayed clear for A must not remove a subsequent assignment to B.
		if !hullIDPattern.MatchString(p.ProtectedStructID) || !hullIDPattern.MatchString(p.DefendingStructID) {
			return fmt.Errorf("struct_defender_clear: invalid defender pair")
		}
		index, err := parseAttributeValue(p.ProtectedStructID[2:])
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, structDefenderClearDefenderSQL+" AND protected_struct_id=$2", p.DefendingStructID, p.ProtectedStructID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, structDefenderClearAttributeSQL+" AND val=$2", p.DefendingStructID, p.ProtectedStructID[2:])
		if err != nil {
			return err
		}
		if tag.RowsAffected() > 0 {
			return emitStructDefenseRemove(ctx, tx, bctx, index, p.DefendingStructID)
		}
		return nil
	}

	// Capture the protectedStructIndex val before the delete so the
	// struct_defense_remove emit knows which protected struct to anchor on.
	var protectedText string
	if err := tx.QueryRow(ctx, structDefenderClearPrevValSQL, p.DefendingStructID).Scan(&protectedText); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("struct_defender_clear prev val def=%s: %w", p.DefendingStructID, err)
	}

	protectedIndex, err := parseAttributeValue(protectedText)
	if err != nil {
		return fmt.Errorf("struct_defender_clear prev val def=%s: %w", p.DefendingStructID, err)
	}

	if _, err := tx.Exec(ctx, structDefenderClearDefenderSQL, p.DefendingStructID); err != nil {
		return fmt.Errorf("struct_defender_clear defender delete def=%s: %w", p.DefendingStructID, err)
	}
	tag, err := tx.Exec(ctx, structDefenderClearAttributeSQL, p.DefendingStructID)
	if err != nil {
		return fmt.Errorf("struct_defender_clear attribute delete def=%s: %w", p.DefendingStructID, err)
	}

	if tag.RowsAffected() > 0 && protectedIndex > 0 {
		if err := emitStructDefenseRemove(ctx, tx, bctx, protectedIndex, p.DefendingStructID); err != nil {
			return fmt.Errorf("struct_defender_clear defense_remove def=%s: %w", p.DefendingStructID, err)
		}
	}
	return nil
}

// clearDestroyedDefenses retires both sides of a casualty in the block
// transaction. The chain can keep a registration after its target dies,
// but it no longer represents a playable assignment. Remove only matching
// attributes and anchor each removal on the protected hull's planet.
// Both predicates on struct_defender are indexed. A single statement
// covers any number of defenders, in deterministic activity order.
func clearDestroyedDefenses(ctx context.Context, tx pgx.Tx, b BlockContext, id string) error {
	rows, err := tx.Query(ctx, `WITH removed AS (
        DELETE FROM structs.struct_defender
        WHERE protected_struct_id=$1 OR defending_struct_id=$1
        RETURNING defending_struct_id, protected_struct_id
    ), attrs AS (
        DELETE FROM structs.struct_attribute a USING removed r
        WHERE a.id='5-' || r.defending_struct_id
          AND '5-' || trunc(a.val)::text=r.protected_struct_id
    )
    SELECT r.defending_struct_id, r.protected_struct_id,
           COALESCE(CASE WHEN s.location_type='fleet' THEN f.location_id ELSE s.location_id END, '')
    FROM removed r JOIN structs.struct s ON s.id=r.protected_struct_id
    LEFT JOIN structs.fleet f ON s.location_type='fleet' AND f.id=s.location_id
    ORDER BY r.defending_struct_id`, id)
	if err != nil {
		return fmt.Errorf("remove defenses for destroyed struct %s: %w", id, err)
	}
	defer rows.Close()
	for rows.Next() {
		var defender, protected, planet string
		if err := rows.Scan(&defender, &protected, &planet); err != nil {
			return err
		}
		if planet != "" {
			if err := bufferDefenseRemoval(ctx, tx, b, planet, defender, protected); err != nil {
				return err
			}
		}
	}
	return rows.Err()
}
