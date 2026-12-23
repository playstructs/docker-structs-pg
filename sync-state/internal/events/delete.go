package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/objecttype"
	"sync-state/internal/payload"
)

// deleteHandler applies structs.structs.EventDelete.objectId. v0.21.0
// emits this for expired agreements and torn-down allocations/providers.
// Without it, api_leaderboard_provider.agreement_count and entity
// leaderboards stay stale after the upgrade block.
type deleteHandler struct{}

var regexpInfusionDestination = regexp.MustCompile(`^[35]-[1-9][0-9]*$`)

func (deleteHandler) CompositeKey() string {
	return "structs.structs.EventDelete.objectId"
}

func (deleteHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	id, err := decodeDeleteObjectID(raw)
	if err != nil {
		return err
	}
	if strings.Count(id, "-") > 1 {
		return deleteInfusion(ctx, tx, bctx, id)
	}
	kind, _, _, err := objecttype.Parse(id)
	if err != nil {
		return fmt.Errorf("%w: delete: %v", ErrSkipWithWarn, err)
	}

	// Structs are tombstones: EventDelete stamps is_destroyed and
	// leaves the row so /api/struct/player/{id} can keep corpses
	// through STRUCT_SWEEP_DELAY. Other types still delete.
	keepPlayerObject := false

	switch kind {
	case objecttype.Agreement:
		var provider *string
		if err := tx.QueryRow(ctx, `SELECT provider_id FROM structs.agreement WHERE id = $1`, id).Scan(&provider); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("delete agreement lookup %s: %w", id, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.agreement WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete agreement %s: %w", id, err)
		}
		if provider != nil {
			bctx.Dirty.Provider(*provider)
		}
	case objecttype.Provider:
		if bctx.V024Active() {
			if applied, err := economyEventApplied(ctx, tx, bctx, "provider", id); err != nil || applied {
				return err
			}
			if err := recordEconomyPosition(ctx, tx, bctx, "provider", id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.player_object WHERE object_id IN (SELECT id FROM structs.agreement WHERE provider_id = $1)`, id); err != nil {
			return fmt.Errorf("delete provider agreement sidecars %s: %w", id, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.agreement WHERE provider_id = $1`, id); err != nil {
			return fmt.Errorf("delete provider agreements %s: %w", id, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.provider WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete provider %s: %w", id, err)
		}
		bctx.Dirty.Provider(id)
	case objecttype.Allocation:
		rows, err := tx.Query(ctx, `SELECT DISTINCT provider_id FROM structs.agreement WHERE allocation_id = $1 AND provider_id IS NOT NULL`, id)
		if err != nil {
			return fmt.Errorf("delete allocation providers %s: %w", id, err)
		}
		var providers []string
		for rows.Next() {
			var provider string
			if err := rows.Scan(&provider); err != nil {
				rows.Close()
				return fmt.Errorf("delete allocation providers %s: %w", id, err)
			}
			providers = append(providers, provider)
		}
		scanErr := rows.Err()
		rows.Close()
		if scanErr != nil {
			return fmt.Errorf("delete allocation providers %s: %w", id, scanErr)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.player_object WHERE object_id IN (SELECT id FROM structs.agreement WHERE allocation_id = $1)`, id); err != nil {
			return fmt.Errorf("delete allocation agreement sidecars %s: %w", id, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.agreement WHERE allocation_id = $1`, id); err != nil {
			return fmt.Errorf("delete allocation agreements %s: %w", id, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.allocation WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete allocation %s: %w", id, err)
		}
		for _, provider := range providers {
			bctx.Dirty.Provider(provider)
		}
	case objecttype.Reactor:
		if _, err := tx.Exec(ctx, `DELETE FROM structs.reactor WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete reactor %s: %w", id, err)
		}
		bctx.Dirty.Reactor(id)
	case objecttype.Substation:
		if _, err := tx.Exec(ctx, `DELETE FROM structs.substation WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete substation %s: %w", id, err)
		}
		bctx.Dirty.GridObject(id)
	case objecttype.Guild:
		if _, err := tx.Exec(ctx, `DELETE FROM structs.guild WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete guild %s: %w", id, err)
		}
		bctx.Dirty.Guild(id)
	case objecttype.Player:
		var guild, station *string
		err := tx.QueryRow(ctx, `DELETE FROM structs.player WHERE id = $1 RETURNING guild_id, substation_id`, id).Scan(&guild, &station)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("delete player %s: %w", id, err)
		}
		bctx.Dirty.GuildMetrics(derefStr(guild))
		bctx.Dirty.Substation(derefStr(station))
		bctx.Dirty.Player(id)
	case objecttype.Planet:
		if _, err := tx.Exec(ctx, `DELETE FROM structs.planet WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete planet %s: %w", id, err)
		}
	case objecttype.Struct:
		if bctx.V024Active() {
			// A sale also emits EventDelete before its terminal and clear
			// statuses. Keep the hull until the receipt confirms retirement.
			detail, err := json.Marshal(payload.Delete{ObjectID: id})
			if err != nil {
				return err
			}
			_, err = recordHull(ctx, tx, bctx, id, "delete", nil, nil, detail)
			return err
		}
		tag, err := tx.Exec(ctx, structDeleteTombstoneSQL, id, bctx.Height)
		if err != nil {
			return fmt.Errorf("tombstone struct %s: %w", id, err)
		}
		if tag.RowsAffected() > 0 {
			if err := clearDestroyedDefenses(ctx, tx, bctx, id); err != nil {
				return err
			}
		}
		keepPlayerObject = true
	case objecttype.Fleet:
		if _, err := tx.Exec(ctx, `DELETE FROM structs.fleet WHERE id = $1`, id); err != nil {
			return fmt.Errorf("delete fleet %s: %w", id, err)
		}
	default:
		return fmt.Errorf("%w: delete: unsupported object type %s for %s", ErrSkipWithWarn, kind, id)
	}

	if !keepPlayerObject {
		if _, err := tx.Exec(ctx, `DELETE FROM structs.player_object WHERE object_id = $1`, id); err != nil {
			return fmt.Errorf("delete player_object %s: %w", id, err)
		}
	}
	return nil
}

func deleteInfusion(ctx context.Context, tx pgx.Tx, bctx BlockContext, id string) error {
	parts := strings.Split(id, "-")
	if len(parts) != 3 || (parts[0] != "3" && parts[0] != "5") || parts[2] == "" {
		return fmt.Errorf("delete: malformed infusion id %q", id)
	}
	destination := parts[0] + "-" + parts[1]
	if !regexpInfusionDestination.MatchString(destination) {
		return fmt.Errorf("delete: malformed infusion destination %q", destination)
	}
	p := payload.Infusion{DestinationID: destination, Address: parts[2]}
	if applied, err := infusionEventApplied(ctx, tx, bctx, p); err != nil || applied {
		return err
	}
	var owner *string
	err := tx.QueryRow(ctx, `DELETE FROM structs.infusion WHERE destination_id=$1 AND address=$2
        RETURNING COALESCE(NULLIF(owner_id,''),player_id)`, destination, p.Address).Scan(&owner)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if _, err := tx.Exec(ctx, infusionPositionUpsertSQL, destination, p.Address,
		bctx.Height, bctx.TxIndex, bctx.EventIndex, int16(bctx.PositionPhase())); err != nil {
		return err
	}
	if owner != nil {
		dirtyOwner(bctx, *owner)
	}
	bctx.Dirty.Address(p.Address)
	if parts[0] == "3" {
		bctx.Dirty.Reactor(destination)
		bctx.Dirty.NativeAddress(p.Address)
	}
	// Removing a position never refunds burned fuel or creates a bank credit.
	return nil
}

// structDeleteTombstoneSQL marks the struct destroyed without removing
// the row. destroyed_block stays if the status handler already stamped
// the actual destroy height; EventDelete fills it only when missing.
const structDeleteTombstoneSQL = `
UPDATE structs.struct
   SET is_destroyed    = TRUE,
       destroyed_block = COALESCE(destroyed_block, $2)
 WHERE id = $1 AND (is_destroyed IS NOT TRUE OR destroyed_block IS NULL)`

func decodeDeleteObjectID(raw json.RawMessage) (string, error) {
	raw = payload.UnwrapJSONString(raw)
	p, err := payload.Decode[payload.Delete](raw)
	if err == nil && p.ObjectID != "" {
		return strings.Trim(p.ObjectID, `"`), nil
	}
	var id string
	if uerr := json.Unmarshal(raw, &id); uerr == nil && id != "" {
		return strings.Trim(id, `"`), nil
	}
	if err != nil {
		return "", err
	}
	return "", fmt.Errorf("delete: empty objectId")
}
