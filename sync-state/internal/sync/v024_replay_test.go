package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/backfill"
	"sync-state/internal/db"
	"sync-state/internal/events"
	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
	"sync-state/internal/rpc"
)

// This test commits windows and intentionally leaves them available for inspection.
// Give it its own freshly migrated, disposable database, separate from the normal tests.
func TestV024Replay(t *testing.T) {
	url := os.Getenv("V024_EMPTY_REPLAY_DATABASE_URL")
	if url == "" {
		t.Skip("requires a disposable database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	const chain = protocol.TestnetChainID
	const h = protocol.V024TestnetHeight
	writer, err := db.New(ctx, url, 4, chain)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	pool := writer.Pool
	// Use the normal startup gates before seeding the fixture. This also
	// runs with a non-owner writer on a fully migrated database.
	if err = db.CheckSyncStateSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err = db.CheckEconomySchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err = readmodel.ValidateSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err = db.CheckV024Schema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var fresh bool
	if err = pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT FROM sync_state.sync_cursor)
         AND NOT EXISTS(SELECT FROM sync_state.block_log) AND NOT EXISTS(SELECT FROM structs.current_block)
         AND NOT EXISTS(SELECT FROM structs.planet) AND NOT EXISTS(SELECT FROM structs.player)`).Scan(&fresh); err != nil || !fresh {
		t.Fatalf("requires an empty migrated database: %v", err)
	}
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`BEGIN;
    INSERT INTO structs.struct_type(id,type,build_difficulty) VALUES(1,'Command Ship',200)
      ON CONFLICT(id) DO UPDATE SET build_difficulty=200;
    INSERT INTO structs.planet(id,owner,status,location_list_start) VALUES('2-97','1-97','active',NULL),('2-98','1-98','active','');
    INSERT INTO structs.struct(id,index,owner,type,is_destroyed) VALUES('5-97',97,'1-97',1,false);
    INSERT INTO structs.struct_attribute(id,object_id,object_type,attribute_type,val) VALUES('1-5-97','5-97','struct','status',3);
    INSERT INTO sync_state.economy_contract(chain_id,contract,activation_height,last_height,last_block_hash)
        VALUES('structstestnet-111','events-v022-1',3353000,4794499,repeat('F',64));
    INSERT INTO sync_state.sync_cursor(chain_id,last_height,last_block_hash,last_block_time,status,tip_height,lag_blocks)
        VALUES('structstestnet-111',4794499,repeat('F',64),to_timestamp(1728000994),'current',4794499,0);
    INSERT INTO structs.current_block(chain,height,tip_height) VALUES('structstestnet-111',4794499,4794499);
    COMMIT;`)

	var tip atomic.Int64
	var hit, lcd, blockcalls atomic.Int32
	now := time.Unix(20000*86400+10000, 0).UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		height := r.URL.Query().Get("height")
		index, _ := strconv.ParseInt(height, 10, 64)
		w.Header().Set("Content-Type", "application/json")
		pin := r.Header.Get("X-Cosmos-Block-Height")
		w.Header().Set("X-Cosmos-Block-Height", pin)
		ts := now.Add(time.Duration(index-h) * 6 * time.Second)
		var res any
		switch r.URL.Path {
		case "/status":
			res = map[string]any{"node_info": map[string]string{"network": chain}, "sync_info": map[string]any{"latest_block_height": fmt.Sprint(tip.Load()), "earliest_block_height": "1", "latest_block_time": now, "catching_up": false}}
		case "/block":
			blockcalls.Add(1)
			res = map[string]any{"block_id": map[string]string{"hash": fmt.Sprintf("%064X", index)}, "block": map[string]any{"header": map[string]any{"height": height, "time": ts, "chain_id": chain}, "data": map[string]any{"txs": []string{}}}}
		case "/block_results":
			var ev []rpc.Event
			if index == h {
				hit.Add(1)
				// The committed legacy boundary remains queryable during a slow
				// activation and during the pinned LCD retry, but cannot authorize sends.
				var gated bool
				if err := pool.QueryRow(ctx, `SELECT indexed_height='4795999' AND observed_tip::bigint>=4796000
      AND data_ready AND NOT transaction_ready FROM structs.api_readiness(ARRAY['inventory','work'])`).Scan(&gated); err != nil || !gated {
					t.Errorf("activation not fenced: %v", err)
				}
				ev = []rpc.Event{{Type: "structs.structs.EventStructType", Attributes: []rpc.Attribute{{Key: "structType", Value: `{"id":"1","type":"Command Ship","class":"Command Ship","category":"fleet","buildDifficulty":"160"}`}}}, v024Clock()}
			}
			if index > h {
				ev = append(ev, rpc.Event{Type: "structs.structs.EventPlanet", Attributes: []rpc.Attribute{{Key: "planet", Value: `{"id":"2-97","owner":"1-97","status":"active","locationListStart":"","locationListLast":"","locationListCount":"0","locationListExtra":"0"}`}, {Key: "mode", Value: "BeginBlock"}}})
			}
			res = map[string]any{"height": height, "finalize_block_events": ev}
		case "/cosmos/base/tendermint/v1beta1/node_info":
			fmt.Fprint(w, `{"default_node_info":{"network":"structstestnet-111"}}`)
			return
		case "/structs/planet":
			call := lcd.Add(1)
			if (call == 1 && pin != "4794499") || (call > 1 && pin != "4796000") {
				t.Errorf("unexpected queue snapshot %q", pin)
			}
			if call == 2 {
				http.Error(w, "cannot query with height in the future", 400)
				return
			}
			fmt.Fprint(w, `{"Planet":[{"id":"2-97","locationListStart":"","locationListLast":"","locationListCount":"0","locationListExtra":"0"},{"id":"2-98","locationListStart":"","locationListLast":"","locationListCount":"0","locationListExtra":"0"}],"pagination":{}}`)
			return
		case "/structs/struct_attribute":
			if pin != "4796000" {
				t.Errorf("unexpected defense snapshot %q", pin)
			}
			fmt.Fprint(w, `{"structAttributeRecords":[{"attributeId":"5-5-97","value":"98"}],"pagination":{}}`)
			return
		default:
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": -1, "result": res})
	}))
	defer srv.Close()

	// Idle polls do not rewrite a fresh heartbeat. A status transition is immediate.
	physicalRow := func() string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `SELECT ctid::text FROM sync_state.sync_cursor`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	before := physicalRow()
	if err := db.SetStatusOnly(ctx, pool, chain, db.StatusCurrent, 0, 4794499); err != nil || before != physicalRow() {
		t.Fatalf("idle rewrite: %v", err)
	}
	if err := db.SetStatusOnly(ctx, pool, chain, db.StatusCatchingUp, 1500, 4795999); err != nil || before == physicalRow() {
		t.Fatalf("missed change: %v", err)
	}
	exec(`UPDATE sync_state.sync_cursor SET updated_at=now()-interval '45 seconds'`)
	before = physicalRow()
	if err := db.SetStatusOnly(ctx, pool, chain, db.StatusCatchingUp, 1500, 4795999); err != nil || before == physicalRow() {
		t.Fatalf("missed heartbeat: %v", err)
	}
	if err := db.SetStatusOnly(ctx, pool, chain, db.StatusCurrent, 0, 4794499); err != nil {
		t.Fatal(err)
	}
	n, err := backfill.FillPlanetQueues(ctx, backfill.PlanetAttributeInputs{Pool: pool, ChainID: chain, LCDBase: srv.URL})
	if err != nil || n != 2 {
		t.Fatalf("startup sweep: updated %d: %v", n, err)
	}
	// Also exercise the activation fallback when the sweep has not run.
	exec(`UPDATE structs.planet SET location_list_count=NULL,location_list_extra=NULL`)
	cfg := Config{
		BulkEnabled: true, BulkWindow: 500, BulkLagThreshold: 50, BatchSize: 200, Parallelism: 8,
		MirrorRaw: true, BulkDeferProjections: true, OneShot: true, PollInterval: time.Second,
		StatementTimeout: time.Minute, BulkStatementTimeout: 5 * time.Minute,
		LCDURL: srv.URL, LCDPageLimit: 1000,
	}
	client := rpc.NewClient([]string{srv.URL}, 10*time.Second, 0)
	// Model an already committed deferred window whose COMMIT reply
	// was lost. Even an in-memory position ahead of durable storage must
	// resume from the locked cursor and rediscover the absent projections.
	probe := NewSyncer(cfg, client, writer, events.NewRouter(false), chain)
	if err := writer.Writer().(*pgx.Conn).Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Writer().BeginTx(ctx, pgx.TxOptions{}); !isTransientInfraErr(err) {
		t.Fatalf("lost lock session: %v", err)
	}
	other, err := db.New(ctx, url, 1, chain)
	if err != nil {
		t.Fatal(err)
	}
	_, err = probe.resumeWriter(ctx, h+1)
	other.Close()
	if !errors.Is(err, db.ErrWriterLocked) {
		t.Fatalf("resumed under another writer: %v", err)
	}
	if got, err := probe.resumeWriter(ctx, h+1); err != nil || got != 4794500 || !probe.projectionsStale {
		t.Fatalf("recovered next=%d stale=%t err=%v", got, probe.projectionsStale, err)
	}
	if err := probe.updateCursorTip(ctx, 4794499, h); err != nil {
		t.Fatal(err)
	}
	if err := probe.updateCursorTip(ctx, 4794499, h-1); err != nil {
		t.Fatal(err)
	}
	if c, err := db.ReadCursor(ctx, pool, chain); err != nil || c.TipHeight != h {
		t.Fatalf("tip regression: %+v %v", c, err)
	}
	// Cross H from well behind in one run. Restart into a 500 + 5 tail.
	for _, end := range []int64{h + 1500, h + 2005} {
		c, err := db.ReadCursor(ctx, pool, chain)
		if err != nil {
			t.Fatal(err)
		}
		if err = db.RequireEconomyCoverage(ctx, pool, c); err != nil {
			t.Fatal(err)
		}
		if err = db.RequireV024Coverage(ctx, pool, c, c.LastHeight+1); err != nil {
			t.Fatal(err)
		}
		tip.Store(end)
		syncer := NewSyncer(cfg, client, writer, events.NewRouter(false), chain)
		if err = syncer.Run(ctx, c.LastHeight+1); err != nil {
			t.Fatal(err)
		}
		c, err = db.ReadCursor(ctx, pool, chain)
		if err != nil {
			t.Fatal(err)
		}
		if c.LastHeight != end {
			t.Fatalf("cursor %d vs %d", c.LastHeight, end)
		}
		if err = db.RequireV024Coverage(ctx, pool, c, c.LastHeight+1); err != nil {
			t.Fatal(err)
		}
		if err = db.RequireEconomyCoverage(ctx, pool, c); err != nil {
			t.Fatal(err)
		}
		var ready bool
		if err = pool.QueryRow(ctx, `SELECT indexed_height::bigint=$1::bigint AND protocol='v0.24.0' AND data_ready AND transaction_ready
             AND (SELECT count(*) FROM sync_state.block_log)=$1-4794499
             AND (SELECT count(*) FROM structs.planet WHERE location_list_count=0 AND location_list_extra=0)=2
             FROM structs.api_readiness(ARRAY[]::text[])`, end).Scan(&ready); err != nil || !ready {
			t.Fatalf("readiness at %d: %v", end, err)
		}
		if got, err := probe.resumeWriter(ctx, h-1); err != nil || got != end+1 || probe.projectionsStale {
			t.Fatalf("confirmed next=%d stale=%t err=%v", got, probe.projectionsStale, err)
		}
		t.Log("at", end, "activation fetches", hit.Load(), "queue reads", lcd.Load(), "block calls", blockcalls.Load())
		if hit.Load() != 2 || lcd.Load() != 3 || int64(blockcalls.Load()) != end-4794499+1 {
			t.Fatal("expected just one retry at activation")
		}
	}
}
