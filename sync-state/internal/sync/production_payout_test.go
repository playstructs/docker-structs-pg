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

// Exercise the real event router, bank correlation and ledger flush for
// a mine followed by a refinement in the same transaction.
func TestV024ProductionPayoutLedger(t *testing.T) {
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
	const h = protocol.V024TestnetHeight + 5092
	module := protocol.ModuleAddress("structs")
	vault := protocol.VaultAddress("1-991092")
	event := func(msg, kind, attr, raw string) rpc.Event {
		return rpc.Event{Type: "structs.structs.Event" + kind, Attributes: []rpc.Attribute{
			{Key: attr, Value: raw}, {Key: "msg_index", Value: msg},
		}}
	}
	const mine = `{"structId":"5-991092","planetId":"2-991092","attempt":"1","hasSolved":true,"solvedDay":"20000","progress":0}`
	const refine = `{"structId":"5-991093","planetId":"2-991092","attempt":"2","hasSolved":true,"solvedDay":"20000","progress":0}`
	credit := func(msg, slot string, kind, required int) rpc.Event {
		return event(msg, "Production", "production", fmt.Sprintf(
			`{"action":"credited","creditedStep":%d,"payout":true,"window":{"chainId":"structstestnet-111","height":"%d","day":"20000"},"production":{"playerId":"1-991092","kind":%d,"required":%d,"solvedToday":true,%s}`,
			required, h, kind, required, slot[1:]))
	}
	owner := func(msg, refinery string) rpc.Event {
		return event(msg, "ProductionOwner", "snapshot", fmt.Sprintf(
			`{"owner":{"playerId":"1-991092","mine":%s,"refine":%s},"structsLoad":"0"}`, mine, refinery))
	}
	msg := rpc.Attribute{Key: "msg_index", Value: "1"}
	amount := rpc.Attribute{Key: "amount", Value: "1000000ualpha"}
	b := &BlockBundle{ChainID: protocol.TestnetChainID, Height: h, BlockHashHex: strings.Repeat("A", 64), BlockTime: time.Unix(20000*86400, 0).UTC(),
		TxResults: []rpc.TxResult{{Events: []rpc.Event{
			event("0", "OreMine", "eventOreMineDetail", `{"playerId":"1-991092","primaryAddress":"primary-991092","amount":"1"}`),
			credit("0", mine, 1, 3), owner("0", "{}"),
			{Type: "coinbase", Attributes: []rpc.Attribute{{Key: "minter", Value: module}, amount, msg}},
			{Type: "transfer", Attributes: []rpc.Attribute{{Key: "sender", Value: module}, {Key: "recipient", Value: vault}, amount, msg}},
			event("1", "AlphaRefine", "eventAlphaRefineDetail", fmt.Sprintf(`{"playerId":"1-991092","primaryAddress":"primary-991092","amount":"1","vaultAddress":"%s"}`, vault)),
			credit("1", refine, 2, 6), owner("1", refine),
		}}},
	}
	matched, err := bank.MatchBlock(b.ChainID, b.Height, nil, b.TxResults)
	if err != nil {
		t.Fatal(err)
	}
	buf := buffers.New()
	s := &Syncer{router: events.NewRouter(false)}
	var errs []events.HandlerError
	var count int
	if err := s.dispatchEvents(ctx, tx, b, matched, buf, readmodel.NewDirty(), &errs, &count, nil); err != nil {
		t.Fatalf("%v: %+v", err, errs)
	}
	if err := matched.Process(buf, b.BlockTime); err != nil {
		t.Fatal(err)
	}
	if _, err := buf.FlushBlock(ctx, tx); err != nil {
		t.Fatal(err)
	}
	var ok bool
	err = tx.QueryRow(ctx, `SELECT count(*)=5
        AND count(*) FILTER (WHERE denom='ore' AND amount_p=1 AND address='primary-991092' AND action='mined' AND direction='credit' AND msg_index=0)=1
        AND count(*) FILTER (WHERE denom='ore' AND amount_p=1 AND address='primary-991092' AND action='refined' AND direction='debit' AND msg_index=1)=1
        AND count(*) FILTER (WHERE denom='ualpha' AND amount_p=1000000 AND address=$3 AND action='refined' AND direction='credit' AND msg_index=1)=1
        AND count(*) FILTER (WHERE denom='ualpha' AND amount_p=1000000 AND address=$4 AND action='minted' AND direction='credit')=1
        AND count(*) FILTER (WHERE denom='ualpha' AND amount_p=1000000 AND address=$4 AND action='sent' AND direction='debit')=1
        AND (SELECT count(*)=2 FROM structs.production_slot WHERE player_id='1-991092' AND solved_day=20000 AND has_solved AND progress=0)
        FROM structs.ledger WHERE chain_id=$1 AND block_height=$2 AND tx_index=0`, b.ChainID, b.Height, vault, module).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("inconsistent payout ledger or progress: %v", err)
	}
}
