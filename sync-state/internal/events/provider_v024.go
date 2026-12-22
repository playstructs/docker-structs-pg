package events

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
	"sync-state/internal/protocol"
)

func providerV024Handlers() []Handler {
	return []Handler{providerLedgerHandler{}, sweepIncompleteHandler{}}
}

var (
	reserveAmount = regexp.MustCompile(`^[0-9]{1,78}(\.[0-9]{1,18})?$`)
	wholeAmount   = regexp.MustCompile(`^[0-9]{1,78}$`)
)

// The keeper encodes a zero ledger as empty strings. NUMERIC preserves all
// 18 fractional digits. The table also checks the aggregate uint256 ceiling.
func providerAccounting(reserve, pending string) (string, string, error) {
	if reserve == "" {
		reserve = "0"
	}
	if pending == "" {
		pending = "0"
	}
	if !reserveAmount.MatchString(reserve) || !wholeAmount.MatchString(pending) {
		return "", "", fmt.Errorf("invalid provider collateral reserve or pending earnings")
	}
	return reserve, pending, nil
}

type providerLedgerHandler struct{}

func (providerLedgerHandler) CompositeKey() string { return "structs.structs.EventProviderLedger" }

func (providerLedgerHandler) Handle(ctx context.Context, tx pgx.Tx, b BlockContext, raw json.RawMessage) error {
	if !b.V024Active() {
		return fmt.Errorf("provider ledger before v0.24 activation")
	}
	p, err := payload.DecodeRequired[payload.ProviderLedger](raw,
		"providerId", "collateralReserve", "pendingEarnings", "reserveSetAside")
	if err != nil {
		return err
	}
	if p.ProviderID == "" {
		return fmt.Errorf("provider ledger: empty provider id")
	}
	reserve, pending, err := providerAccounting(p.CollateralReserve, p.PendingEarnings)
	if err != nil {
		return err
	}
	if applied, err := economyEventApplied(ctx, tx, b, "provider", p.ProviderID); err != nil || applied {
		return err
	}
	// Only protection status appears on the leaderboard. Preserve the
	// event position even if a retry leaves all amounts unchanged.
	var holdChanged *bool
	err = tx.QueryRow(ctx, `WITH changed AS (
        UPDATE structs.provider SET collateral_reserve=$2, pending_earnings=$3,
            reserve_set_aside=$4, updated_at=NOW()
        WHERE id=$1 AND (collateral_reserve,pending_earnings,reserve_set_aside)
          IS DISTINCT FROM ($2,$3,$4)
        RETURNING OLD.reserve_set_aside IS DISTINCT FROM NEW.reserve_set_aside AS flipped
    )
    SELECT COALESCE((SELECT flipped FROM changed),(SELECT false FROM structs.provider WHERE id=$1))`,
		p.ProviderID, reserve, pending, p.ReserveSetAside).Scan(&holdChanged)
	if err != nil {
		return err
	}
	if holdChanged == nil {
		return fmt.Errorf("provider ledger: missing provider %s", p.ProviderID)
	}
	if *holdChanged {
		b.Dirty.Provider(p.ProviderID)
	}
	return recordEconomyPosition(ctx, tx, b, "provider", p.ProviderID)
}

type sweepIncompleteHandler struct{}

func (sweepIncompleteHandler) CompositeKey() string { return "structs.structs.EventSweepIncomplete" }

func (sweepIncompleteHandler) Handle(ctx context.Context, tx pgx.Tx, b BlockContext, raw json.RawMessage) error {
	if !b.V024Active() {
		return fmt.Errorf("incomplete sweep before v0.24 activation")
	}
	p, err := payload.DecodeRequired[payload.SweepIncomplete](raw, "operation", "source", "destination", "providerId")
	if err != nil {
		return err
	}
	if p.Operation == "recover" && (b.MsgIndex < 0 || b.TxIndex < 0) {
		return fmt.Errorf("recovery sweep missing message coordinates")
	}
	tag, err := tx.Exec(ctx, `INSERT INTO structs.sweep_incomplete
		(chain_id,height,phase,tx_index,msg_index,event_index,operation,source,destination,provider_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10,'')) ON CONFLICT DO NOTHING`,
		b.ChainID, b.Height, int16(b.PositionPhase()), b.TxIndex, b.MsgIndex, b.EventIndex,
		p.Operation, p.Source, p.Destination, p.ProviderID)
	if err != nil || tag.RowsAffected() == 0 || p.Operation != "delete" {
		return err
	}

	// A delete can report either or both pools. Snapshot the owner before
	// EventDelete removes the offering. The keeper clears an invalid legacy
	// denomination and retains both deterministic module addresses.
	collateral := protocol.ModuleAddress("structs/Provider/Collateral/" + p.ProviderID)
	earnings := protocol.ModuleAddress("structs/Provider/Earnings/" + p.ProviderID)
	if p.Source != collateral && p.Source != earnings {
		return fmt.Errorf("sweep: unexpected source for provider %s", p.ProviderID)
	}
	tag, err = tx.Exec(ctx, `INSERT INTO structs.provider_recovery
		(provider_id,owner_id,rate_denom,collateral_address,earnings_address,deleted_height)
		SELECT id, owner, CASE WHEN rate_denom ~ '^[a-zA-Z][a-zA-Z0-9/:._-]{2,127}$' THEN rate_denom ELSE '' END,
		    $2,$3,$4 FROM structs.provider WHERE id=$1 ON CONFLICT DO NOTHING`,
		p.ProviderID, collateral, earnings, b.Height)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM structs.provider_recovery WHERE provider_id=$1)", p.ProviderID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("sweep: no original owner for provider %s", p.ProviderID)
		}
	}
	return nil
}
