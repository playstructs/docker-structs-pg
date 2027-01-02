package sync

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"sync-state/internal/buffers"
	"sync-state/internal/db"
	"sync-state/internal/events"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
	"sync-state/internal/timing"
)

func TestV024BlockStatementTimeout(t *testing.T) {
	const h = protocol.V024TestnetHeight
	const chain = protocol.TestnetChainID
	withEnv(t, map[string]string{"SYNC_STATE_STATEMENT_TIMEOUT": "", "SYNC_STATE_BULK_STATEMENT_TIMEOUT": ""})
	cfg := LoadConfig(nil)
	for _, tc := range []struct {
		chain  string
		height int64
		want   time.Duration
	}{
		{chain, h - 1, time.Minute}, {chain, h, 5 * time.Minute},
		{chain, h + 1, time.Minute}, {"other", h, time.Minute},
	} {
		if got := cfg.blockStatementTimeout(tc.chain, tc.height); got != tc.want {
			t.Errorf("%s at %d: got %s, want %s", tc.chain, tc.height, got, tc.want)
		}
	}
	for _, tc := range []struct {
		stream, bulk, want time.Duration
	}{
		{0, 5 * time.Minute, 0},
		{time.Minute, 0, time.Minute},
		{10 * time.Minute, 5 * time.Minute, 10 * time.Minute},
		{time.Minute, 7 * time.Minute, 7 * time.Minute},
	} {
		cfg := Config{StatementTimeout: tc.stream, BulkStatementTimeout: tc.bulk}
		if got := cfg.blockStatementTimeout(chain, h); got != tc.want {
			t.Errorf("%+v got %s", tc, got)
		}
	}
}

func TestV024Windows(t *testing.T) {
	const h = 4796000
	const chain = "structstestnet-111"
	s := &Syncer{chainID: chain}
	if err := s.applyBulkWindow(context.Background(), []*BlockBundle{{Height: h - 1}, {Height: h}, {Height: h + 1}}, h+1); err == nil {
		t.Fatal("bulk transaction accepted the migration block")
	}
	if protocol.V024Active(chain, h-1) || !protocol.V024Active(chain, h) || !protocol.V024Active(chain, h+1) || protocol.V024Active("other", h) {
		t.Fatal("v0.24 activation changed")
	}
	for _, tc := range []struct {
		chain            string
		start, end, want int64
	}{
		{chain, h - 100, h - 10, h - 10}, {chain, h - 100, h, h - 1}, {chain, h - 1, h + 100, h - 1},
		{chain, h, h + 50, h}, {chain, h + 1, h + 50, h + 50}, {"other", h - 1, h + 2, h + 2},
	} {
		if got := activationWindowEnd(tc.chain, tc.start, tc.end); got != tc.want {
			t.Errorf("%+v got %d", tc, got)
		}
	}
}

func v024Clock() rpc.Event {
	return rpc.Event{Type: "structs.structs.EventProductionDay", Attributes: []rpc.Attribute{
		{Key: "clock", Value: `{"chainId":"structstestnet-111","day":"20000","version":1,"rules":{"work":"600000000","windowSeconds":86400,"mineSteps":3,"refineSteps":6}}`},
	}}
}

func TestGuildLoadCandidates(t *testing.T) {
	event := func(kind, key, value string) rpc.Event {
		return rpc.Event{Type: "structs.structs." + kind, Attributes: []rpc.Attribute{{Key: key, Value: value}}}
	}
	b := &BlockBundle{TxResults: []rpc.TxResult{
		{Events: []rpc.Event{
			event("EventProductionOwner", "snapshot", `{"owner":{"playerId":"1-20"}}`),
			event("EventGrid", "gridRecord", `{"attributeId":"4-1-20","value":"25000"}`),
			event("EventGrid", "gridRecord", `"{\"attributeId\":\"3-1-21\",\"value\":\"\"}"`),
			event("EventGrid", "gridRecord", `{"attributeId":"2-1-22"}`),
			event("EventGrid", "gridRecord", `{"attributeId":"3-4-23"}`),
		}},
		{Code: 1, Events: []rpc.Event{event("EventProductionOwner", "snapshot", `{"owner":{"playerId":"1-24"}}`)}},
	}}
	ordered, err := rpc.OrderedEvents(nil, b.TxResults)
	if err != nil {
		t.Fatal(err)
	}
	// Repeated identifiers are harmless. The SQL lookup and dirty set deduplicate them.
	if got := guildLoadCandidates(b, ordered); !slices.Equal(got, []string{"1-20", "1-20", "1-21"}) {
		t.Fatalf("load candidates: %v", got)
	}
	ordered = append(ordered, rpc.PositionedEvent{TxIndex: -1, Event: v024Clock()})
	if got := guildLoadCandidates(b, ordered); len(got) != 0 {
		t.Fatalf("rollover must use full guild metrics: %v", got)
	}
}

func TestV024Receipts(t *testing.T) {
	b := &BlockBundle{Height: 4796000, ChainID: protocol.TestnetChainID}
	if _, err := v024Receipts(b, nil); err == nil {
		t.Fatal("accepted a missing upgrade")
	}
	b.TxResults = []rpc.TxResult{{Code: 1, Events: []rpc.Event{v024Clock()}}, {Events: []rpc.Event{{Type: "bank"}, {Type: "structs.structs.EventWork", Attributes: []rpc.Attribute{{Key: "msg_index", Value: "3"}, {Key: "action", Value: `"opened"`}}}}}}
	ordered, err := rpc.OrderedEvents([]rpc.Event{{Type: "other"}, v024Clock()}, b.TxResults)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v024Receipts(b, ordered[2:]); err == nil {
		t.Fatal("failed transaction counted as migration")
	}
	rows, err := v024Receipts(b, ordered)
	if err != nil || len(rows) != 2 || rows[0][7] != 1 || rows[1][5] != 1 || rows[1][6] != 3 || rows[1][7] != 1 {
		t.Fatalf("receipt positions %v: %v", rows, err)
	}
}

// Entire rehearsal, including baseline seeding, rolls back. This uses the
// normal event router, SQL projection functions, coverage and cursor writes.
func TestV024Activation(t *testing.T) {
	url := os.Getenv("INTEGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("INTEGRATION_DATABASE_URL not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if err := db.CheckV024Schema(ctx, tx); err != nil {
		t.Fatal(err)
	}
	const chain = protocol.TestnetChainID
	const h = protocol.V024TestnetHeight
	base := time.Unix(20000*86400+10, 0).UTC()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`DELETE FROM structs.current_block; DELETE FROM sync_state.sync_cursor; DELETE FROM sync_state.economy_contract;
        DELETE FROM sync_state.v024_contract; DELETE FROM structs.production_clock;
        DELETE FROM structs.influence_source_cursor WHERE chain_id='structstestnet-111'`)
	exec(`INSERT INTO structs.struct_type(id,type,build_difficulty) VALUES (1,'Command Ship',200)
        ON CONFLICT (id) DO UPDATE SET type=EXCLUDED.type,build_difficulty=EXCLUDED.build_difficulty`)
	if err := db.UpsertCurrentBlock(ctx, tx, db.CurrentBlockUpsert{Chain: chain, Height: h - 2, UpdatedAt: base, Status: db.StatusCurrent, TipHeight: h - 2}); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO sync_state.economy_contract(chain_id,contract,activation_height,last_height,last_block_hash)
          VALUES($1,'events-v022-1',3353000,$2,repeat('F',64))`, chain, h-2)
	s := NewSyncer(Config{}, nil, &db.Pool{Pool: pool}, events.NewRouter(false), chain)
	apply := func(q pgx.Tx, height int64, ev ...rpc.Event) error {
		b := &BlockBundle{ChainID: chain, Height: height, BlockTime: base.Add(time.Duration(height-h) * time.Second),
			BlockHashHex: fmt.Sprintf("%064X", height), FinalizeBlockEvents: ev}
		_, err := s.applyBlockInTx(ctx, q, b, height, buffers.New(), applyOpts{})
		return err
	}
	check := func(era string, data, sign bool) {
		t.Helper()
		var got string
		var ready, signing bool
		if err := tx.QueryRow(ctx, `SELECT protocol,data_ready,transaction_ready FROM structs.api_readiness(ARRAY[]::text[])`).Scan(&got, &ready, &signing); err != nil {
			t.Fatal(err)
		}
		if got != era || ready != data || signing != sign {
			t.Fatalf("got %s data=%v signing=%v, want %s data=%v signing=%v", got, ready, signing, era, data, sign)
		}
	}
	if err := apply(tx, h-1); err != nil {
		t.Fatal(err)
	}
	check("v0.22.0", true, true) // v0.23 uses the existing v022 API contract.
	exec(`UPDATE sync_state.sync_cursor SET tip_height=4796000`)
	check("v0.22.0", true, false)
	legacy, err := db.ReadCursor(ctx, tx, chain)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.RequireV024Coverage(ctx, tx, legacy, h+1); err == nil {
		t.Fatal("accepted skipped activation")
	}
	if err = db.RequireV024Coverage(ctx, tx, legacy, h); err != nil {
		t.Fatal(err)
	}
	save, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = apply(save, h); err == nil || !strings.Contains(err.Error(), "pre-block production clock") {
		t.Fatalf("missing clock: %v", err)
	}
	if err = save.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	check("v0.22.0", true, false)
	// A valid clock cannot certify a missing owner or timed opening.
	// Each failed attempt must roll back both the archive and coverage.
	for _, ev := range []rpc.Event{
		{Type: "structs.structs.EventProduction", Attributes: []rpc.Attribute{
			{Key: "production", Value: `{"action":"activated","creditedStep":0,"payout":false,"window":{"chainId":"structstestnet-111","height":"4796000","day":"20000"},"production":{"playerId":"1-42","kind":1}}`},
		}},
		{Type: "structs.structs.EventProductionRepair", Attributes: []rpc.Attribute{
			{Key: "playerId", Value: `"1-42"`}, {Key: "structId", Value: `"5-42"`}, {Key: "kind", Value: "1"}, {Key: "reason", Value: `"planet_mirrors"`},
		}},
		{Type: "structs.structs.EventWork", Attributes: []rpc.Attribute{
			{Key: "action", Value: `"replaced"`}, {Key: "job", Value: `{"objectId":"5-42","category":"build","height":"4796000","startHeight":"4795900","proofVersion":1,"status":"waiting","challenge":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}`},
		}},
	} {
		save, err = tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = apply(save, h, v024Clock(), ev); err == nil || !strings.Contains(err.Error(), "missing work snapshot") {
			t.Fatalf("%s without snapshot: %v", ev.Type, err)
		}
		if err = save.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		check("v0.22.0", true, false)
	}
	// Even a complete opening census cannot price builds with the old catalog.
	save, err = tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = apply(save, h, v024Clock()); err == nil || !strings.Contains(err.Error(), "Command Ship") {
		t.Fatalf("legacy catalog at activation: %v", err)
	}
	if err = save.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	check("v0.22.0", true, false)
	command := rpc.Event{Type: "structs.structs.EventStructType", Attributes: []rpc.Attribute{
		{Key: "structType", Value: `{"id":"1","type":"Command Ship","class":"Command Ship","category":"fleet","buildDifficulty":"160"}`},
	}}
	// A missing migration load event leaves the rig offline but the player
	// still charged for it. The clock must not make this state publishable.
	exec(`INSERT INTO structs.player(id,primary_address) VALUES ('1-990945','activation-load');
		INSERT INTO structs.grid(id,object_id,object_type,attribute_type,val)
		VALUES ('4-1-990945','1-990945','player','structsLoad',25010);
		INSERT INTO structs.struct_type(id,category,planetary_mining,passive_draw_p)
		VALUES (990945,'planet','oreMiningRig',10);
		INSERT INTO structs.struct(id,index,type,owner,location_type,location_id,operating_ambit,slot,is_destroyed)
		VALUES ('5-990945',990945,990945,'1-990945','planet','2-990945','land',0,false);
		INSERT INTO structs.struct_attribute(id,object_id,object_type,attribute_type,val)
		VALUES ('1-5-990945','5-990945','struct','status',7)`)
	offline := rpc.Event{Type: "structs.structs.EventStructAttribute", Attributes: []rpc.Attribute{{Key: "structAttributeRecord", Value: `{"attributeId":"1-5-990945","value":"3"}`}}}
	release := rpc.Event{Type: "structs.structs.EventGrid", Attributes: []rpc.Attribute{{Key: "gridRecord", Value: `{"attributeId":"4-1-990945","value":"25000"}`}}}
	for _, single := range []rpc.Event{offline, release} {
		save, err = tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = apply(save, h, command, single, v024Clock()); err == nil || !strings.Contains(err.Error(), "production migration status or structs load for 1-990945") {
			t.Fatalf("incomplete producer migration: %v", err)
		}
		if err = save.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		check("v0.22.0", true, false)
	}
	if err = apply(tx, h, command, offline, release, v024Clock()); err != nil {
		t.Fatal(err)
	}
	check("v0.24.0", true, true)
	exec(`UPDATE structs.api_refresh_state SET source_height=4795999 WHERE model='work'`)
	check("v0.24.0", false, false)
	exec(`UPDATE structs.api_refresh_state SET source_height=4796000 WHERE model='work'`)
	// An incomplete successful purchase must not advance coverage or post
	// the payment as an ordinary bank transfer.
	save, err = tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	incomplete := &BlockBundle{ChainID: chain, Height: h + 1, BlockTime: base.Add(time.Second),
		BlockHashHex: fmt.Sprintf("%064X", h+1), TxResults: []rpc.TxResult{{Events: []rpc.Event{
			{Type: "message", Attributes: []rpc.Attribute{{Key: "msg_index", Value: "0"}, {Key: "action", Value: "/structs.structs.MsgFleetDepotBuy"}}},
			{Type: "transfer", Attributes: []rpc.Attribute{{Key: "msg_index", Value: "0"}, {Key: "sender", Value: "payer"}, {Key: "recipient", Value: "seller"}, {Key: "amount", Value: "200uguild.0-42"}}},
		}}}}
	buf := buffers.New()
	if _, err = s.applyBlockInTx(ctx, save, incomplete, h+1, buf, applyOpts{}); err == nil || !strings.Contains(err.Error(), "missing depot receipt") || len(buf.Ledger) != 0 {
		t.Fatalf("incomplete depot purchase: %v, ledger=%+v", err, buf.Ledger)
	}
	if err = save.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	check("v0.24.0", true, true)
	// Two load writes in one streaming block replace one contribution.
	// The resulting guild projection must share the signing boundary.
	exec(`INSERT INTO structs.guild(id) VALUES ('0-990945');
		UPDATE structs.player SET guild_id='0-990945' WHERE id='1-990945';
		INSERT INTO structs.api_leaderboard_guild
		    (guild_id,player_count,member_capacity,member_load,shared_connection_capacity)
		    VALUES ('0-990945',1,0,25000,0)`)
	load := func(value string) rpc.Event {
		return rpc.Event{Type: "structs.structs.EventGrid", Attributes: []rpc.Attribute{
			{Key: "gridRecord", Value: fmt.Sprintf(`{"attributeId":"3-1-990945","value":"%s"}`, value)},
		}}
	}
	ctx, recorder := timing.New(ctx)
	if err = apply(tx, h+1, load("50"), load("70")); err != nil {
		t.Fatal(err)
	}
	var total string
	if err := tx.QueryRow(ctx, `SELECT member_load::text FROM structs.api_leaderboard_guild
		WHERE guild_id='0-990945'`).Scan(&total); err != nil || total != "25070" ||
		recorder.Counts["projection_load_deltas"] != 1 || recorder.Counts["projection_guilds"] != 1 {
		t.Fatalf("streaming load=%s counts=%v error=%v", total, recorder.Counts, err)
	}
	check("v0.24.0", true, true)
	exec(`UPDATE structs.api_refresh_state SET source_height=4796000 WHERE model='leaderboard_guild'`)
	check("v0.24.0", false, false)
	exec(`UPDATE structs.api_refresh_state SET source_height=4796001 WHERE model='leaderboard_guild'`)
	cursor, err := db.ReadCursor(ctx, tx, chain)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.RequireV024Coverage(ctx, tx, cursor, h+2); err != nil {
		t.Fatal(err)
	}
	for _, corrupt := range []string{
		`UPDATE sync_state.v024_contract SET activation_hash=repeat('C',64)`,
		`UPDATE structs.production_clock SET block_time=block_time+interval '1 hour'`,
		`UPDATE structs.struct_type SET build_difficulty=200 WHERE id=1`,
	} {
		save, err = tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = save.Exec(ctx, corrupt); err != nil {
			t.Fatal(err)
		}
		check("v0.24.0", false, false)
		if err = db.RequireV024Coverage(ctx, save, cursor, h+2); err == nil {
			t.Fatalf("startup accepted %s", corrupt)
		}
		if err = save.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		check("v0.24.0", true, true)
	}
	if err = db.RecordV024Coverage(ctx, tx, chain, h+3, strings.Repeat("C", 64)); err == nil {
		t.Fatal("accepted gap")
	}
	exec(`UPDATE sync_state.v024_contract SET last_block_hash=repeat('B',64)`)
	check("v0.24.0", false, false)
	if err = db.RequireV024Coverage(ctx, tx, cursor, h+2); err == nil {
		t.Fatal("accepted mismatched block hash")
	}
}
