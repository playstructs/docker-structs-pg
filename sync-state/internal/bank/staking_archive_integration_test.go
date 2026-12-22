package bank

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/buffers"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// TestStakingArchiveReplay compares the live writer with the historical
// repair on a populated clone. Start from raw receipts, so a missing pool
// row cannot disappear from the test's input. No writes or temporary tables.
func TestStakingArchiveReplay(t *testing.T) {
	if os.Getenv("STAKING_ARCHIVE_REPLAY") != "1" {
		t.Skip("set STAKING_ARCHIVE_REPLAY=1 on a populated clone")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	tx, err := connect(t).BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	const chain = protocol.TestnetChainID
	type receipt struct {
		Height    int64
		Tx, Event int
		Time      time.Time
	}
	rows, err := tx.Query(ctx, `
		SELECT a.height,coalesce(a.tx_index,-1),a.event_index,
			(SELECT b.block_time FROM sync_state.raw_blocks b JOIN sync_state.block_log l
			 USING(chain_id,height,block_hash,block_time) WHERE b.chain_id=a.chain_id AND b.height=a.height)
		FROM sync_state.raw_attributes a
		WHERE a.chain_id=$1 AND a.composite_key IN
			('delegate.amount','create_validator.amount','complete_unbonding.amount')
		  AND a.value NOT IN ('','0ualpha')
		ORDER BY a.height,a.tx_index,a.event_index`, chain)
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[receipt])
	if err != nil || len(receipts) == 0 {
		t.Fatalf("archive receipts=%d: %v", len(receipts), err)
	}
	counts := make(map[string]int)
	for _, r := range receipts {
		var finalize []rpc.Event
		txs := make([]rpc.TxResult, r.Tx+1)
		if r.Tx >= 0 {
			err = tx.QueryRow(ctx, `SELECT raw_json FROM sync_state.raw_tx_results
				WHERE chain_id=$1 AND height=$2 AND tx_index=$3 AND code=0`,
				chain, r.Height, r.Tx).Scan(&txs[r.Tx])
		} else {
			err = tx.QueryRow(ctx, `
				SELECT jsonb_agg(jsonb_build_object('type',e.event_type,'attributes',(
					SELECT jsonb_agg(jsonb_build_object('key',a.key,'value',a.value))
					FROM sync_state.raw_attributes a
					WHERE a.chain_id=e.chain_id AND a.height=e.height AND a.tx_index IS NULL
					  AND a.event_index=e.event_index)) ORDER BY e.event_index)
				FROM sync_state.raw_events e
				WHERE e.chain_id=$1 AND e.height=$2 AND e.tx_index IS NULL`, chain, r.Height).Scan(&finalize)
		}
		if err != nil {
			t.Fatalf("read %+v: %v", r, err)
		}
		buf := buffers.New()
		if err := ProcessBlock(buf, r.Height, r.Time, chain, finalize, txs); err != nil {
			t.Fatalf("replay %+v: %v", r, err)
		}
		base := buffers.EncodeLedgerEventIndex(r.Event, 0)
		var got []buffers.LedgerRow
		for _, row := range buf.Ledger {
			if row.MsgIndex == -1 && row.TxIndex == r.Tx && row.EventIndex/buffers.LedgerLegStride == r.Event {
				got = append(got, row)
			}
		}
		rows, err := tx.Query(ctx, `
			SELECT address,counterparty,trim_scale(amount_p)::text,block_height,time,action::text,
			       direction::text,denom,chain_id,tx_index,msg_index,event_index
			FROM structs.ledger WHERE time=$1 AND chain_id=$2 AND tx_index=$3 AND msg_index=-1
			  AND event_index BETWEEN $4 AND $5 ORDER BY event_index`,
			r.Time, chain, r.Tx, base, base+buffers.LedgerLegStride-1)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := pgx.CollectRows(rows, pgx.RowToStructByPos[buffers.LedgerRow])
		if err != nil || len(stored) != 4 || len(got) != 4 {
			t.Fatalf("%+v: stored=%d replayed=%d err=%v", r, len(stored), len(got), err)
		}
		for i := range got {
			if got[i] != stored[i] {
				t.Fatalf("%+v leg %d: stored=%+v replayed=%+v", r, i, stored[i], got[i])
			}
		}
		counts[got[3].Address+" "+got[3].Direction]++
	}
	t.Logf("%d staking receipts, %d exact ledger rows, pool movements %v", len(receipts), 4*len(receipts), counts)
}
