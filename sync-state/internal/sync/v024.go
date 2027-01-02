package sync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/events"
	"sync-state/internal/payload"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// Read only the identifiers needed for a pre-block load snapshot. The
// handlers still validate the complete events and decide which rows changed.
// Clock and catalog changes can affect jobs without an owner event.
func guildLoadCandidates(b *BlockBundle, ordered []rpc.PositionedEvent) []string {
	var ids []string
	for _, p := range ordered {
		if p.TxIndex >= 0 && b.TxResults[p.TxIndex].Code != 0 {
			continue
		}
		switch p.Event.Type {
		case "structs.structs.EventProductionDay", "structs.structs.EventStructType":
			return nil
		case "structs.structs.EventProductionOwner":
			for _, a := range p.Event.Attributes {
				if a.Key != "snapshot" {
					continue
				}
				snapshot, err := payload.Decode[struct{ Owner struct{ PlayerID string } }]([]byte(a.Value))
				if err == nil && snapshot.Owner.PlayerID != "" {
					ids = append(ids, snapshot.Owner.PlayerID)
				}
			}
		case "structs.structs.EventGrid":
			for _, a := range p.Event.Attributes {
				if a.Key != "gridRecord" {
					continue
				}
				grid, err := payload.Decode[payload.Grid]([]byte(a.Value))
				if err == nil && (strings.HasPrefix(grid.AttributeID, "3-1-") || strings.HasPrefix(grid.AttributeID, "4-1-")) {
					ids = append(ids, grid.AttributeID[2:])
				}
			}
		}
	}
	return ids
}

// Activation runs alone even during catch-up, but its census and copies
// can be larger than a bulk window. Preserve an explicit zero timeout.
func (cfg Config) blockStatementTimeout(chainID string, height int64) time.Duration {
	if cfg.StatementTimeout > 0 && chainID == protocol.TestnetChainID && height == protocol.V024TestnetHeight {
		return max(cfg.StatementTimeout, cfg.BulkStatementTimeout)
	}
	return cfg.StatementTimeout
}

// Never defer the first refresh or span the upgrade with one bulk transaction.
func activationWindowEnd(chainID string, start, end int64) int64 {
	const h = protocol.V024TestnetHeight
	if chainID != protocol.TestnetChainID || end < h || start > h {
		return end
	}
	if start == h {
		return h
	}
	return h - 1
}

func retainV024(kind string) bool {
	name, ok := strings.CutPrefix(kind, "structs.structs.")
	if !ok {
		return false
	}
	switch name {
	case "EventProduction", "EventProductionDay", "EventProductionOwner", "EventProductionRepair",
		"EventWork", "EventHashSuccess", "EventProvider", "EventProviderLedger", "EventProviderRevenueShortfall", "EventSweepIncomplete",
		"EventFleetDepot", "EventFleetDepotShipIn", "EventFleetDepotShipOut", "EventFleetDepotImport",
		"EventFleetDepotSabotage", "EventFleetDepotListing", "EventFleetDepotConnection",
		"EventFleetDepotTreasury", "EventStructDestroyed", "EventStructDefenderClear":
		return true
	}
	return false
}

// Keep original positions, including gaps. A handler may replace a snapshot
// several times within a block. None of those writes substitute for history.
func v024Receipts(b *BlockBundle, ordered []rpc.PositionedEvent) ([][]any, error) {
	var rows [][]any
	var installed bool
	for _, p := range ordered {
		if !retainV024(p.Event.Type) || (p.TxIndex >= 0 && b.TxResults[p.TxIndex].Code != 0) {
			continue
		}
		raw, err := events.Envelope(p.Event)
		if err != nil {
			return nil, err
		}
		if p.Event.Type == "structs.structs.EventProductionDay" && p.Phase == rpc.PreBlock {
			if installed {
				return nil, fmt.Errorf("duplicate production clock in pre-block at height %d", b.Height)
			}
			installed = true
		}
		rows = append(rows, []any{b.ChainID, b.Height, strings.ToUpper(b.BlockHashHex), b.BlockTime,
			int16(p.Phase), p.TxIndex, p.MsgIndex, p.EventIndex, p.Event.Type, raw})
	}
	if b.Height == protocol.V024TestnetHeight && !installed {
		return nil, fmt.Errorf("missing v0.24 pre-block production clock at height %d; check the applied upgrade", b.Height)
	}
	return rows, nil
}

func archiveV024(ctx context.Context, tx pgx.Tx, b *BlockBundle, ordered []rpc.PositionedEvent) error {
	rows, err := v024Receipts(b, ordered)
	if err != nil || len(rows) == 0 {
		return err
	}
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"sync_state", "v024_event"},
		[]string{"chain_id", "block_height", "block_hash", "block_time", "phase", "tx_index", "msg_index", "event_index", "event_type", "payload"},
		pgx.CopyFromRows(rows))
	if err != nil {
		return fmt.Errorf("v0.24 event archive: %w", err)
	}
	return nil
}
