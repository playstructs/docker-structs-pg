package readmodel

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/timing"
)

func TestGuildLoadFollowsEffectiveGrid(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		const guild, other, miner, idle = "0-998001", "0-998002", "1-990945", "1-998001"
		exec := func(sql string) {
			t.Helper()
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		capture := func(ids ...string) *Dirty {
			t.Helper()
			d := NewDirty()
			exec("SET LOCAL ROLE structs_indexer")
			if err := d.CaptureGuildLoads(ctx, tx, ids, 4796002); err != nil {
				t.Fatal(err)
			}
			exec("RESET ROLE")
			return d
		}
		refreshGuild := func(d *Dirty, deltas int64) {
			t.Helper()
			traced, recorder := timing.New(ctx)
			exec("SET LOCAL ROLE structs_indexer")
			if err := recomputeGuilds(traced, tx, d); err != nil {
				t.Fatal(err)
			}
			exec("RESET ROLE")
			if recorder.Counts["projection_load_deltas"] != deltas {
				t.Fatalf("expected %d incremental members, got %v", deltas, recorder.Counts)
			}
		}
		check := func(id string, count int, want string) {
			t.Helper()
			var players int
			var projected, effective string
			err := tx.QueryRow(ctx, `
SELECT a.player_count, a.member_load::text,
       (SELECT sum(g.val)::text FROM structs.player p JOIN view.grid g ON g.object_id=p.id
        WHERE p.guild_id=a.guild_id AND g.attribute_type IN ('load','structsLoad'))
FROM structs.api_leaderboard_guild a WHERE a.guild_id=$1`, id).Scan(&players, &projected, &effective)
			if err != nil || players != count || projected != effective || effective != want {
				t.Fatalf("%s: players=%d load=%s view.grid=%s want %d/%s err=%v", id, players, projected, effective, count, want, err)
			}
		}

		exec(`INSERT INTO structs.production_clock VALUES
    (true,'structstestnet-111',4796000,to_timestamp(1728000000),20000,1,86400,3,6,1,0)
    ON CONFLICT (singleton) DO UPDATE SET day=20000,window_seconds=86400,mine_steps=3,refine_steps=6,work=1`)
		seedIsolatedGuild(t, ctx, tx, guild, "load")
		seedIsolatedGuild(t, ctx, tx, other, "load-other")
		seedIsolatedPlayer(t, ctx, tx, miner, "load-miner", guild, "")
		// Two members have both slots, the rest have no production history.
		// The mine uses the valid v1 job from structs-pg/tests/v024-work-load.sql.
		exec(`INSERT INTO structs.player(id,primary_address,guild_id)
    SELECT '1-'||i,'load-'||i,'0-998001' FROM generate_series(998001,998063) i;
INSERT INTO structs.grid(id,object_id,object_type,attribute_type,val)
    SELECT '4-'||id,id,'player','structsLoad',CASE WHEN id='1-990945' THEN 25010 ELSE 25000 END
    FROM structs.player WHERE guild_id='0-998001';
INSERT INTO structs.production_slot(player_id,kind,attempt,solved_day,has_solved,progress,snapshot_load,source_height)
    SELECT object_id,k,0,0,false,0,val,4796000 FROM structs.grid CROSS JOIN generate_series(1,2) k
    WHERE id IN ('4-1-990945','4-1-998001');
INSERT INTO structs.struct_type(id,category,planetary_mining,passive_draw_p) VALUES (990945,'planet','oreMiningRig',10);
INSERT INTO structs.struct(id,index,type,owner,location_type,location_id,operating_ambit,slot,is_destroyed)
    VALUES ('5-990945',990945,990945,'1-990945','planet','2-990945','land',0,false);
INSERT INTO structs.struct_attribute(id,object_id,object_type,attribute_type,val)
    VALUES ('1-5-990945','5-990945','struct','status',7);
INSERT INTO structs.planet_attribute(id,object_id,object_type,attribute_type,val)
    VALUES ('12-2-990945','2-990945','planet','blockStartOreMine',4796000),
           ('14-2-990945','2-990945','planet','oreMiningActiveQuantity',1);
UPDATE structs.production_slot SET struct_id='5-990945',planet_id='2-990945',attempt=1,job_day=20000,
    start_height=4796000,start_seconds=1728000000,start_nanos=0,draw=10,step=1,work=1,version=1,
    header=decode(repeat('aa',32),'hex'),challenge=decode('b210c6a3ee64da84d406fb781166165e45d37ab70394300692521f8e94936086','hex')
    WHERE player_id='1-990945' AND kind=1`)
		d := NewDirty()
		d.GuildMetrics(guild)
		refreshGuild(d, 0)
		check(guild, 64, "1600010")

		// Rollover discounts the booking before any raw grid write.
		exec(`UPDATE structs.production_clock SET day=20001,height=4796001,block_time=to_timestamp(1728086400)`)
		d = NewDirty()
		d.StructsLoad(miner)
		refreshGuild(d, 0)
		check(guild, 64, "1600000")

		exec(`INSERT INTO structs.api_refresh_state(model,source_height,source_time)
    SELECT 'leaderboard_guild',height,block_time FROM structs.production_clock
    ON CONFLICT(model) DO UPDATE SET source_height=EXCLUDED.source_height,source_time=EXCLUDED.source_time;
DELETE FROM structs.api_work_dirty WHERE id IN ('5-990945','2-990945')`)

		// A second player's booking evidence changed without a load event.
		// A delta for idle alone would miss the now invalid rig.
		exec("SAVEPOINT rig_status")
		d = capture(idle)
		exec(`UPDATE structs.struct_attribute SET val=3 WHERE id='1-5-990945'`)
		d.StructsLoad(idle)
		refreshGuild(d, 0)
		check(guild, 64, "18446744073711126615")
		exec("ROLLBACK TO SAVEPOINT rig_status")
		// Invalid idle progress contributes the uint64 sentinel even with no jobs.
		d = capture(idle)
		exec(`UPDATE structs.production_slot SET progress=1 WHERE player_id='1-998001' AND kind=2`)
		d.StructsLoad(idle)
		refreshGuild(d, 1)
		check(guild, 64, "18446744073711126615")

		// Settling the expired draw must not subtract it again.
		d = capture(idle, miner, miner)
		exec(`UPDATE structs.production_slot SET progress=0 WHERE player_id='1-998001' AND kind=2;
UPDATE structs.production_slot SET job_day=NULL,start_height=NULL,start_seconds=NULL,start_nanos=NULL,
    draw=NULL,step=NULL,work=NULL,version=NULL,header=NULL,challenge=NULL,snapshot_load=25000 WHERE player_id='1-990945';
UPDATE structs.grid SET val=25000 WHERE id='4-1-990945'`)
		d.StructsLoad(idle)
		d.StructsLoad(miner)
		d.StructsLoad(miner)
		refreshGuild(d, 2)
		check(guild, 64, "1600000")

		d = capture(miner)
		exec(`INSERT INTO structs.grid(id,object_id,object_type,attribute_type,val) VALUES ('3-1-990945','1-990945','player','load',7)`)
		d.StructsLoad(miner)
		refreshGuild(d, 1)
		check(guild, 64, "1600007")

		d = capture(miner)
		d.StructsLoad(miner)
		exec(`UPDATE structs.player SET guild_id='0-998002' WHERE id='1-990945'`)
		d.GuildMetrics(guild)
		d.GuildMetrics(other)
		refreshGuild(d, 0)
		check(guild, 63, "1575000")
		check(other, 1, "25007")

		// A missing hint for one player must fall back for the entire block.
		exec("SAVEPOINT retry_load")
		for _, tc := range []struct {
			mode   string
			deltas int64
		}{{"stale", 0}, {"missing", 0}, {"changed", 0}, {"complete", 2}} {
			if tc.mode == "stale" {
				exec(`UPDATE structs.api_refresh_state SET source_height=4796000 WHERE model='leaderboard_guild'`)
			}
			d = capture(miner, idle)
			switch tc.mode {
			case "missing":
				delete(d.previousLoads, idle)
			case "changed":
				exec(`UPDATE structs.api_leaderboard_guild SET member_load=1 WHERE guild_id='0-998002'`)
			}
			exec(`DELETE FROM structs.grid WHERE id='3-1-990945';
UPDATE structs.grid SET val=25011 WHERE id='4-1-998001'`)
			d.StructsLoad(miner)
			d.StructsLoad(idle)
			refreshGuild(d, tc.deltas)
			check(other, 1, "25000")
			check(guild, 63, "1575011")
			exec("ROLLBACK TO SAVEPOINT retry_load")
			check(other, 1, "25007")
			check(guild, 63, "1575000")
		}
	})
}
