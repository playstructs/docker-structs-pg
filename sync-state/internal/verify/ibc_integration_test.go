package verify

import (
	"context"
	"testing"

	"sync-state/internal/protocol"
)

func TestV024IBCCoverage(t *testing.T) {
	ctx := context.Background()
	tx, err := connectPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	in := Inputs{Pool: tx, ChainID: protocol.TestnetChainID}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO sync_state.sync_cursor(chain_id,last_height,last_block_time) VALUES ($1,4795999,now())
            ON CONFLICT(chain_id) DO UPDATE SET last_height=EXCLUDED.last_height`, in.ChainID)
	if got := checkIBCLedgerCoverage(ctx, in); got.Status != StatusSkip {
		t.Fatal(got)
	}
	exec(`UPDATE sync_state.sync_cursor SET last_height=4796000 WHERE chain_id=$1`, in.ChainID)
	exec(`DELETE FROM structs.ibc_packet_event WHERE chain_id=$1 AND height=4796000`, in.ChainID)
	exec(`INSERT INTO structs.ibc_packet_event(chain_id,height,tx_index,msg_index,event_index,source_port,
        source_channel,sequence,destination_port,destination_channel,timeout_height,timeout_timestamp,
        kind,ack_success,refunded,block_time)
        SELECT $1,4796000,0,0,i,'transfer','channel-1',i,'transfer','channel-2','0-0',0,
               kind,ok,refund,now()
        FROM (VALUES (1,'send_packet',NULL,NULL),(2,'recv_packet',true,NULL),
                     (3,'acknowledge_packet',false,true),(4,'timeout_packet',NULL,true),
                     (5,'acknowledge_packet',true,false),(6,'recv_packet',false,NULL)) v(i,kind,ok,refund)`, in.ChainID)
	got := checkIBCLedgerCoverage(ctx, in)
	if got.Status != StatusFail || got.Counts["unmatched_sends"] != int64(1) ||
		got.Counts["unmatched_receives"] != int64(1) || got.Counts["unmatched_refunds"] != int64(2) ||
		got.Counts["first_unmatched_height"] != int64(4796000) {
		t.Fatal(got)
	}
	exec(`UPDATE structs.ibc_packet_event SET local_denom='ualpha',local_address='local',local_amount=7,
           ledger_event_index=8*event_index+CASE WHEN kind='send_packet' THEN 0 ELSE 1 END
           WHERE chain_id=$1 AND height=4796000 AND event_index<=4`, in.ChainID)
	// Non-null pointers alone are insufficient.
	if got := checkIBCLedgerCoverage(ctx, in); got.Status != StatusFail || got.Counts["unmatched_refunds"] != int64(2) {
		t.Fatalf("dangling links passed: %+v", got)
	}
	exec(`SET LOCAL structs.bulk_deferred='on'`)
	exec(`INSERT INTO structs.ledger(time,chain_id,block_height,tx_index,msg_index,event_index,address,counterparty,
                                   amount_p,denom,action,direction)
        SELECT block_time,chain_id,height,tx_index,-1,ledger_event_index,local_address,'module',local_amount,local_denom,
          (CASE kind WHEN 'send_packet' THEN 'ibc_sent' WHEN 'recv_packet' THEN 'ibc_received'
                 ELSE 'ibc_refunded' END)::structs.ledger_action,
          (CASE kind WHEN 'send_packet' THEN 'debit' ELSE 'credit' END)::structs.ledger_direction
        FROM structs.ibc_packet_event WHERE chain_id=$1 AND height=4796000 AND ledger_event_index IS NOT NULL`, in.ChainID)
	if got := checkIBCLedgerCoverage(ctx, in); got.Status != StatusPass {
		t.Fatal(got)
	}
	for _, change := range []string{"address='other'", "amount_p=8", "denom='other'", "direction='debit'",
		"action='ibc_received'", "msg_index=0", "block_height=4795999", "time=time+interval '1 second'"} {
		exec("SAVEPOINT bad_link")
		exec("UPDATE structs.ledger SET "+change+` WHERE chain_id=$1 AND time=now() AND tx_index=0 AND event_index=25`, in.ChainID)
		if got := checkIBCLedgerCoverage(ctx, in); got.Status != StatusFail || got.Counts["unmatched_refunds"] != int64(1) {
			t.Fatalf("missed %s: %+v", change, got)
		}
		exec("ROLLBACK TO bad_link")
	}
}
