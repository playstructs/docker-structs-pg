package events

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
)

func TestV024ProjectionProviderChanges(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx := context.Background()
		b := bctx()
		b.ChainID, b.Height = providerTestChain, protocol.V024TestnetHeight-1
		apply := func(h Handler, data any, want ...string) {
			t.Helper()
			b.EventIndex++
			b.Dirty = readmodel.NewDirty()
			if err := h.Handle(ctx, tx, b, mustJSON(t, data)); err != nil {
				t.Fatal(err)
			}
			if len(b.Dirty.Providers) != len(want) {
				t.Fatalf("%s refreshed providers %v, want %v", h.CompositeKey(), b.Dirty.ProviderIDs(), want)
			}
			for _, id := range want {
				if _, ok := b.Dirty.Providers[id]; !ok {
					t.Fatalf("missing provider %s", id)
				}
			}
		}
		p := map[string]any{
			"id": providerTestID, "index": "990670", "owner": "1-990670", "substationId": "4-990670",
			"rate": map[string]any{"amount": "10", "denom": "ualpha"}, "capacityMinimum": "1",
			"capacityMaximum": "18446744073709551615", "accessPolicy": "openMarket",
		}
		apply(providerHandler{}, p, providerTestID)
		apply(providerHandler{}, p)
		p["accessPolicy"] = "closedMarket"
		apply(providerHandler{}, p)
		b.Height++
		p["rateCapacity"], p["closing"], p["reserveSetAside"] = "1", false, false
		p["collateralReserve"], p["pendingEarnings"] = "", ""
		apply(providerHandler{}, p)
		p["rateCapacity"] = "4"
		apply(providerHandler{}, p, providerTestID)
		ledger := map[string]any{"providerId": providerTestID, "collateralReserve": "8", "pendingEarnings": "23", "reserveSetAside": false}
		apply(providerLedgerHandler{}, ledger)
		position := func() string {
			t.Helper()
			var row string
			if err := tx.QueryRow(ctx, `SELECT ctid::text FROM structs.provider WHERE id=$1
				AND collateral_reserve=8 AND pending_earnings=23`, providerTestID).Scan(&row); err != nil {
				t.Fatal(err)
			}
			return row
		}
		first := position()
		apply(providerLedgerHandler{}, ledger)
		if first != position() {
			t.Fatal("identical provider balance rewrote the provider")
		}
		ledger["reserveSetAside"] = true
		apply(providerLedgerHandler{}, ledger, providerTestID)
		p["id"], p["index"] = "10-990671", "990671"
		apply(providerHandler{}, p, "10-990671")
		a := map[string]any{"id": "11-990670", "providerId": providerTestID, "allocationId": "5-990670",
			"capacity": "20", "startBlock": "1", "endBlock": "3", "owner": "1-990670"}
		apply(agreementHandler{}, a, providerTestID)
		a["endBlock"], a["capacity"] = "5", "30"
		apply(agreementHandler{}, a)
		apply(agreementHandler{}, a)
		a["providerId"] = "10-990671"
		apply(agreementHandler{}, a, providerTestID, "10-990671")
	})
}

func TestV024ProjectionMembership(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx, b := context.Background(), bctx()
		b.ChainID, b.Height = providerTestChain, protocol.V024TestnetHeight-1
		const player, guild, other, station, next = "1-997711", "0-997711", "0-997712", "4-997711", "4-997712"
		g := map[string]any{"id": guild, "index": "997711", "owner": player, "name": "first",
			"rankPurchaseBasePrice": "0", "rankPurchaseStepIncrease": "0", "rankPurchaseMinimumRank": "0", "joinByRankPurchaseEnabled": false}
		p := map[string]any{"id": player, "index": "997711", "name": "holder", "primaryAddress": "structs1projection", "guildId": guild, "substationId": station}
		s := map[string]any{"id": station, "owner": player, "deletion_pending": false, "deletion_migration_substation_id": ""}
		bank := map[string]any{"bankCollateralPool": "projection-pool", "guildId": guild}
		apply := func(h Handler, data any) {
			t.Helper()
			handle(t, ctx, tx, h, b, mustJSON(t, data))
			b.EventIndex++
		}
		refresh := func() {
			t.Helper()
			if err := readmodel.Recompute(ctx, tx, b.Dirty, b.Height, b.BlockTime, readmodel.InventoryFromDeltas(nil)); err != nil {
				t.Fatal(err)
			}
		}
		apply(playerHandler{}, p)
		if len(b.Dirty.Players) != 1 || len(b.Dirty.Addresses) != 1 {
			t.Fatal("new primary ownership not invalidated")
		}
		apply(guildHandler{}, g)
		g["id"], g["index"], g["name"] = other, "997712", "second"
		apply(guildHandler{}, g)
		apply(substationHandler{}, s)
		s["id"] = next
		apply(substationHandler{}, s)
		apply(guildBankAddressHandler{}, bank)
		refresh()

		b.Dirty = readmodel.NewDirty()
		b.Height++
		g["name"] = "renamed"
		s["name"] = "renamed station"
		p["pfp"] = "changed"
		apply(guildHandler{}, g)
		apply(playerHandler{}, p)
		apply(substationHandler{}, s)
		apply(guildBankAddressHandler{}, bank)
		refresh()
		if len(b.Dirty.Addresses)+len(b.Dirty.Players)+len(b.Dirty.Substations)+len(b.Dirty.InventoryOwnerIDs()) != 0 {
			t.Fatalf("display changes or repeated pool tag propagated to balances or stations: %+v", b.Dirty)
		}
		b.Dirty = readmodel.NewDirty()
		p["guildId"], p["substationId"], p["name"] = other, next, "moved"
		apply(playerHandler{}, p)
		refresh()
		if len(b.Dirty.Players) != 1 || len(b.Dirty.Substations) != 2 || len(b.Dirty.InventoryOwnerIDs()) != 0 {
			t.Fatalf("unexpected scopes after transfer: %+v", b.Dirty)
		}
		var correct bool
		err := tx.QueryRow(ctx, `SELECT
			(SELECT player_count=0 FROM structs.api_leaderboard_guild WHERE guild_id=$1) AND
			(SELECT player_count=1 AND onchain_name='renamed' FROM structs.api_leaderboard_guild WHERE guild_id=$2) AND
			(SELECT player_count=0 FROM structs.api_leaderboard_substation WHERE substation_id=$3) AND
			(SELECT player_count=1 FROM structs.api_leaderboard_substation WHERE substation_id=$4) AND
			(SELECT guild_id=$2 AND username='moved' FROM structs.api_leaderboard_player WHERE player_id=$5)`,
			guild, other, station, next, player).Scan(&correct)
		if err != nil || !correct {
			t.Fatalf("inconsistent guild, player or station after move: %v", err)
		}
	})
}
