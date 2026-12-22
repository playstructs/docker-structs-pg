package verify

import (
	"context"
	"testing"

	"sync-state/internal/protocol"
)

func TestV024ProviderVerification(t *testing.T) {
	ctx := context.Background()
	in := Inputs{ChainID: protocol.TestnetChainID}
	const h = protocol.V024TestnetHeight
	if err := verifyProviderState(ctx, in, h-1, nil); err != nil {
		t.Fatal(err)
	}
	tx, err := connectPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	in.Pool = tx
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Compare deltas so populated test databases keep their existing rows.
	differences := func() int64 {
		t.Helper()
		counts := map[string]any{}
		err := verifyProviderState(ctx, in, h, counts)
		if len(counts) != 2 {
			t.Fatalf("provider verification failed: %v", err)
		}
		n := counts["provider_snapshot_differences"].(int64) + counts["invalid_provider_recoveries"].(int64)
		if (err == nil) != (n == 0) {
			t.Fatalf("inconsistent result %v: %v", counts, err)
		}
		return n
	}
	initial := differences()
	exec(`INSERT INTO structs.provider
		(id,owner,rate_amount,rate_denom,rate_capacity,closing,collateral_reserve,pending_earnings,reserve_set_aside)
		VALUES ('10-990703','1-1',5,'ualpha',1,true,0,0,false)`)
	exec(`INSERT INTO sync_state.v024_event
		(chain_id,block_height,block_hash,block_time,phase,tx_index,msg_index,event_index,event_type,payload)
		VALUES ($1,$2,repeat('A',64),now(),0,-1,-1,990703,'structs.structs.EventProvider',
		 '{"provider":{"id":"10-990703","owner":"1-1","rate":{"amount":"5","denom":"ualpha"},
		   "rateCapacity":"0","closing":true,"collateralReserve":"","pendingEarnings":"","reserveSetAside":false}}'),
		 ($1,$2,repeat('A',64),now(),0,-1,-1,990704,'structs.structs.EventProviderLedger',
		 '{"providerId":"10-990703","collateralReserve":"0.000000000000000001","pendingEarnings":"2","reserveSetAside":true}')`, in.ChainID, h)
	exec(`INSERT INTO sync_state.economy_event_position(family,entity_id,height,phase,tx_index,event_index)
		VALUES ('provider','10-990703',$1,0,-1,990703)`, h)
	check := func(want int64) {
		t.Helper()
		if got := differences() - initial; got != want {
			t.Fatalf("got %d extra provider discrepancies, want %d", got, want)
		}
	}
	check(0)
	exec(`UPDATE sync_state.economy_event_position SET event_index=990704
		WHERE family='provider' AND entity_id='10-990703'`)
	check(1)
	exec(`UPDATE structs.provider SET collateral_reserve=0.000000000000000001,pending_earnings=2,reserve_set_aside=true WHERE id='10-990703'`)
	check(0)
	exec(`UPDATE structs.provider SET rate_capacity=2 WHERE id='10-990703'`)
	check(1)
	exec(`DELETE FROM structs.provider WHERE id='10-990703'`)
	exec(`INSERT INTO structs.provider_recovery(provider_id,owner_id,rate_denom,collateral_address,earnings_address,deleted_height)
		VALUES ('10-990703','1-1','ualpha','pool1','pool2',$1)`, h)
	check(1)
	exec(`INSERT INTO structs.sweep_incomplete(chain_id,height,phase,tx_index,msg_index,event_index,operation,source,destination,provider_id)
		VALUES ($1,$2,2,990703,0,0,'delete','pool1','vault','10-990703')`, in.ChainID, h)
	check(0)
}
