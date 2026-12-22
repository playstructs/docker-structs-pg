package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
)

func workBlock() BlockContext {
	b := bctx()
	b.ChainID = "structstestnet-111"
	b.Height = protocol.V024TestnetHeight
	b.BlockTime = time.Unix(20000*86400, 0).UTC()
	return b
}

func TestWorkActivationBoundary(t *testing.T) {
	ctx := context.Background()
	b := workBlock()
	b.Height--
	b.TipHeight = b.Height + 10
	for _, h := range workHandlers() {
		if err := h.Handle(ctx, nil, b, json.RawMessage(`{}`)); err != nil {
			t.Fatalf("pre-upgrade %s: %v", h.CompositeKey(), err)
		}
	}
	if err := FinalizeWork(ctx, nil, b.ChainID, b.Height, b.BlockTime, nil); err != nil {
		t.Fatal(err)
	}
	b.Height++
	for _, h := range workHandlers() {
		if err := h.Handle(ctx, nil, b, json.RawMessage(`{}`)); err == nil {
			t.Errorf("missing %s payload accepted", h.CompositeKey())
		}
	}
	for _, raw := range []string{
		`{"clock":{"chainId":"other","day":"20000","version":1,"rules":{"windowSeconds":86400,"work":"1","mineSteps":1,"refineSteps":1}}}`,
		`{"clock":{"chainId":"structstestnet-111","day":"20001","version":1,"rules":{"windowSeconds":86400,"work":"1","mineSteps":1,"refineSteps":1}}}`,
		`{"clock":{"chainId":"structstestnet-111","day":"20000","version":1,"rules":{"windowSeconds":86400,"work":"0","mineSteps":1,"refineSteps":1}}}`,
	} {
		if err := workHandler("EventProductionDay").Handle(ctx, nil, b, json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	for h, raw := range map[workHandler]string{
		"EventHashSuccess":      `{"eventHashSuccessDetail":{"category":"fleet-depot-sell","objectId":"5-9","difficulty":"0","proofVersion":1,"requiredBits":0,"work":"1","limit":"18446744073709551615"}}`,
		"EventProduction":       `{"production":{"action":"credited","creditedStep":1,"payout":false,"window":{"chainId":"structstestnet-111","height":"4796000","day":"20000"},"production":{"playerId":"1-2","kind":1}}}`,
		"EventProductionRepair": `{"playerId":"1-2","structId":"5-9","kind":2,"reason":"cancelled"}`,
	} {
		if err := h.Handle(ctx, nil, b, json.RawMessage(raw)); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
}

func TestV024ProductionClockNanoseconds(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx := context.Background()
		b := workBlock()
		if _, err := tx.Exec(ctx, `DELETE FROM structs.production_clock`); err != nil {
			t.Fatal(err)
		}
		check := func() string {
			t.Helper()
			var ctid string
			var nanos int64
			if err := tx.QueryRow(ctx, `SELECT ctid::text, (extract(epoch FROM block_time)*1000000000+submicrosecond_nanos)::bigint
				FROM structs.production_clock WHERE height=$1`, b.Height).Scan(&ctid, &nanos); err != nil || nanos != b.BlockTime.UnixNano() {
				t.Fatalf("clock=%d expected=%d err=%v", nanos, b.BlockTime.UnixNano(), err)
			}
			return ctid
		}
		// Cover both the original insertion and the next day's upsert.
		for i, ns := range []int64{123456789, 999999999} {
			day := 20000 + i
			b.BlockTime = time.Unix(int64(day)*86400, ns).UTC()
			handle(t, ctx, tx, workHandler("EventProductionDay"), b, json.RawMessage(fmt.Sprintf(
				`{"clock":{"chainId":"structstestnet-111","day":"%d","version":1,"rules":{"work":"600000000","windowSeconds":86400,"mineSteps":3,"refineSteps":6}}}`, day)))
			before := check()
			if err := FinalizeWork(ctx, tx, b.ChainID, b.Height, b.BlockTime, b.Dirty); err != nil {
				t.Fatal(err)
			}
			if check() != before {
				t.Fatal("finalization rewrote the day event clock")
			}
			if err := FinalizeWork(ctx, tx, b.ChainID, b.Height, b.BlockTime.Add(-time.Nanosecond), b.Dirty); err == nil {
				t.Fatal("accepted mismatched same-height clock")
			}
			b.Height++
		}
		// Ordinary blocks update the residue even when it returns to zero.
		for _, ns := range []int64{100000001, 100000000} {
			b.BlockTime = time.Unix(b.BlockTime.Unix()+1, ns).UTC()
			if err := FinalizeWork(ctx, tx, b.ChainID, b.Height, b.BlockTime, b.Dirty); err != nil {
				t.Fatal(err)
			}
			check()
			b.Height++
		}
	})
}

func TestV024WorkProjection(t *testing.T) {
	conn := connect(t)
	inTx(t, conn, func(tx pgx.Tx) {
		ctx := context.Background()
		b := workBlock()
		exec := func(q string) {
			t.Helper()
			if _, err := tx.Exec(ctx, q); err != nil {
				t.Fatalf("exec: %v", err)
			}
		}
		check := func(q string) {
			t.Helper()
			var ok bool
			if err := tx.QueryRow(ctx, q).Scan(&ok); err != nil || !ok {
				t.Fatalf("check %s: %t, %v", q, ok, err)
			}
		}
		clock := func(day int) {
			t.Helper()
			b.BlockTime = time.Unix(int64(day)*86400, 0).UTC()
			handle(t, ctx, tx, workHandler("EventProductionDay"), b, json.RawMessage(fmt.Sprintf(
				`{"clock":{"chainId":"structstestnet-111","day":"%d","version":1,"rules":{"work":"600000000","windowSeconds":86400,"mineSteps":3,"refineSteps":6}}}`, day)))
		}
		finish := func() {
			t.Helper()
			if err := FinalizeWork(ctx, tx, b.ChainID, b.Height, b.BlockTime, b.Dirty); err != nil {
				t.Fatal(err)
			}
		}
		// Isolate the legacy view inside this rollback-only fixture. A
		// populated activation clone already has its own production clock.
		exec(`DELETE FROM structs.production_clock`)
		// Work spans the boundary. A pre-H job retains the real start but
		// receives a new authenticated opening and catalog range at H.
		suppressTriggers(t, tx)
		exec(`INSERT INTO structs.player(id,planet_id) VALUES ('1-99081241','2-99081241');
			INSERT INTO structs.planet(id,owner,status,map) VALUES
			('2-99081241','1-99081241','active','{"land":["5-99081241","5-99081242"]}');
			INSERT INTO structs.struct_type(id,category,planetary_mining,ore_mining_difficulty,build_difficulty,passive_draw_p)
			VALUES (99081241,'planet','oreMiningRig',14000,160,500);
			INSERT INTO structs.struct(id,type,owner,location_type,location_id,operating_ambit,slot,is_destroyed)
			VALUES ('5-99081241',99081241,'1-99081241','planet','2-99081241','land',0,false),
			       ('5-99081242',99081241,'1-99081241','planet','2-99081241','land',1,false);
			INSERT INTO structs.struct_attribute(id,object_id,attribute_type,val)
			VALUES ('1-5-99081241','5-99081241','status',7),('1-5-99081242','5-99081242','status',1),
			       ('2-5-99081242','5-99081242','blockStartBuild',4795908);
			INSERT INTO structs.planet_attribute(id,object_id,attribute_type,val)
			VALUES ('12-2-99081241','2-99081241','blockStartOreMine',4795000),
			       ('14-2-99081241','2-99081241','oreMiningActiveQuantity',1);
			INSERT INTO structs.grid(id,object_id,attribute_type,val) VALUES ('0-2-99081241','2-99081241','ore',2);`)
		exec(`SET LOCAL session_replication_role = origin`)
		check(`SELECT block_start=4795000 AND difficulty_target=14000 FROM view.work_live WHERE target_id='5-99081241'`)
		check(`SELECT is_online FROM view.struct WHERE struct_id='5-99081241'`)
		if err := FinalizeWork(ctx, tx, b.ChainID, b.Height, b.BlockTime, b.Dirty); err == nil {
			t.Fatal("accepted missing upgrade clock")
		}
		// The migration releases the old rig and reprices all pending draws
		// before announcing its first clock. A new booking may follow in H.
		exec(`UPDATE structs.struct_type SET build_draw_p=0 WHERE id=99081241;
			UPDATE structs.struct_attribute SET val=3 WHERE id='1-5-99081241';
			INSERT INTO structs.grid(id,object_id,object_type,attribute_type,val)
			VALUES ('4-1-99081241','1-99081241','player','structsLoad',25000)`)
		clock(20000)
		check(`SELECT NOT is_online AND block_start_ore_mine=0 FROM view.struct WHERE struct_id='5-99081241'`)
		handle(t, ctx, tx, structHandler{}, b, json.RawMessage(`{"id":"5-99081242","index":"99081242","type":"99081241","owner":"1-99081241",
			"locationType":"planet","locationId":"2-99081241","operatingAmbit":"land","slot":"1",
			"buildOpening":{"header":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","startHeight":"4795908"}}`))
		handle(t, ctx, tx, workHandler("EventWork"), b, json.RawMessage(`{"action":"replaced","job":{"objectId":"5-99081242","category":"build","height":"4796000","proofVersion":1,"status":"waiting"}}`))
		exec(`UPDATE structs.struct_attribute SET val=7 WHERE id='1-5-99081241'`)
		owner := json.RawMessage(`{"snapshot":{"owner":{"playerId":"1-99081241",
			"mine":{"structId":"5-99081241","planetId":"2-99081241","attempt":"18446744073709551615","hasSolved":true,"solvedDay":"19999","progress":1,
				"job":{"day":"20000","startHeight":"4796000","startSeconds":"1728000000","startNanos":0,"draw":"500","step":2,
				"work":"600000000","header":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","challenge":"JOlNcNS8fQa7W0qW13JuChevzWMtCn7TYk2Z8DXwJ8s=","version":1}},
			"refine":{"attempt":"1","hasSolved":true,"solvedDay":"20000","progress":3}},"structsLoad":"25500"}}`)
		exec(`DELETE FROM structs.api_work_dirty WHERE id IN ('1-99081241','5-99081241')`)
		handle(t, ctx, tx, workHandler("EventProductionOwner"), b, owner)
		check(`SELECT count(*)=1 AND bool_and(kind='struct' AND id='5-99081241')
			FROM structs.api_work_dirty WHERE id IN ('1-99081241','5-99081241')`)
		ownerRows := func() [3]string {
			t.Helper()
			var ids [3]string
			if err := tx.QueryRow(ctx, `SELECT g.ctid::text, m.ctid::text, r.ctid::text
				FROM structs.grid g JOIN structs.production_slot m ON m.player_id=g.object_id AND m.kind=1
				JOIN structs.production_slot r ON r.player_id=g.object_id AND r.kind=2
				WHERE g.id='4-1-99081241'`).Scan(&ids[0], &ids[1], &ids[2]); err != nil {
				t.Fatal(err)
			}
			return ids
		}
		initial := ownerRows()
		finish()
		exec(`SELECT * FROM structs.api_work_refresh_full(4796000,now(),false)`)
		check(`SELECT count(*)=2 FROM view.work WHERE target_id IN ('5-99081241','5-99081242')`)
		check(`SELECT first_legal_height=4796001 AND submission_blocker='activation_block' AND progress=1 AND next_step=2 AND attempt=18446744073709551615
		        FROM view.production WHERE struct_id='5-99081241'`)
		check(`SELECT solved_today AND next_step=0 FROM view.production WHERE player_id='1-99081241' AND kind=2`)
		check(`SELECT status='waiting' AND first_legal_height=4796001 AND work=0 AND required_bits=32 AND encode(challenge,'hex')='a8f7bc490d879f83fd66075df8bcca9bdaa150b7c63e4abbbdf3cd9f5b5fe08a'
		        FROM view.work_v024 WHERE target_id='5-99081242'`)
		b.Height++
		handle(t, ctx, tx, workHandler("EventProductionOwner"), b, owner)
		if ownerRows() != initial {
			t.Fatal("identical snapshot at a later height rewrote owner state")
		}
		check(`SELECT NOT EXISTS (SELECT FROM structs.api_work_dirty WHERE id IN ('1-99081241','5-99081241'))`)
		// Restore a different prior binding. Replacing it must also evict
		// that old target even though it disappears from production_slot.
		exec(`SAVEPOINT rebind;
			UPDATE structs.production_slot SET struct_id='5-99081246' WHERE player_id='1-99081241' AND kind=1`)
		handle(t, ctx, tx, workHandler("EventProductionOwner"), b, owner)
		check(`SELECT count(*)=2 AND bool_and(kind='struct')
			FROM structs.api_work_dirty WHERE id IN ('1-99081241','5-99081241','5-99081246')`)
		exec(`ROLLBACK TO rebind`)
		finish()
		exec(`SELECT * FROM structs.api_work_refresh(4796001,now())`)
		exec(`SET LOCAL ROLE structs_webapp`)
		check(`SELECT status='eligible' AND required_bits=31 AND work=2147483648 AND score_limit=8589934591 FROM view.work_v024 WHERE target_id='5-99081242'`)
		check(`SELECT status='eligible' AND required_bits=29 AND work=600000000 AND score_limit=30744573456 FROM view.work_v024 WHERE target_id='5-99081241'`)
		exec(`RESET ROLE`)
		check(`SELECT structs_load_p=25500 FROM view.player WHERE player_id='1-99081241'`)
		check(`SELECT is_online AND block_start_ore_mine=4796000 FROM view.struct WHERE struct_id='5-99081241'`)
		// Blockade affects submission only. The queue tail has no active
		// challenge, and shield changes preserve the head challenge.
		suppressTriggers(t, tx)
		exec(`UPDATE structs.planet SET location_list_start='9-99081241' WHERE id='2-99081241';
			INSERT INTO structs.fleet(id,owner,location_type,location_id,status,location_list_forward)
			VALUES ('9-99081241','1-99081242','planet','2-99081241','away',NULL),
			       ('9-99081242','1-99081243','planet','2-99081241','away','9-99081241');
			INSERT INTO structs.planet_attribute(id,object_id,attribute_type,val)
			VALUES ('10-2-99081241','2-99081241','blockStartRaid',4795908),('0-2-99081241','2-99081241','planetaryShield',225);`)
		exec(`SET LOCAL session_replication_role = origin`)
		handle(t, ctx, tx, planetHandler{}, b, json.RawMessage(`{"id":"2-99081241","owner":"1-99081241","status":"active","land":["5-99081241","5-99081242"],
			"locationListStart":"9-99081241","locationListLast":"9-99081242","locationListCount":"2","locationListExtra":"1",
			"raidOpening":{"header":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","startHeight":"4795908"}}`))
		check(`SELECT submission_blocker='under_raid' AND online FROM view.production WHERE struct_id='5-99081241'`)
		check(`SELECT activation_blocker='building' AND NOT has_ore AND NOT under_raid
			FROM view.production WHERE struct_id='5-99081242'`)
		check(`SELECT count(*)=1 AND bool_and(fleet_id='9-99081241' AND player_id='1-99081242' AND state='open')
                FROM view.active_raid WHERE planet_id='2-99081241'`)
		check(`SELECT status='queued' AND block_start IS NULL AND header IS NULL AND challenge IS NULL AND work=0
		        AND work_range=175 AND displayed_shield=225 FROM view.work_v024 WHERE object_id='9-99081242'`)
		check(`SELECT status='waiting' AND work_range=175 AND displayed_shield=225 AND encode(challenge,'hex')='e16ccd17edb092abc8fcb6badf3f8fd3e4632873aa871f5a7d6627659301d512'
		        FROM view.work_v024 WHERE object_id='9-99081241'`)
		exec(`UPDATE structs.planet_attribute SET val=25 WHERE id='0-2-99081241'`)
		check(`SELECT status='eligible' AND work_range=25 AND work=16 AND encode(challenge,'hex')='e16ccd17edb092abc8fcb6badf3f8fd3e4632873aa871f5a7d6627659301d512'
		        FROM view.work_v024 WHERE object_id='9-99081241'`)
		if err := saveWorkOpening(ctx, tx, b, "2-99081241", "", 0, nil); err != nil {
			t.Fatal(err)
		}
		check(`SELECT status='invalid' AND challenge IS NULL FROM view.work_v024 WHERE object_id='9-99081241'`)
		b.Height++
		b.Dirty = readmodel.NewDirty()
		if err := FinalizeWork(ctx, tx, b.ChainID, b.Height, b.BlockTime.Add(48*time.Hour), b.Dirty); err == nil {
			t.Fatal("accepted stale clock")
		}
		clock(20002)
		finish()
		check(`SELECT count(*)=1 AND bool_and(kind='struct' AND id='5-99081241')
			FROM structs.api_work_dirty WHERE id IN ('1-99081241','5-99081241')`)
		if _, ok := b.Dirty.LoadPlayers["1-99081241"]; !ok {
			t.Fatal("missing expiry invalidation")
		}
		exec(`SELECT * FROM structs.api_work_refresh(4796002,now())`)
		check(`SELECT NOT EXISTS (SELECT FROM view.work WHERE target_id='5-99081241')`)
		check(`SELECT structs_load_p=25000 FROM view.player WHERE player_id='1-99081241'`)
		check(`SELECT val=25500 FROM structs.grid WHERE id='4-1-99081241'`)
		exec(`UPDATE structs.grid SET val=25499 WHERE id='4-1-99081241'`)
		check(`SELECT structs_load_p=18446744073709551615 FROM view.player WHERE player_id='1-99081241'`)
		exec(`UPDATE structs.grid SET val=26500 WHERE id='4-1-99081241'`)
		check(`SELECT structs_load_p=26000 FROM view.player WHERE player_id='1-99081241'`)
		check(`SELECT NOT is_online AND block_start_ore_mine=0 FROM view.struct WHERE struct_id='5-99081241'`)
		check(`SELECT block_start_ore_mine=0 AND ore_mining_active_quantity=0 FROM view.planet WHERE planet_id='2-99081241'`)
		check(`SELECT progress=0 AND next_step=1 AND NOT online FROM view.production WHERE struct_id='5-99081241'`)
		handle(t, ctx, tx, workHandler("EventProductionOwner"), b, json.RawMessage(`{"snapshot":{"owner":{"playerId":"1-99081241","mine":{},"refine":{}},"structsLoad":"25000"}}`))
		check(`SELECT structs_load_p=25000 FROM view.player WHERE player_id='1-99081241'`)
	})
}

// Count actual writes attempted, since ON CONFLICT DO NOTHING hides duplicate
// queue submissions and a redundant DELETE also leaves no visible change.
type workWriteProbe struct {
	pgx.Tx
	marks, clears int
}

func (p *workWriteProbe) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "INSERT INTO structs.api_work_dirty") {
		p.marks++
	}
	if strings.Contains(sql, "DELETE FROM structs.work_opening") {
		p.clears++
	}
	return p.Tx.Exec(ctx, sql, args...)
}

func TestV024WorkTargetClearing(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx := context.Background()
		suppressTriggers(t, tx)
		for _, tc := range []struct {
			id          string
			handler     Handler
			entity, job string
		}{
			{"2-999245", planetHandler{},
				`{"id":"2-999245","owner":"1-999245","status":"active","locationListLast":"","locationListCount":"0","locationListExtra":"0","raidOpening":null}`,
				`"category":"raid","objectId":"9-999245","planetId":"2-999245"`},
			{"5-999245", structHandler{},
				`{"id":"5-999245","index":"999245","type":"999245","owner":"1-999245","locationType":"planet","locationId":"2-999245","operatingAmbit":"land","slot":"0"}`,
				`"category":"build","objectId":"5-999245"`},
		} {
			b := workBlock()
			b.Height++
			b.Work = NewWorkCoverage()
			b.Work.Queue = &WorkQueue{FullRefresh: true}
			probe := &workWriteProbe{Tx: tx}
			receipt := func(status string, start int) {
				t.Helper()
				handle(t, ctx, probe, workHandler("EventWork"), b, json.RawMessage(fmt.Sprintf(
					`{"action":"%s","job":{%s,"height":"%d","status":"%s","startHeight":"%d","proofVersion":1}}`, status, tc.job, b.Height, status, start)))
			}
			// Even a full refresh must validate receipts when there is no stored opening.
			receipt("invalid", 4796000)
			raw := json.RawMessage(tc.entity)
			if err := tc.handler.Handle(ctx, probe, b, raw); err == nil || !strings.Contains(err.Error(), "starts at 0") {
				t.Fatalf("%s accepted absent promised opening: %v", tc.id, err)
			}
			if probe.clears != 0 || probe.marks != 0 {
				t.Fatalf("%s redundant clears=%d full refresh marks=%d", tc.id, probe.clears, probe.marks)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO structs.work_opening(target_id,start_height,header)
				VALUES($1,4796000,decode(repeat('00',32),'hex'))`, tc.id); err != nil {
				t.Fatal(err)
			}
			b.Work = NewWorkCoverage()
			sp, err := tx.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.handler.Handle(ctx, sp, b, raw); err == nil || !strings.Contains(err.Error(), "missing EventWork") {
				t.Fatalf("%s accepted unannounced close: %v", tc.id, err)
			}
			if err := sp.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			// The receipt and changed entity share a queue entry, even across
			// blocks in the same transaction. A second empty snapshot needs no DELETE.
			queue := &WorkQueue{}
			for range 2 {
				b.Work = NewWorkCoverage()
				b.Work.Queue = queue
				receipt("closed", 0)
				handle(t, ctx, probe, tc.handler, b, raw)
				if err := b.Work.Check(ctx, tx, b.Height); err != nil {
					t.Fatal(err)
				}
				b.Height++
			}
			if probe.marks != 1 || probe.clears != 1 {
				t.Fatalf("%s marks=%d clears=%d", tc.id, probe.marks, probe.clears)
			}
		}
	})
}
