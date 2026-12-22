package readmodel

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/buffers"
)

type windowBlock struct {
	height int64
	ledger []windowLedgerRow
}

type windowLedgerRow struct {
	address, amount, action, direction, denom string
}

func (b windowBlock) apply(t *testing.T, ctx context.Context, tx pgx.Tx) (*Dirty, []buffers.LedgerDelta) {
	t.Helper()
	d := NewDirty()
	var deltas []buffers.LedgerDelta
	for _, r := range b.ledger {
		seedIsolatedLedger(t, ctx, tx, r.address, r.amount, r.action, r.direction, r.denom, b.height)
		delta := r.amount
		if r.direction == "debit" {
			delta = "-" + r.amount
		}
		deltas = append(deltas, buffers.LedgerDelta{Address: r.address, Denom: r.denom, Delta: delta})
		d.Ledger([]buffers.LedgerRow{{Address: r.address, Action: r.action, Denom: r.denom}})
	}
	return d, deltas
}

func projectionSnapshot(t *testing.T, ctx context.Context, tx pgx.Tx, guild string, players, addresses []string) string {
	t.Helper()
	var snap string
	if err := tx.QueryRow(ctx, `
SELECT jsonb_build_object(
  'inventory', (SELECT COALESCE(jsonb_agg(to_jsonb(i) ORDER BY owner_type, owner_id, denom), '[]')
                  FROM structs.api_inventory i
                 WHERE (owner_type='player' AND owner_id = ANY($2::varchar[]))
                    OR (owner_type='address' AND owner_id = ANY($3::varchar[]))),
  'players',   (SELECT COALESCE(jsonb_agg(to_jsonb(p) ORDER BY player_id), '[]')
                  FROM structs.api_leaderboard_player p WHERE player_id = ANY($2::varchar[])),
  'guild',     (SELECT COALESCE(jsonb_agg(to_jsonb(g)), '[]')
                  FROM structs.api_leaderboard_guild g WHERE guild_id = $1),
  'bank',      (SELECT COALESCE(jsonb_agg(to_jsonb(b) ORDER BY denom), '[]')
                  FROM structs.api_guild_bank b WHERE guild_id = $1)
)::text`, guild, players, addresses).Scan(&snap); err != nil {
		t.Fatal(err)
	}
	return snap
}

// A bulk window merges every block's dirty set and ledger deltas and
// recomputes once; the projections must match per-block recompute.
func TestWindowRecomputeMatchesPerBlock(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		guild := "0-991130"
		denom := "uguild." + guild
		p1, p2 := "1-991131", "1-991132"
		a1, a2 := "structs1isowin1", "structs1isowin2"
		seedIsolatedGuild(t, ctx, tx, guild, "iso-window")
		seedIsolatedPlayer(t, ctx, tx, p1, "iso-win-1", guild, "")
		seedIsolatedPlayer(t, ctx, tx, p2, "iso-win-2", guild, "")
		if _, err := tx.Exec(ctx, `
INSERT INTO structs.player_address (address, player_id, status, created_at, updated_at) VALUES
  ($1, $3, 'approved', NOW(), NOW()),
  ($2, $4, 'approved', NOW(), NOW())
ON CONFLICT (address) DO UPDATE SET player_id = EXCLUDED.player_id`, a1, a2, p1, p2); err != nil {
			t.Fatal(err)
		}
		blocks := []windowBlock{
			{height: 900000001, ledger: []windowLedgerRow{
				{a1, "100", "received", "credit", "ualpha"},
				{a2, "50", "minted", "credit", denom},
			}},
			{height: 900000002, ledger: []windowLedgerRow{
				{a1, "30", "sent", "debit", "ualpha"},
				{a2, "20", "sent", "debit", denom},
				{a1, "20", "received", "credit", denom},
			}},
			{height: 900000003, ledger: []windowLedgerRow{
				{a1, "20", "sent", "debit", denom},
				{a2, "20", "received", "credit", denom},
			}},
		}
		last := blocks[len(blocks)-1].height
		when := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		players, addresses := []string{p1, p2}, []string{a1, a2}

		if _, err := tx.Exec(ctx, `SAVEPOINT window_equivalence`); err != nil {
			t.Fatal(err)
		}
		for _, b := range blocks {
			d, deltas := b.apply(t, ctx, tx)
			if err := Recompute(ctx, tx, d, b.height, when, InventoryFromDeltas(deltas)); err != nil {
				t.Fatalf("per-block recompute at %d: %v", b.height, err)
			}
		}
		perBlock := projectionSnapshot(t, ctx, tx, guild, players, addresses)
		for _, want := range []string{`"owner_id": "` + p1 + `"`, `"owner_id": "` + a2 + `"`, `"player_id": "` + p2 + `"`, `"guild_id": "` + guild + `"`, `"supply": 50`} {
			if !strings.Contains(perBlock, want) {
				t.Fatalf("per-block snapshot missing %s: %s", want, perBlock)
			}
		}
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT window_equivalence`); err != nil {
			t.Fatal(err)
		}

		window := NewDirty()
		var windowDeltas []buffers.LedgerDelta
		for _, b := range blocks {
			d, deltas := b.apply(t, ctx, tx)
			window.Merge(d)
			windowDeltas = append(windowDeltas, deltas...)
		}
		if err := Recompute(ctx, tx, window, last, when, InventoryFromDeltas(windowDeltas)); err != nil {
			t.Fatalf("window recompute: %v", err)
		}
		windowed := projectionSnapshot(t, ctx, tx, guild, players, addresses)
		if perBlock != windowed {
			t.Fatalf("window recompute diverged\nper-block: %s\nwindow:    %s", perBlock, windowed)
		}
	})
}

// Players reached only through guild-token holdings get their leaderboard
// row recomputed but their api_inventory rows are left alone.
func TestGuildTokenFanOutSkipsInventoryRebuild(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		guild := "0-991140"
		denom := "uguild." + guild
		holder := "1-991141"
		seedIsolatedGuild(t, ctx, tx, guild, "iso-fanout")
		seedIsolatedPlayer(t, ctx, tx, holder, "iso-fanout", "", "")
		if _, err := tx.Exec(ctx, `
INSERT INTO structs.api_inventory(owner_type, owner_id, denom, balance)
VALUES ('player', $1, $2, 777)
ON CONFLICT DO NOTHING`, holder, denom); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM structs.api_leaderboard_player WHERE player_id=$1`, holder); err != nil {
			t.Fatal(err)
		}
		d := NewDirty()
		d.Guild(guild)
		if err := Recompute(ctx, tx, d, 900000010, time.Now().UTC(), InventoryFromDeltas(nil)); err != nil {
			t.Fatal(err)
		}
		if _, ok := d.Players[holder]; !ok {
			t.Fatalf("guild token holder %s not expanded into Players", holder)
		}
		for _, id := range d.InventoryPlayerIDs() {
			if id == holder {
				t.Fatalf("guild token holder %s scheduled for inventory rebuild", holder)
			}
		}
		var bal string
		if err := tx.QueryRow(ctx, `
SELECT balance::text FROM structs.api_inventory
WHERE owner_type='player' AND owner_id=$1 AND denom=$2`, holder, denom).Scan(&bal); err != nil {
			t.Fatal(err)
		}
		if bal != "777" {
			t.Fatalf("fan-out rewrote holder inventory: balance=%s", bal)
		}
		var n int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM structs.api_leaderboard_player WHERE player_id=$1`, holder).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("fan-out did not recompute holder leaderboard row (rows=%d)", n)
		}
	})
}

// A clock rollover changes member_load, never collateral, supply, inventory
// or token valuations. A regular financial change in the same bulk window
// must still cause all the usual refreshes.
func TestV024LoadOnlyRefresh(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		const guild, player = "0-995116", "1-995116"
		seedIsolatedGuild(t, ctx, tx, guild, "load-only")
		seedIsolatedPlayer(t, ctx, tx, player, "load-only", guild, "")
		// Deliberate sentinel values with no backing ledger rows. An unwanted
		// inventory or bank rebuild would replace them.
		if _, err := tx.Exec(ctx, `
			INSERT INTO structs.grid(id,object_id,object_type,attribute_type,val)
			VALUES ('4-1-995116','1-995116','player','structsLoad',25000);
			INSERT INTO structs.api_guild_bank(guild_id,denom,collateral,supply)
			VALUES ('0-995116','uguild.0-995116',300,100);
			INSERT INTO structs.api_inventory(owner_type,owner_id,denom,balance)
			VALUES ('player','1-995116','uguild.0-995116',17)`); err != nil {
			t.Fatal(err)
		}
		d := NewDirty()
		d.StructsLoad(player)
		if err := Recompute(ctx, tx, d, 4796001, time.Now().UTC(), InventoryFromDeltas(nil)); err != nil {
			t.Fatal(err)
		}
		if len(d.Players)+len(d.Guilds)+len(d.InventoryOwnerIDs()) != 0 {
			t.Fatalf("expanded financial dependencies for load only: %+v", d)
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT member_load=25000 AND collateral=300 AND supply=100 AND
			(SELECT balance=17 FROM structs.api_inventory WHERE owner_type='player' AND owner_id=$1 AND denom='uguild.0-995116')
			FROM structs.api_leaderboard_guild WHERE guild_id=$2`, player, guild).Scan(&ok); err != nil || !ok {
			t.Fatalf("load refresh changed inventory or omitted guild metrics: %v", err)
		}
		withBank := NewDirty()
		withBank.Merge(d)
		withBank.Guild(guild)
		if err := Recompute(ctx, tx, withBank, 4796002, time.Now().UTC(), InventoryFromDeltas(nil)); err != nil {
			t.Fatal(err)
		}
		if _, ok := withBank.Players[player]; !ok {
			t.Fatal("missed concurrent guild invalidation")
		}
		if err := tx.QueryRow(ctx, `SELECT member_load=25000 AND collateral IS NULL AND supply IS NULL
			FROM structs.api_leaderboard_guild WHERE guild_id=$1`, guild).Scan(&ok); err != nil || !ok {
			t.Fatalf("mixed refresh omitted bank rebuild: %v", err)
		}
	})
}

// Exercise the same cross-block merge path used during catch-up. The
// holder belongs to neither guild and both guilds share a station.
func TestV024ProjectionScopes(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		const guild, other, station = "0-993901", "0-993902", "4-993901"
		const member, holder = "1-993901", "1-993903"
		const pool, vault = "projection-pool", "projection-vault"
		seedIsolatedGuild(t, ctx, tx, guild, "first")
		seedIsolatedGuild(t, ctx, tx, other, "second")
		seedIsolatedPlayer(t, ctx, tx, member, "first", guild, station)
		seedIsolatedPlayer(t, ctx, tx, "1-993902", "second", other, station)
		seedIsolatedPlayer(t, ctx, tx, holder, "holder", "", "")
		if _, err := tx.Exec(ctx, `INSERT INTO structs.substation(id,owner) VALUES ($1,$2)`, station, member); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO structs.vault(owner_id,address,account_number) VALUES ($1,$2,0)`, guild, vault); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO structs.address_tag(address,label,entry)
VALUES ($1,'Type','Bank Collateral Pool'),($1,'GuildId',$2)`, pool, guild); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO structs.api_inventory(owner_type,owner_id,denom,balance)
VALUES ('player',$1,$2,777)`, holder, "uguild."+guild); err != nil {
			t.Fatal(err)
		}

		expand := func(block *Dirty) *Dirty {
			t.Helper()
			d := NewDirty()
			d.Merge(block)
			if err := Expand(ctx, tx, d); err != nil {
				t.Fatal(err)
			}
			return d
		}
		block := NewDirty()
		block.GuildMetrics(guild)
		block.PlayerLabel(member)
		block.Substation(station)
		block.Address(vault)
		block.Ledger([]buffers.LedgerRow{{Address: pool, Action: "received", Denom: "uguild." + guild}})
		d := expand(block)
		if _, ok := d.Players[member]; !ok || len(d.Players) != 1 || len(d.inventoryPlayers) != 0 || len(d.guildBanks) != 0 || len(d.Guilds) != 1 {
			t.Fatalf("membership, vault or non-alpha balance triggered revaluation: %+v", d)
		}
		block = NewDirty()
		block.GridObject(station)
		d = expand(block)
		if len(d.guildMetrics) != 2 || len(d.Substations) != 1 || len(d.Players)+len(d.guildBanks)+len(d.Guilds) != 0 {
			t.Fatalf("shared station should only refresh both guilds and the station: %+v", d)
		}

		for _, row := range []buffers.LedgerRow{
			{Address: pool, Action: "received", Denom: "ualpha"},
			{Address: "projection-module", Action: "burned", Denom: "uguild." + guild},
		} {
			block = NewDirty()
			block.Ledger([]buffers.LedgerRow{row})
			d = expand(block)
			if _, ok := d.Players[holder]; !ok || len(d.Players) != 1 || len(d.guildBanks) != 1 || len(d.guildMetrics) != 1 || len(d.InventoryOwnerIDs()) != 0 {
				t.Fatalf("%s should revalue only token holders: %+v", row.Action, d)
			}
		}

		// A repeated repair with identical source records leaves all rows in place.
		d.Substation(station)
		refresh := func() string {
			t.Helper()
			for _, fn := range []func(context.Context, pgx.Tx, *Dirty) error{recomputeGuildBank, recomputeGuilds, recomputeSubstations} {
				if err := fn(ctx, tx, d); err != nil {
					t.Fatal(err)
				}
			}
			var rows string
			if err := tx.QueryRow(ctx, `SELECT b.ctid::text || g.ctid::text || s.ctid::text
FROM structs.api_guild_bank b JOIN structs.api_leaderboard_guild g USING(guild_id)
CROSS JOIN structs.api_leaderboard_substation s WHERE b.guild_id=$1 AND s.substation_id=$2`, guild, station).Scan(&rows); err != nil {
				t.Fatal(err)
			}
			return rows
		}
		if first, second := refresh(), refresh(); first != second {
			t.Fatalf("unchanged projection rows rewritten: %s -> %s", first, second)
		}
	})
}
