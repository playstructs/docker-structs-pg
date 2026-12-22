package verify

import (
	"context"
	"fmt"

	"sync-state/internal/buffers"
	"sync-state/internal/db"
	"sync-state/internal/protocol"
)

// Report missing classifications without guessing the bank leg or blocking
// ingestion. A bank transfer can be valid even when its callback is ambiguous.
func checkIBCLedgerCoverage(ctx context.Context, in Inputs) CheckResult {
	cursor, err := db.ReadCursor(ctx, in.Pool, in.ChainID)
	if err != nil {
		return CheckResult{Status: StatusFail, Detail: fmt.Sprintf("read cursor: %v", err)}
	}
	if !protocol.V024Active(in.ChainID, cursor.LastHeight) {
		return CheckResult{Status: StatusSkip, Detail: "IBC classification is inactive at this cursor"}
	}
	var sends, receives, refunds, first int64
	err = in.Pool.QueryRow(ctx, `
        SELECT count(*) FILTER (WHERE p.kind='send_packet'),
               count(*) FILTER (WHERE p.kind='recv_packet'),
               count(*) FILTER (WHERE p.refunded),
               coalesce(min(p.height),0)
        FROM structs.ibc_packet_event p
        -- Parameterize the ledger lookup by the packet's exact timestamp
        -- and unique bank coordinate, allowing Timescale chunk exclusion.
        LEFT JOIN LATERAL (
            SELECT 1 AS found FROM structs.ledger l
            WHERE l.time=p.block_time AND l.chain_id=p.chain_id AND l.block_height=p.height
              AND l.tx_index=p.tx_index AND l.msg_index=-1 AND l.event_index=p.ledger_event_index
              AND l.denom=p.local_denom AND l.address=p.local_address AND l.amount_p=p.local_amount
              AND CASE p.kind
                WHEN 'send_packet' THEN l.action='ibc_sent' AND l.direction='debit' AND l.event_index % $4::int = 0
                WHEN 'recv_packet' THEN l.action='ibc_received' AND l.direction='credit' AND l.event_index % $4::int = 1
                ELSE l.action='ibc_refunded' AND l.direction='credit' AND l.event_index % $4::int = 1
              END
            LIMIT 1
        ) leg ON p.ledger_event_index IS NOT NULL
        WHERE p.chain_id=$1 AND p.height BETWEEN $2 AND $3
          AND (p.kind='send_packet' OR (p.kind='recv_packet' AND p.ack_success) OR p.refunded)
          AND leg.found IS NULL`,
		in.ChainID, protocol.V024TestnetHeight, cursor.LastHeight, buffers.LedgerLegStride).Scan(&sends, &receives, &refunds, &first)
	if err != nil {
		return CheckResult{Status: StatusFail, Detail: fmt.Sprintf("check IBC movements: %v", err)}
	}
	r := CheckResult{Status: StatusPass, Height: &cursor.LastHeight, Counts: map[string]any{
		"unmatched_sends": sends, "unmatched_receives": receives, "unmatched_refunds": refunds,
	}}
	if first > 0 {
		r.Status = StatusFail
		r.Counts["first_unmatched_height"] = first
		r.Detail = fmt.Sprintf("unmatched IBC movements starting at height %d", first)
	}
	return r
}
