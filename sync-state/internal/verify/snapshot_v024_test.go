package verify

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sync-state/internal/protocol"
)

func TestV024Snapshot(t *testing.T) {
	ctx := context.Background()
	const h = protocol.V024TestnetHeight
	in := Inputs{ChainID: protocol.TestnetChainID, SnapshotURL: "http://invalid.invalid"}
	if err := verifyV024Snapshot(ctx, in, h-1, nil); err != nil {
		t.Fatal("pre-upgrade verification used the new endpoints", err)
	}
	tx, err := connectPool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	in.Pool = tx
	if _, err := tx.Exec(ctx, `INSERT INTO structs.production_clock VALUES(true,'structstestnet-111',4796000,to_timestamp(1728000000),20000,1,86400,3,6,1,0);
 INSERT INTO structs.vault(owner_id,address,account_number,account_created) VALUES('12-777223','depot-test',22,true);
 INSERT INTO structs.fleet_depot(id,guild_id,denom) VALUES('12-777223','0-777223','uguild.0-777223');
 INSERT INTO structs.fleet_depot_listing SELECT '12-777223',i,1,2,10,0 FROM generate_series(2,13)i;
 INSERT INTO structs.struct_type(id,passive_draw_p) SELECT i,123 FROM generate_series(2,13)i
  ON CONFLICT(id) DO UPDATE SET passive_draw_p=123`); err != nil {
		t.Fatal(err)
	}
	var listings []string
	for i := 2; i <= 13; i++ {
		listings = append(listings, fmt.Sprintf(`{"typeId":"%d","bid":"1","ask":"2","maximum":"10","stock":"0"}`, i))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/cosmos/base/tendermint/v1beta1/node_info" {
			fmt.Fprint(w, `{"default_node_info":{"network":"structstestnet-111"}}`)
			return
		}
		w.Header().Set("X-Cosmos-Block-Height", r.Header.Get("X-Cosmos-Block-Height"))
		switch r.URL.Path {
		case "/structs/production/window":
			fmt.Fprint(w, `{"window":{"chainId":"structstestnet-111","version":1,"height":"4796000","day":"20000","deadline":"1728086400","work":"1","limit":"18446744073709551615","requiredBits":0,"rules":{"work":"1","windowSeconds":86400,"mineSteps":3,"refineSteps":6}}}`)
		case "/structs/fleet-depot":
			fmt.Fprintf(w, `{"depots":[{"guildId":"0-777223","denom":"uguild.0-777223","vaultAddress":"depot-test","closing":false,"height":"4796000","balance":"0","supply":"0","draw":"0","shortage":"0","depot":{"id":"12-777223","substationId":"","listings":[%s]}}],"pagination":{}}`, strings.Join(listings, ","))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	in.SnapshotURL = srv.URL
	counts := map[string]any{}
	if err := verifyV024Snapshot(ctx, in, h, counts); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE structs.fleet_depot_listing SET maximum=11 WHERE type_id=10`); err != nil {
		t.Fatal(err)
	}
	if err := verifyV024Snapshot(ctx, in, h, counts); err == nil || counts["v024_depot_differences"] != 1 {
		t.Fatalf("missed listing drift: %v, %v", err, counts)
	}
}
