// Package readmodel maintains the indexer-owned structs.api_* current-state
// projections. Dirty is the per-block dependency set shared by event handlers.
// Work is not collected here: structs.api_work_refresh diffs view.work_live
// once per block after Recompute.
package readmodel

import "sync-state/internal/buffers"

// Dirty records authoritative entities whose projections must be recomputed.
// Maps are used so repeated events in one block remain bounded and idempotent.
type Dirty struct {
	Addresses   map[string]struct{}
	Players     map[string]struct{}
	Guilds      map[string]struct{}
	Reactors    map[string]struct{}
	Providers   map[string]struct{}
	Substations map[string]struct{}
	Depots      map[string]struct{}
	GridObjects map[string]struct{}

	// These dependencies are independent. A guild vault balance affects
	// inventory, a collateral/supply change revalues holders, and a move
	// between stations only changes group metrics.
	collateralAddresses map[string]struct{}
	guildBanks          map[string]struct{}
	guildLabels         map[string]struct{}
	guildMetrics        map[string]struct{}
	playerLabels        map[string]struct{}
	// Structure draw alone changes the guild member_load aggregate. It has
	// no effect on balances, token valuations or substation capacity.
	LoadPlayers map[string]struct{}
	// Immutable snapshot taken before dispatch under the projection lock.
	// It is valid only for a single streaming block.
	previousLoads map[string]guildLoad
	// Native claims need an exact query after staking or reactor changes;
	// merely dirtying a liquid balance does not invalidate existing evidence.
	NativeAddresses map[string]struct{}
	NativeReactors  map[string]struct{}

	// inventoryPlayers is the subset of Players whose api_inventory rows
	// can have changed: players marked directly by handlers plus owners of
	// dirty addresses. Expand fills it; nil means "not expanded yet", and
	// InventoryPlayerIDs falls back to Players.
	inventoryPlayers map[string]struct{}
}

func NewDirty() *Dirty {
	return &Dirty{
		Addresses:           map[string]struct{}{},
		Players:             map[string]struct{}{},
		Guilds:              map[string]struct{}{},
		Reactors:            map[string]struct{}{},
		Providers:           map[string]struct{}{},
		Substations:         map[string]struct{}{},
		Depots:              map[string]struct{}{},
		GridObjects:         map[string]struct{}{},
		collateralAddresses: map[string]struct{}{},
		guildBanks:          map[string]struct{}{},
		guildLabels:         map[string]struct{}{},
		guildMetrics:        map[string]struct{}{},
		playerLabels:        map[string]struct{}{},
		LoadPlayers:         map[string]struct{}{},
		NativeAddresses:     map[string]struct{}{},
		NativeReactors:      map[string]struct{}{},
	}
}

func add(m map[string]struct{}, id string) {
	if id != "" {
		m[id] = struct{}{}
	}
}

func (d *Dirty) Address(id string) {
	if d != nil {
		add(d.Addresses, id)
		add(d.collateralAddresses, id)
	}
}
func (d *Dirty) Player(id string) {
	if d != nil {
		add(d.Players, id)
	}
}

// PlayerLabel refreshes username and membership without resetting inventory.
func (d *Dirty) PlayerLabel(id string) {
	if d != nil {
		add(d.playerLabels, id)
	}
}

// Guild covers creation, removal, full backfill and explicit bank repairs.
func (d *Dirty) Guild(id string) {
	d.GuildInventory(id)
	d.GuildBank(id)
}

func (d *Dirty) GuildInventory(id string) {
	if d != nil {
		add(d.Guilds, id)
	}
}

func (d *Dirty) GuildBank(id string) {
	if d != nil {
		add(d.guildBanks, id)
		d.GuildMetrics(id)
	}
}

// GuildLabel changes only the display names on a projected guild row.
func (d *Dirty) GuildLabel(id string) {
	if d != nil {
		add(d.guildLabels, id)
	}
}

func (d *Dirty) GuildMetrics(id string) {
	if d != nil {
		add(d.guildMetrics, id)
	}
}
func (d *Dirty) Reactor(id string) {
	if d != nil {
		add(d.Reactors, id)
	}
}
func (d *Dirty) Provider(id string) {
	if d != nil {
		add(d.Providers, id)
	}
}
func (d *Dirty) Substation(id string) {
	if d != nil {
		add(d.Substations, id)
	}
}
func (d *Dirty) Depot(id string) {
	if d != nil {
		add(d.Depots, id)
	}
}
func (d *Dirty) StructsLoad(player string) {
	if d != nil {
		add(d.LoadPlayers, player)
	}
}
func (d *Dirty) GridObject(id string) {
	if d != nil {
		add(d.GridObjects, id)
	}
}

func (d *Dirty) NativeAddress(id string) {
	if d != nil {
		add(d.NativeAddresses, id)
		d.Address(id)
	}
}

func (d *Dirty) NativeReactor(id string) {
	if d != nil {
		add(d.NativeReactors, id)
	}
}

// Ledger marks every address touched by buffered ledger rows and guilds whose
// token supply changed. Call before Buffer.Flush resets the ledger slice.
func (d *Dirty) Ledger(rows []buffers.LedgerRow) {
	if d == nil {
		return
	}
	for _, row := range rows {
		add(d.Addresses, row.Address)
		if row.Denom == "ualpha" {
			add(d.collateralAddresses, row.Address)
		}
		const prefix = "uguild."
		if len(row.Denom) > len(prefix) && row.Denom[:len(prefix)] == prefix &&
			(row.Action == "genesis" || row.Action == "minted" || row.Action == "burned") {
			d.GuildBank(row.Denom[len(prefix):])
		}
	}
}

type Snapshot struct{ value *Dirty }

func cloneSet(src map[string]struct{}) map[string]struct{} {
	dst := make(map[string]struct{}, len(src))
	for k := range src {
		dst[k] = struct{}{}
	}
	return dst
}

func (d *Dirty) Snapshot() Snapshot {
	if d == nil {
		return Snapshot{}
	}
	return Snapshot{value: &Dirty{
		Addresses: cloneSet(d.Addresses), Players: cloneSet(d.Players),
		Guilds: cloneSet(d.Guilds), Reactors: cloneSet(d.Reactors),
		Providers: cloneSet(d.Providers), Substations: cloneSet(d.Substations),
		Depots: cloneSet(d.Depots), GridObjects: cloneSet(d.GridObjects),
		collateralAddresses: cloneSet(d.collateralAddresses),
		guildBanks:          cloneSet(d.guildBanks), guildMetrics: cloneSet(d.guildMetrics),
		guildLabels:     cloneSet(d.guildLabels),
		playerLabels:    cloneSet(d.playerLabels),
		LoadPlayers:     cloneSet(d.LoadPlayers),
		previousLoads:   d.previousLoads,
		NativeAddresses: cloneSet(d.NativeAddresses), NativeReactors: cloneSet(d.NativeReactors),
	}}
}

func (d *Dirty) Restore(s Snapshot) {
	if d == nil || s.value == nil {
		return
	}
	*d = *s.value
}

// Merge unions other's handler-marked entities into d. Only valid before
// Expand: the expansion-derived inventory set is not carried over.
func (d *Dirty) Merge(other *Dirty) {
	if d == nil || other == nil {
		return
	}
	d.previousLoads = nil
	for _, pair := range [][2]map[string]struct{}{
		{d.Addresses, other.Addresses}, {d.Players, other.Players},
		{d.Guilds, other.Guilds}, {d.Reactors, other.Reactors},
		{d.collateralAddresses, other.collateralAddresses},
		{d.guildBanks, other.guildBanks}, {d.guildMetrics, other.guildMetrics},
		{d.guildLabels, other.guildLabels},
		{d.playerLabels, other.playerLabels},
		{d.Providers, other.Providers}, {d.Substations, other.Substations},
		{d.Depots, other.Depots}, {d.GridObjects, other.GridObjects},
		{d.LoadPlayers, other.LoadPlayers},
		{d.NativeAddresses, other.NativeAddresses}, {d.NativeReactors, other.NativeReactors},
	} {
		for k := range pair[1] {
			pair[0][k] = struct{}{}
		}
	}
}

func keys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func (d *Dirty) AddressIDs() []string    { return keys(d.Addresses) }
func (d *Dirty) PlayerIDs() []string     { return keys(d.Players) }
func (d *Dirty) GuildIDs() []string      { return keys(d.Guilds) }
func (d *Dirty) ReactorIDs() []string    { return keys(d.Reactors) }
func (d *Dirty) ProviderIDs() []string   { return keys(d.Providers) }
func (d *Dirty) SubstationIDs() []string { return keys(d.Substations) }
func (d *Dirty) DepotIDs() []string      { return keys(d.Depots) }
func (d *Dirty) GridObjectIDs() []string { return keys(d.GridObjects) }

func (d *Dirty) InventoryPlayerIDs() []string {
	if d.inventoryPlayers == nil {
		return keys(d.Players)
	}
	return keys(d.inventoryPlayers)
}

func (d *Dirty) InventoryOwnerIDs() []string {
	return append(d.InventoryPlayerIDs(), d.GuildIDs()...)
}
