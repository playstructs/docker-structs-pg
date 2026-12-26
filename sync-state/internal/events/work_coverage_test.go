package events

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func TestWorkCoverageOwner(t *testing.T) {
	ctx := context.Background()
	b := workBlock()
	b.Height++
	b.Work = NewWorkCoverage()
	b.TxIndex, b.MsgIndex = 2, 3
	for _, tc := range []struct {
		event workHandler
		raw   string
	}{
		{"EventProduction", `{"production":{"action":"activated","creditedStep":0,"payout":false,"window":{"day":"20000","height":"4796001","chainId":"structstestnet-111"},"production":{"playerId":"1-9","kind":1,"attempt":"1","structId":"5-9","planetId":"2-9","online":true,"job":{"day":"20000","startHeight":"4796001","step":1}}}}`},
		{"EventProductionRepair", `{"playerId":"1-9","structId":"5-10","kind":2,"reason":"planet_mirrors"}`},
	} {
		if err := tc.event.Handle(ctx, nil, b, json.RawMessage(tc.raw)); err != nil {
			t.Fatal(err)
		}
		if err := b.Work.Check(ctx, nil, b.Height); err == nil || !strings.Contains(err.Error(), "1-9") {
			t.Fatalf("accepted %s without owner: %v", tc.event, err)
		}
	}
	other := b
	other.MsgIndex++
	var snapshot payload.ProductionSnapshot
	snapshot.Owner.PlayerID = "1-9"
	snapshot.Owner.Mine = &payload.ProductionSlot{}
	snapshot.Owner.Refine = &payload.ProductionSlot{}
	if b.observeOwner(snapshot) == nil {
		t.Fatal("accepted an empty slot after activation")
	}
	*snapshot.Owner.Mine = payload.ProductionSlot{StructID: "5-9", PlanetID: "2-9", Attempt: 1, Job: &payload.ProductionJob{Day: 20000, StartHeight: 4796001, Step: 1}}
	if b.observeOwner(snapshot) == nil {
		t.Fatal("accepted missing second slot after mirror repair")
	}
	snapshot.Owner.Refine = &payload.ProductionSlot{StructID: "5-10", PlanetID: "2-9", Attempt: 1, Job: &payload.ProductionJob{Day: 20000, StartHeight: 4796000, Step: 1}}
	wrong := snapshot
	wrong.Owner.PlayerID = "1-8"
	if other.observeOwner(snapshot) == nil || b.observeOwner(wrong) == nil {
		t.Fatal("accepted unrelated owner snapshot")
	}
	// One authoritative snapshot after both changes suffices.
	if err := b.observeOwner(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := b.Work.Check(ctx, nil, b.Height); err != nil {
		t.Fatal(err)
	}
	// A later action in the same scope needs another subsequent snapshot.
	b.expectRepair("1-9", 1, "5-9")
	if b.Work.Check(ctx, nil, b.Height) == nil {
		t.Fatal("an earlier snapshot covered a later change")
	}
	b.TxIndex, b.MsgIndex, b.Phase = -1, -1, rpc.BeginBlock
	b.Work = NewWorkCoverage()
	b.expectRepair("1-9", 1, "5-9")
	b.Phase = rpc.EndBlock
	if b.observeOwner(snapshot) == nil {
		t.Fatal("accepted snapshot from wrong block phase")
	}
}

func TestWorkCoverageOpenings(t *testing.T) {
	b := workBlock()
	b.Work = NewWorkCoverage()
	o := payload.WorkOpening{StartHeight: 4795900, Header: make([]byte, 32)}
	job := payload.WorkView{Category: "build", StartHeight: o.StartHeight, Status: "waiting", Challenge: openingChallenge(b.ChainID, "1-9", "5-9", 2, o)}
	if err := b.expectOpening("5-9", job, "replaced"); err != nil {
		t.Fatal(err)
	}
	if b.observeOpening("5-9", "1-9", 2, payload.WorkOpening{}, false) == nil || b.observeOpening("5-9", "1-9", 2, payload.WorkOpening{StartHeight: 4795901}, true) == nil {
		t.Fatal("missing or mismatched opening accepted")
	}
	o.Header[0]++
	if b.observeOpening("5-9", "1-9", 2, o, true) == nil {
		t.Fatal("accepted incorrect opening header at same height")
	}
	o.Header[0]--
	if err := b.observeOpening("5-9", "1-9", 2, o, true); err != nil {
		t.Fatal(err)
	}
	if b.observeOpening("5-9", "1-9", 2, payload.WorkOpening{}, true) == nil {
		t.Fatal("opening changed without EventWork")
	}
	job.Category, job.ObjectID = "raid", "9-12"
	job.Challenge = openingChallenge(b.ChainID, "9-12", "2-9", 0, o)
	if err := b.expectOpening("2-9", payload.WorkView{Category: "raid", Status: "closed"}, "completed"); err != nil {
		t.Fatal(err)
	}
	if err := b.expectOpening("2-9", job, "promoted"); err != nil {
		t.Fatal(err)
	}
	if b.observeOpening("2-9", "9-13", 0, o, false) == nil {
		t.Fatal("accepted incorrect promoted fleet")
	}
	if err := b.observeOpening("2-9", "9-12", 0, o, false); err != nil {
		t.Fatal(err)
	}
	if err := b.expectOpening("2-9", job, "shield_changed"); err != nil || len(b.Work.pending) != 0 {
		t.Fatalf("repricing should not require a planet rewrite: %v", err)
	}
	// On quiet blocks no query (nil transaction) and no full scan are needed.
	if err := NewWorkCoverage().Check(context.Background(), nil, b.Height+1); err != nil {
		t.Fatal(err)
	}
}

func TestWorkOpeningMismatch(t *testing.T) {
	for _, tc := range []struct {
		mismatch workOpeningMismatch
		detail   string
	}{
		{workOpeningMismatch{height: 4796000, id: "5-434566", build: true, status: "missing", destroyed: "false",
			start: "missing", expected: "none", actual: "3015016"},
			"build status[1-5-434566]=missing is_destroyed=false blockStartBuild[2-5-434566]=missing expected_start=none opening_start=3015016"},
		{workOpeningMismatch{height: 4796001, id: "2-9", status: "active", head: "9-12",
			start: "4795900", expected: "4795900", actual: "missing"},
			"raid planet_status=active queue_head=9-12 blockStartRaid[10-2-9]=4795900 expected_start=4795900 opening_start=missing"},
	} {
		got := tc.mismatch.Error()
		if !strings.HasPrefix(got, "missing or inconsistent work opening on "+tc.mismatch.id+" at height ") ||
			!strings.Contains(got, tc.detail) || !strings.Contains(got, "sync-state verify -write-report=false") {
			t.Errorf("incomplete diagnostic: %s", got)
		}
	}
}

func TestV024WorkCoverage(t *testing.T) {
	conn := connect(t)
	inTx(t, conn, func(tx pgx.Tx) {
		ctx := context.Background()
		const h = protocol.V024TestnetHeight
		exec := func(query string) {
			t.Helper()
			if _, err := tx.Exec(ctx, query); err != nil {
				t.Fatal(err)
			}
		}
		suppressTriggers(t, tx)
		exec(`INSERT INTO structs.struct(id,type,owner,location_type,location_id,operating_ambit,slot,is_destroyed)
			  VALUES ('5-999243',14,'1-999243','planet','2-999243','land',0,false);
			INSERT INTO structs.struct_attribute(id,object_id,attribute_type,val)
			  VALUES ('1-5-999243','5-999243','status',1),('2-5-999243','5-999243','blockStartBuild',4795900);`)
		w := NewWorkCoverage()
		checkMismatch := func(height int64, want workOpeningMismatch) {
			t.Helper()
			want.height = height
			err := w.Check(ctx, tx, height)
			var got *workOpeningMismatch
			if !errors.As(err, &got) || *got != want {
				t.Fatalf("got %v, want %v", err, &want)
			}
		}
		// Neither the replacement receipt nor entity arrived, so only the
		// activation census can detect this pre-existing build.
		build := workOpeningMismatch{id: "5-999243", build: true, status: "1", destroyed: "false", head: "none",
			start: "4795900", expected: "4795900", actual: "missing"}
		checkMismatch(h, build)
		exec(`INSERT INTO structs.work_opening(target_id,start_height,header)
			  VALUES ('5-999243',4795900,decode(repeat('a1',32),'hex'))`)
		if err := w.Check(ctx, tx, h); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO structs.planet(id,owner,status,map,location_list_start)
			  VALUES ('2-999243','1-999243','active','{}','9-999243');
			INSERT INTO structs.planet_attribute(id,object_id,attribute_type,val)
			  VALUES ('10-2-999243','2-999243','blockStartRaid',4795999)`)
		raid := workOpeningMismatch{id: "2-999243", status: "active", head: "9-999243", destroyed: "unknown",
			start: "4795999", expected: "4795999", actual: "missing"}
		checkMismatch(h, raid)
		w.targets["5-999243"] = struct{}{}
		if err := w.Check(ctx, tx, h+1); err != nil {
			t.Fatalf("incremental check included unrelated target: %v", err)
		}
		w.targets["2-999243"] = struct{}{}
		checkMismatch(h+1, raid)

		// A migration snapshot restored the struct and opening, but the
		// original status and build start never reached the legacy index.
		exec(`INSERT INTO structs.work_opening(target_id,start_height,header)
			  VALUES ('2-999243',4795999,decode(repeat('a1',32),'hex'));
			DELETE FROM structs.struct_attribute WHERE id IN ('1-5-999243','2-5-999243')`)
		build.status, build.start, build.expected, build.actual = "missing", "missing", "none", "4795900"
		checkMismatch(h, build)
		exec(`INSERT INTO structs.struct_attribute(id,object_id,attribute_type,val)
			  VALUES ('1-5-999243','5-999243','status',1)`)
		build.status, build.expected = "1", "0"
		checkMismatch(h+1, build)
		exec(`INSERT INTO structs.struct_attribute(id,object_id,attribute_type,val)
			  VALUES ('2-5-999243','5-999243','blockStartBuild',18446744073709551615)`)
		build.start, build.expected = "18446744073709551615", "18446744073709551615"
		checkMismatch(h+1, build)
		exec(`UPDATE structs.struct_attribute SET val=0 WHERE id='2-5-999243'`)
		build.start, build.expected = "0", "0"
		checkMismatch(h+1, build)
	})
}
