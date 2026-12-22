package readmodel

import (
	"testing"

	"sync-state/internal/buffers"
)

func TestDirtySnapshotRestore(t *testing.T) {
	d := NewDirty()
	d.Player("1-1")
	snap := d.Snapshot()
	d.Player("1-2")
	d.Guild("0-7")
	d.PlayerLabel("1-4")
	d.GuildLabel("0-8")
	d.Address("pool")
	d.Depot("12-7")
	d.StructsLoad("1-3")
	d.Restore(snap)

	if _, ok := d.Players["1-1"]; !ok {
		t.Fatal("original player missing after restore")
	}
	if _, ok := d.Players["1-2"]; ok {
		t.Fatal("post-snapshot player survived restore")
	}
	if len(d.LoadPlayers) != 0 {
		t.Fatal("post-snapshot load survived restore")
	}
	if len(d.Guilds)+len(d.guildBanks)+len(d.guildMetrics)+len(d.guildLabels)+len(d.collateralAddresses)+len(d.playerLabels) != 0 {
		t.Fatalf("post-snapshot guilds survived restore: %v", d.Guilds)
	}
	if ids := d.DepotIDs(); ids == nil || len(ids) != 0 {
		t.Fatalf("restored depot scope must be empty and non-nil: %v", ids)
	}
}

func TestModelOrder(t *testing.T) {
	want := []string{
		"inventory", "guild_bank", "leaderboard_player", "leaderboard_guild",
		"leaderboard_reactor", "leaderboard_provider", "leaderboard_substation",
		"work",
	}
	if len(modelNames) != len(want) {
		t.Fatalf("modelNames=%v want %v", modelNames, want)
	}
	for i, name := range want {
		if modelNames[i] != name {
			t.Fatalf("modelNames[%d]=%s want %s", i, modelNames[i], name)
		}
	}
}

func TestDirtyNilSafe(t *testing.T) {
	var d *Dirty
	d.Address("a")
	d.Player("1-1")
	d.Guild("0-1")
	d.Depot("12-1")
	d.StructsLoad("1-1")
	d.Ledger([]buffers.LedgerRow{{Address: "a", Action: "minted", Denom: "uguild.0-1"}})
	snap := d.Snapshot()
	d.Restore(snap)
	if d != nil {
		t.Fatal("nil Dirty should stay nil")
	}
}

func TestDirtyMergeUnionsEverySet(t *testing.T) {
	a := NewDirty()
	a.Player("1-1")
	a.Guild("0-1")
	b := NewDirty()
	b.Player("1-2")
	b.Address("addr")
	b.PlayerLabel("1-3")
	b.GuildLabel("0-3")
	b.GuildBank("0-2")
	b.Reactor("3-1")
	b.Provider("10-1")
	b.Substation("4-1")
	b.Depot("12-1")
	b.Depot("12-1")
	b.Depot("")
	b.GridObject("1-2")
	b.StructsLoad("1-3")
	a.Merge(b)
	a.Merge(nil)

	for name, got := range map[string]int{
		"players": len(a.Players), "guilds": len(a.Guilds), "addresses": len(a.Addresses),
		"guildLabels": len(a.guildLabels), "guildBanks": len(a.guildBanks), "guildMetrics": len(a.guildMetrics),
		"collateralAddresses": len(a.collateralAddresses), "playerLabels": len(a.playerLabels),
		"reactors": len(a.Reactors), "providers": len(a.Providers),
		"substations": len(a.Substations), "grid": len(a.GridObjects), "depots": len(a.Depots), "loads": len(a.LoadPlayers),
	} {
		want := 1
		if name == "players" || name == "guildBanks" || name == "guildMetrics" {
			want = 2
		}
		if got != want {
			t.Fatalf("%s=%d want %d", name, got, want)
		}
	}
}

func TestInventoryPlayersDefaultsToPlayersBeforeExpand(t *testing.T) {
	d := NewDirty()
	d.Player("1-1")
	if got := d.InventoryPlayerIDs(); len(got) != 1 || got[0] != "1-1" {
		t.Fatalf("InventoryPlayerIDs=%v want [1-1]", got)
	}
	d.inventoryPlayers = map[string]struct{}{}
	d.Player("1-2")
	if got := d.InventoryPlayerIDs(); len(got) != 0 {
		t.Fatalf("expanded InventoryPlayerIDs=%v want []", got)
	}
}

func TestDirtyLedgerMarksAddressesAndGuildSupply(t *testing.T) {
	d := NewDirty()
	d.Ledger([]buffers.LedgerRow{
		{Address: "addr1", Action: "send", Denom: "ualpha"},
		{Address: "pool", Action: "minted", Denom: "uguild.0-9"},
		{Address: "pool", Action: "transfer", Denom: "uguild.0-8"},
	})
	if len(d.Addresses) != 2 {
		t.Fatalf("addresses=%v", d.Addresses)
	}
	if len(d.Guilds) != 0 || len(d.collateralAddresses) != 1 {
		t.Fatalf("unexpected treasury or collateral refresh: %+v", d)
	}
	if _, ok := d.guildBanks["0-9"]; !ok {
		t.Fatal("minted guild denom did not dirty guild")
	}
	if _, ok := d.guildBanks["0-8"]; ok {
		t.Fatal("non-supply action dirtied guild")
	}
}
