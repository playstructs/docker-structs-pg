package readmodel

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/buffers"
)

func TestGuildSupplyIncludesGenesisEscrowAndOnlyAlphaCollateral(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		const guild, player = "0-995101", "1-995101"
		const holder, escrow, pool, pool2 = "supply-holder", "supply-protected-escrow", "supply-collateral", "supply-collateral-two"
		denom := "uguild." + guild
		seedIsolatedGuild(t, ctx, tx, guild, "supply-guild")
		seedIsolatedPlayer(t, ctx, tx, player, "supply-player", guild, "")
		if _, err := tx.Exec(ctx, `INSERT INTO structs.player_address(address,player_id,status) VALUES($1,$2,'approved')`, holder, player); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO structs.address_tag(address,label,entry) VALUES($1,'Type','Bank Collateral Pool'),($1,'GuildId',$2),($3,'Type','Bank Collateral Pool'),($3,'GuildId',$2)`, pool, guild, pool2); err != nil {
			t.Fatal(err)
		}
		seedIsolatedLedger(t, ctx, tx, holder, "100", "genesis", "credit", denom, 0)
		seedIsolatedLedger(t, ctx, tx, escrow, "50", "genesis", "credit", denom, 0)
		seedIsolatedLedger(t, ctx, tx, "supply-module", "20", "minted", "credit", denom, 1)
		seedIsolatedLedger(t, ctx, tx, "supply-module", "5", "burned", "debit", denom, 2)
		seedIsolatedLedger(t, ctx, tx, escrow, "10", "sent", "debit", denom, 3)
		seedIsolatedLedger(t, ctx, tx, "supply-unassociated", "10", "received", "credit", denom, 3)
		seedIsolatedLedger(t, ctx, tx, pool, "100", "received", "credit", "ualpha", 4)
		seedIsolatedLedger(t, ctx, tx, pool2, "100", "received", "credit", "ualpha", 4)
		seedIsolatedLedger(t, ctx, tx, pool, "9999", "received", "credit", "ibc/OTHER", 4)
		projectionBoundary(t, ctx, tx, 4)
		if _, err := tx.Exec(ctx, `INSERT INTO sync_state.native_staking_snapshot
(chain_id,address,required_height,source_height,bonded,unbonding,fetched_at)
SELECT 'ownership-test',address,4,4,0,0,NOW() FROM structs.asset_owner WHERE owner_id=$1`, player); err != nil {
			t.Fatal(err)
		}
		d := NewDirty()
		d.Guild(guild)
		d.Player(player)
		for _, address := range []string{holder, escrow, pool, pool2, "supply-module", "supply-unassociated"} {
			d.Address(address)
		}
		for i := 0; i < 2; i++ {
			if err := Recompute(ctx, tx, d, 4, time.Now().UTC(), InventoryFromLedger()); err != nil {
				t.Fatal(err)
			}
			var correct bool
			if err := tx.QueryRow(ctx, `SELECT supply=165 AND collateral=200 AND ratio=200::numeric/165
FROM structs.api_guild_bank WHERE guild_id=$1`, guild).Scan(&correct); err != nil || !correct {
				t.Fatalf("genesis supply/collateral wrong after pass %d: correct=%v err=%v", i, correct, err)
			}
			if err := tx.QueryRow(ctx, `SELECT minted_supply=165 AND collateral_balance=200 AND ratio=200::numeric/165
FROM view.guild_bank WHERE id=$1`, guild).Scan(&correct); err != nil || !correct {
				t.Fatalf("legacy bank view differs: correct=%v err=%v", correct, err)
			}
			if err := tx.QueryRow(ctx, `SELECT alpha_value=100*(200::numeric/165)
FROM structs.api_leaderboard_player WHERE player_id=$1`, player).Scan(&correct); err != nil || !correct {
				t.Fatalf("holder value differs: correct=%v err=%v", correct, err)
			}
		}
		var attributed int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM structs.asset_owner WHERE address=$1`, escrow).Scan(&attributed); err != nil || attributed != 0 {
			t.Fatalf("protected escrow incorrectly attributed: count=%d err=%v", attributed, err)
		}
	})
}

// A guild with 1,024 token holders should touch none of them on rename,
// and all of them once when supply and collateral change together.
func TestV024ProjectionRenameAndRedemption(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		const guild, pool, denom = "0-995201", "rename-pool", "uguild.0-995201"
		seedIsolatedGuild(t, ctx, tx, guild, "original")
		if _, err := tx.Exec(ctx, `INSERT INTO structs.address_tag(address,label,entry)
VALUES ($1,'Type','Bank Collateral Pool'),($1,'GuildId',$2)`, pool, guild); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO structs.player(id,index,username,guild_id,primary_address,created_at,updated_at)
SELECT '1-'||n,n,'holder'||n,$1,'structs1holder'||n,NOW(),NOW() FROM generate_series(8200001,8201024) n`, guild); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO structs.api_inventory(owner_type,owner_id,denom,balance)
SELECT 'player',id,$2,1 FROM structs.player WHERE guild_id=$1`, guild, denom); err != nil {
			t.Fatal(err)
		}
		seedIsolatedLedger(t, ctx, tx, "rename-module", "2048", "minted", "credit", denom, 1)
		seedIsolatedLedger(t, ctx, tx, pool, "2048", "received", "credit", "ualpha", 1)
		refresh := func(d *Dirty, n int, name string, value float64) {
			t.Helper()
			window := NewDirty()
			window.Merge(d)
			if err := Expand(ctx, tx, window); err != nil {
				t.Fatal(err)
			}
			if len(window.Players) != n || len(window.InventoryPlayerIDs()) != 0 {
				t.Fatalf("refreshing %d players (%d inventories), want %d players only", len(window.Players), len(window.InventoryPlayerIDs()), n)
			}
			for _, f := range []func(context.Context, pgx.Tx, *Dirty) error{recomputeGuildBank, recomputePlayers, recomputeGuilds} {
				if err := f(ctx, tx, window); err != nil {
					t.Fatal(err)
				}
			}
			var count int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM structs.api_leaderboard_player p
JOIN structs.api_leaderboard_guild g USING(guild_id) WHERE g.guild_id=$1 AND g.onchain_name=$2
AND g.player_count=1024 AND p.alpha_value=$3`, guild, name, value).Scan(&count); err != nil || count != 1024 {
				t.Fatalf("expected all holders at value %g with guild name %s, got %d: %v", value, name, count, err)
			}
		}
		d := NewDirty()
		d.Guild(guild)
		refresh(d, 1024, "original", 1)
		if _, err := tx.Exec(ctx, `UPDATE structs.guild SET name='renamed' WHERE id=$1`, guild); err != nil {
			t.Fatal(err)
		}
		d = NewDirty()
		d.GuildLabel(guild)
		refresh(d, 0, "renamed", 1)
		seedIsolatedLedger(t, ctx, tx, "rename-module", "1024", "burned", "debit", denom, 2)
		seedIsolatedLedger(t, ctx, tx, pool, "512", "sent", "debit", "ualpha", 2)
		d = NewDirty()
		d.Ledger([]buffers.LedgerRow{{Address: "rename-module", Action: "burned", Denom: denom}, {Address: pool, Action: "sent", Denom: "ualpha"}})
		refresh(d, 1024, "renamed", 1.5)
	})
}
