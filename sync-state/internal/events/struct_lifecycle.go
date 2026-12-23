package events

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/db"
	"sync-state/internal/payload"
	"sync-state/internal/protocol"
)

var hullIDPattern = regexp.MustCompile(`^5-[1-9][0-9]*$`)

// StartDepotBlock mirrors the one-time cleanup of pre-existing grants on
// individual hulls and reserved depot keys. Run before H's ordinary grants.
func StartDepotBlock(ctx context.Context, tx pgx.Tx, b BlockContext) error {
	if !b.V024Active() || b.Height != protocol.V024TestnetHeight {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM structs.permission WHERE id LIKE '5-%' OR id LIKE '12-%'`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM structs.permission_guild_rank WHERE object_id LIKE '5-%' OR object_id LIKE '12-%'`)
	return err
}

// Check custody after all provisioning events, then match this block's
// terminal hull records with their shipment receipts.
func FinishDepotBlock(ctx context.Context, tx pgx.Tx, b BlockContext) error {
	if !b.V024Active() {
		return nil
	}
	var ids []string
	if b.Height != protocol.V024TestnetHeight && b.Dirty != nil {
		ids = b.Dirty.DepotIDs()
	}
	if err := db.CheckDepotCustody(ctx, tx, ids); err != nil {
		return fmt.Errorf("height %d: %w", b.Height, err)
	}
	var bad string
	err := tx.QueryRow(ctx, `
        SELECT COALESCE((
            SELECT a.struct_id FROM structs.struct_lifecycle a
            WHERE a.chain_id=$1 AND a.block_height=$2 AND a.action='status' AND a.status IN (256,384)
              AND NOT EXISTS (SELECT FROM structs.struct_lifecycle r
                WHERE (r.chain_id,r.block_height,r.phase,r.tx_index,r.msg_index,r.struct_id)=
                      (a.chain_id,a.block_height,a.phase,a.tx_index,a.msg_index,a.struct_id)
                  AND r.action='shipOut' AND r.status=a.status AND r.event_index>a.event_index)
            UNION ALL
            SELECT a.struct_id FROM structs.struct_lifecycle a JOIN structs.struct s ON s.id=a.struct_id
            WHERE a.chain_id=$1 AND a.block_height=$2 AND a.action='delete' AND NOT s.is_destroyed
            LIMIT 1
        ),'')`, b.ChainID, b.Height).Scan(&bad)
	if err != nil {
		return err
	}
	if bad != "" {
		return fmt.Errorf("incomplete hull lifecycle at height %d for %s", b.Height, bad)
	}
	return nil
}

func recordDepot(ctx context.Context, tx pgx.Tx, b BlockContext, action, id, receiver, hull string, raw json.RawMessage) (bool, error) {
	b.Dirty.Depot(id)
	b.Dirty.Depot(receiver)
	args := []any{b.ChainID, b.Height, int16(b.PositionPhase()), b.TxIndex, b.MsgIndex, b.EventIndex, b.BlockTime, action, id, nullIfEmpty(receiver), nullIfEmpty(hull), raw, b.DepotPaymentIndex}
	tag, err := tx.Exec(ctx, `INSERT INTO structs.fleet_depot_receipt
        (chain_id,block_height,phase,tx_index,msg_index,event_index,block_time,action,depot_id,receiver_depot_id,struct_id,detail,payment_event_index)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) ON CONFLICT DO NOTHING`, args...)
	if err != nil || tag.RowsAffected() == 1 {
		return err == nil, err
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT msg_index=$5 AND block_time=$7 AND action=$8 AND depot_id=$9
            AND receiver_depot_id IS NOT DISTINCT FROM $10 AND struct_id IS NOT DISTINCT FROM $11 AND detail=$12
            AND payment_event_index IS NOT DISTINCT FROM $13
        FROM structs.fleet_depot_receipt
        WHERE chain_id=$1 AND block_height=$2 AND phase=$3 AND tx_index=$4 AND event_index=$6`, args...).Scan(&same)
	if err != nil {
		return false, err
	}
	if !same {
		return false, fmt.Errorf("conflicting depot receipt at height %d event %d", b.Height, b.EventIndex)
	}
	return false, nil
}

// A delete is a store operation, never a separate casualty. A status clear
// remains in this log even when preserving a wreck's final status for reads.
func recordHull(ctx context.Context, tx pgx.Tx, b BlockContext, id, action string, status, cause any, raw json.RawMessage) (bool, error) {
	if !hullIDPattern.MatchString(id) {
		return false, fmt.Errorf("invalid hull %q", id)
	}
	args := []any{b.ChainID, b.Height, int16(b.PositionPhase()), b.TxIndex, b.MsgIndex, b.EventIndex, b.BlockTime, action, id, status, cause, raw}
	tag, err := tx.Exec(ctx, `INSERT INTO structs.struct_lifecycle
        (chain_id,block_height,phase,tx_index,msg_index,event_index,block_time,action,struct_id,status,cause,detail)
        VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT DO NOTHING`, args...)
	if err != nil || tag.RowsAffected() == 1 {
		return err == nil, err
	}
	var same bool
	err = tx.QueryRow(ctx, `SELECT msg_index=$5 AND block_time=$7 AND action=$8 AND struct_id=$9
            AND status IS NOT DISTINCT FROM $10 AND cause IS NOT DISTINCT FROM $11 AND detail=$12
        FROM structs.struct_lifecycle
        WHERE chain_id=$1 AND block_height=$2 AND phase=$3 AND tx_index=$4 AND event_index=$6`, args...).Scan(&same)
	if err != nil {
		return false, err
	}
	if !same {
		return false, fmt.Errorf("conflicting lifecycle at height %d event %d", b.Height, b.EventIndex)
	}
	return false, nil
}

func handleDestroyed(ctx context.Context, tx pgx.Tx, b BlockContext, raw json.RawMessage) error {
	type destruction struct {
		StructID string         `json:"structId"`
		OwnerID  string         `json:"ownerId"`
		Cause    string         `json:"cause"`
		TypeID   payload.Uint64 `json:"typeId"`
		Slot     payload.Uint64 `json:"slot"`
	}
	p, err := payload.DecodeRequired[destruction](raw, "structId", "ownerId", "cause", "typeId", "locationType", "locationId", "operatingAmbit", "slot")
	if err != nil {
		return err
	}
	switch p.Cause {
	case "combat", "trashed", "buildCancelled", "planetCompleted":
	default:
		return fmt.Errorf("unknown destruction cause %q", p.Cause)
	}
	fresh, err := recordHull(ctx, tx, b, p.StructID, "destroyed", nil, p.Cause, raw)
	if err != nil || !fresh {
		return err
	}
	// The status handler usually stamped this hull first. Verify owner and
	// type even when the row already has its terminal state.
	var found, stamped bool
	err = tx.QueryRow(ctx, `WITH matched AS (
		SELECT id FROM structs.struct WHERE id=$1 AND owner=$3 AND type::numeric=$4
	), stamp AS (
		UPDATE structs.struct SET is_destroyed=TRUE,destroyed_block=COALESCE(destroyed_block,$2)
		WHERE id IN (SELECT id FROM matched) AND (is_destroyed IS NOT TRUE OR destroyed_block IS NULL)
		RETURNING id
	) SELECT EXISTS(SELECT FROM matched), EXISTS(SELECT FROM stamp)`, p.StructID, b.Height, p.OwnerID, p.TypeID.PgValue()).Scan(&found, &stamped)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("missing destroyed hull %s or ownership mismatch", p.StructID)
	}
	if stamped {
		if err := clearDestroyedDefenses(ctx, tx, b, p.StructID); err != nil {
			return err
		}
	}
	b.Dirty.Player(p.OwnerID)
	return nil
}

func applyShipment(ctx context.Context, tx pgx.Tx, b BlockContext, p depotEvent, action string, status payload.Uint64, raw json.RawMessage) error {
	var matches bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
        SELECT FROM structs.struct WHERE id=$1 AND owner=$2 AND type=$3 AND location_id=$4 AND slot::numeric=$5 AND NOT is_destroyed
    )`, p.StructID, p.PlayerID, int(p.TypeID), p.FleetID, p.Slot.PgValue()).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%s: inconsistent live hull %s", action, p.StructID)
	}

	// Correlate by successful message and hull. Position in a block or
	// slot alone is ambiguous if a later message immediately buys a ship.
	err = tx.QueryRow(ctx, `WITH trace AS (
        SELECT event_index,action,status FROM structs.struct_lifecycle
        WHERE chain_id=$1 AND block_height=$2 AND phase=$3 AND tx_index=$4 AND msg_index=$5 AND struct_id=$6 AND event_index<$7
    )
    SELECT EXISTS (SELECT FROM trace t WHERE t.action='status' AND t.status=$8 AND
        ($9::text='shipIn' OR (
           EXISTS (SELECT FROM trace d WHERE d.action='delete' AND d.event_index<t.event_index)
           AND EXISTS (SELECT FROM trace c WHERE c.action='status' AND c.status=0 AND c.event_index>t.event_index)
        )))`, b.ChainID, b.Height, int16(b.PositionPhase()), b.TxIndex, b.MsgIndex, p.StructID, b.EventIndex, status.PgValue(), action).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		return fmt.Errorf("%s: incomplete lifecycle for %s", action, p.StructID)
	}
	fresh, err := recordHull(ctx, tx, b, p.StructID, action, status.PgValue(), nil, raw)
	if err != nil || !fresh {
		return err
	}
	b.Dirty.Player(p.PlayerID)
	if action == "shipIn" {
		return nil
	}

	// Fleet and grid snapshots already include the effects of sale. Remove
	// only the sold identity and its attachments. No destruction is implied.
	for _, stmt := range []string{
		`DELETE FROM structs.player_object WHERE object_id=$1`,
		`DELETE FROM structs.struct_defender WHERE defending_struct_id=$1 OR protected_struct_id=$1`,
		`DELETE FROM structs.struct_attribute WHERE object_id=$1`,
		`DELETE FROM structs.struct WHERE id=$1`,
	} {
		if _, err := tx.Exec(ctx, stmt, p.StructID); err != nil {
			return err
		}
	}
	return nil
}
