package events

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/protocol"
)

func TestV024AddressGuildReassignment(t *testing.T) {
	conn := connect(t)
	for _, tc := range []struct {
		name     string
		receiver Handler
		raw      string
	}{
		{"address", addressHandler{}, `{"address":"structs1guildreassign","playerId":"1-991072"}`},
		{"association", addressAssociationHandler{}, `{"address":"structs1guildreassign","playerIndex":"991072","registrationStatus":"approved"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inTx(t, conn, func(tx pgx.Tx) {
				ctx := context.Background()
				const address = "structs1guildreassign"
				if _, err := tx.Exec(ctx, `INSERT INTO structs.player(id,guild_id,primary_address) VALUES
				('1-991071','0-991071','structs1original991071'),('1-991072','0-991072','structs1original991072')`); err != nil {
					t.Fatal(err)
				}
				b := bctx()
				b.ChainID, b.Height = protocol.TestnetChainID, protocol.V024TestnetHeight-1
				if err := (addressHandler{}).Handle(ctx, tx, b, []byte(`{"address":"structs1guildreassign","playerId":"1-991071"}`)); err != nil {
					t.Fatal(err)
				}
				if err := (addressAssociationHandler{}).Handle(ctx, tx, b, []byte(`{"address":"structs1guildreassign","playerIndex":"991071","registrationStatus":"revoked"}`)); err != nil {
					t.Fatal(err)
				}
				b = bctx()
				b.ChainID, b.Height = protocol.TestnetChainID, protocol.V024TestnetHeight
				apply := func() {
					t.Helper()
					if err := tc.receiver.Handle(ctx, tx, b, []byte(tc.raw)); err != nil {
						t.Fatal(err)
					}
					var ok bool
					if err := tx.QueryRow(ctx, `SELECT player_id='1-991072' AND guild_id='0-991072' AND status='approved'
						FROM structs.player_address WHERE address=$1`, address).Scan(&ok); err != nil || !ok {
						t.Fatalf("reassigned address has stale ownership, guild or status: %v", err)
					}
				}
				apply()
				for _, player := range []string{"1-991071", "1-991072"} {
					if _, ok := b.Dirty.Players[player]; !ok {
						t.Errorf("missing invalidation for %s", player)
					}
				}
				// A replay also repairs a stale guild with unchanged owner and status.
				if _, err := tx.Exec(ctx, `UPDATE structs.player_address SET guild_id=NULL WHERE address=$1`, address); err != nil {
					t.Fatal(err)
				}
				apply()
				b = bctx()
				apply()
				if len(b.Dirty.Addresses)+len(b.Dirty.Players) != 0 {
					t.Error("unchanged address dirtied projections")
				}
			})
		})
	}
}
