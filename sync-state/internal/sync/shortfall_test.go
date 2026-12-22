package sync

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/bank"
	"sync-state/internal/buffers"
	"sync-state/internal/events"
	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
	"sync-state/internal/rpc"
)

// A retry can repeat the same total without a single provider snapshot or
// bank transfer. Preserve each attempt even with raw mirroring disabled.
func TestV024ShortfallHistory(t *testing.T) {
	dsn := os.Getenv("INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("INTEGRATION_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	receipt := func(agreement, paid, shortfall string, meta rpc.Attribute) rpc.Event {
		detail := fmt.Sprintf(`{"providerId":"10-991091","agreementId":"%s","denom":"ualpha","requested":"18446744073709551617","paid":"%s","shortfall":"%s"}`, agreement, paid, shortfall)
		return rpc.Event{Type: "structs.structs.EventProviderRevenueShortfall", Attributes: []rpc.Attribute{
			{Key: "eventProviderRevenueShortfallDetail", Value: detail}, meta,
		}}
	}
	msg := rpc.Attribute{Key: "msg_index", Value: "3"}
	collateral := protocol.ModuleAddress("structs/Provider/Collateral/10-991091")
	earnings := protocol.ModuleAddress("structs/Provider/Earnings/10-991091")
	pay := func(amount string) rpc.Event {
		return rpc.Event{Type: "transfer", Attributes: []rpc.Attribute{
			{Key: "sender", Value: collateral}, {Key: "recipient", Value: earnings}, {Key: "amount", Value: amount + "ualpha"}, msg,
		}}
	}
	// Bank attributes remain intentionally unhandled by the game router.
	// Assert the shortfall itself never falls through to unknown logging.
	s := &Syncer{router: events.NewRouter(false)}
	const owed = "18446744073709551617"
	const remaining = "18446744073709551615"
	const h = protocol.V024TestnetHeight
	b := &BlockBundle{
		ChainID: protocol.TestnetChainID, BlockTime: time.Unix(1830000000, 0).UTC(), BlockHashHex: strings.Repeat("b", 64),
		FinalizeBlockEvents: []rpc.Event{receipt("", "0", owed, rpc.Attribute{Key: "mode", Value: "BeginBlock"})},
		TxResults: []rpc.TxResult{
			{Code: 1, Events: []rpc.Event{receipt("11-991090", "0", owed, msg)}},
			{Events: []rpc.Event{receipt("11-991091", "0", owed, msg), pay("2"), receipt("11-991092", "2", remaining, msg)}},
			// Successful collection emits no shortfall.
			{Events: []rpc.Event{pay(remaining)}},
		},
	}
	for _, height := range []int64{h - 1, h + 1} {
		b.Height = height
		matched, err := bank.MatchBlock(b.ChainID, height, b.FinalizeBlockEvents, b.TxResults)
		if err != nil {
			t.Fatal(err)
		}
		buf := buffers.New()
		var errs []events.HandlerError
		var count int
		if err := s.dispatchEvents(ctx, tx, b, matched, buf, readmodel.NewDirty(), &errs, &count, nil); err != nil {
			t.Fatalf("height %d: %v %v", height, err, errs)
		}
		_, unknown := s.router.UnknownSummary()
		for key := range unknown {
			if strings.HasPrefix(key, "structs.") {
				t.Fatalf("unhandled game event: %s", key)
			}
		}
		if len(errs) != 0 || len(buf.Ledger) != 0 {
			t.Fatalf("unexpected error or cash leg: %v %+v", errs, buf.Ledger)
		}
		if err := matched.Process(buf, b.BlockTime); err != nil {
			t.Fatal(err)
		}
		if len(buf.Ledger) != 4 || buf.Ledger[0].AmountP != "2" || buf.Ledger[1].AmountP != "2" ||
			buf.Ledger[2].AmountP != remaining || buf.Ledger[3].AmountP != remaining ||
			buf.Ledger[0].Address != collateral || buf.Ledger[1].Address != earnings {
			t.Fatalf("expected exactly two actual transfers: %+v", buf.Ledger)
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM sync_state.v024_event WHERE chain_id=$1 AND block_height=$2 AND block_hash=$3`, b.ChainID, height, strings.ToUpper(b.BlockHashHex)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if (height < h && n != 0) || (height > h && n != 3) {
			t.Fatalf("archive at height %d has %d receipts", height, n)
		}
	}
	var ok bool
	err = tx.QueryRow(ctx, `SELECT count(*)=3
        AND count(*) FILTER (WHERE phase=1 AND tx_index=-1 AND msg_index=-1 AND event_index=0 AND agreement_id IS NULL)=1
        AND count(*) FILTER (WHERE phase=2 AND tx_index=1 AND msg_index=3 AND event_index=0 AND agreement_id='11-991091')=1
        AND count(*) FILTER (WHERE phase=2 AND tx_index=1 AND msg_index=3 AND event_index=2 AND agreement_id='11-991092' AND paid=2)=1
        AND bool_and(denom='ualpha' AND requested=18446744073709551617 AND shortfall=requested-paid)
        AND count(*) FILTER (WHERE paid=0)=2
        FROM view.provider_revenue_shortfall WHERE provider_id='10-991091' AND chain_id=$1 AND block_height=$2 AND block_time=$3 AND block_hash=$4`,
		b.ChainID, b.Height, b.BlockTime, strings.ToUpper(b.BlockHashHex)).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("missing or inconsistent provider shortfall history: %v", err)
	}
}
