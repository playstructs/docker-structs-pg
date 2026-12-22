package events

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/bank"
	"sync-state/internal/buffers"
	"sync-state/internal/db"
	"sync-state/internal/payload"
	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
	"sync-state/internal/rpc"
)

func depotContext() BlockContext {
	b := bctx()
	b.ChainID, b.Height, b.TxIndex, b.MsgIndex = protocol.TestnetChainID, protocol.V024TestnetHeight, 990812, 0
	return b
}

func TestFleetDepotProtocol(t *testing.T) {
	ctx := context.Background()
	b := depotContext()
	for _, h := range fleetDepotHandlers() {
		before := b
		before.Height--
		if err := h.Handle(ctx, nil, before, json.RawMessage(`{}`)); err == nil {
			t.Fatalf("accepted pre-upgrade %s", h.CompositeKey())
		}
		if err := h.Handle(ctx, nil, b, json.RawMessage(`{}`)); err == nil {
			t.Fatalf("accepted missing fields on %s", h.CompositeKey())
		}
	}
	if (depotHandler("FleetDepot")).CompositeKey() != "structs.structs.EventFleetDepot" ||
		(depotHandler("FleetDepotShipOut")).CompositeKey() != "structs.structs.EventFleetDepotShipOut.eventFleetDepotShipOutDetail" {
		t.Fatal("incorrect envelope or nested shipment registration")
	}
	cases := []struct {
		h    Handler
		body string
	}{
		{permissionHandler{}, `{"permissionId":"5-12@1-77","value":"2"}`},
		{permissionHandler{}, `{"permissionId":"12-12@1-77","value":"1"}`},
		{guildRankPermissionHandler{}, `{"objectId":"12-12","guildId":"0-13","permissions":"16","rank":"5"}`},
		{guildRankPermissionHandler{}, `{"objectId":"12-12","guildId":"0-12","permissions":"2","rank":"5"}`},
		{structDefenderClearHandler{}, `{"defendingStructId":"5-17"}`},
		{planetHandler{}, `{"id":"2-1","locationListLast":"","locationListCount":"0"}`},
		{ownerReactorDiversityHandler{}, `{"ownerId":"12-1","power":"0","squaredPower":"0","appliedBonus":"0"}`},
	}
	for _, tc := range cases {
		if err := tc.h.Handle(ctx, nil, b, json.RawMessage(tc.body)); err == nil {
			t.Errorf("accepted %s", tc.body)
		}
	}
	b.Height--
	if err := (vaultAddressHandler{}).Handle(ctx, nil, b, json.RawMessage(`{"ownerId":"12-1","vaultAddress":"vault","accountNumber":"1","accountCreated":true}`)); err == nil {
		t.Fatal("accepted restricted vault on v0.23")
	}
}

func TestFleetDepotStockValidation(t *testing.T) {
	valid := map[string]any{"depotId": "12-20", "guildId": "0-20", "denom": "uguild.0-20", "stockBefore": "18446744073709551614", "stockAfter": "18446744073709551615", "drawBefore": "12", "drawAfter": "24"}
	if _, err := stockChange(mustJSON(t, valid), 1, true); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{"stockBefore": "0", "stockAfter": "18446744073709551616", "drawBefore": "24", "drawAfter": nil, "guildId": "0-22", "denom": "ualpha"} {
		old := valid[k]
		valid[k] = v
		if _, err := stockChange(mustJSON(t, valid), 1, true); err == nil {
			t.Errorf("accepted invalid %s", k)
		}
		valid[k] = old
	}
}

func TestFleetDepotSnapshotValidation(t *testing.T) {
	type obj = map[string]any
	rows := make([]obj, 12)
	for i := range rows {
		rows[i] = obj{"typeId": i + 2, "bid": "1", "ask": "2", "maximum": "18446744073709551615", "stock": "0"}
	}
	snapshot := obj{"guildId": "0-1", "denom": "uguild.0-1", "depot": obj{"id": "12-1", "substationId": "", "listings": rows}}
	for field, invalid := range map[string]any{"typeId": 12, "maximum": "18446744073709551616", "bid": "1.5", "stock": nil} {
		old := rows[11][field]
		rows[11][field] = invalid
		if err := handleDepotSnapshot(context.Background(), nil, depotContext(), mustJSON(t, snapshot)); err == nil {
			t.Fatalf("accepted invalid final listing %s", field)
		}
		rows[11][field] = old
	}
}

func TestV024DepotVaultIdentity(t *testing.T) {
	ctx, b := context.Background(), depotContext()
	for _, id := range []string{"1-8", "12-4", "0-7"} {
		raw := mustJSON(t, map[string]any{"ownerId": id, "vaultAddress": protocol.VaultAddress("12-9"), "accountNumber": "8", "accountCreated": true})
		if err := (vaultAddressHandler{}).Handle(ctx, nil, b, raw); err == nil {
			t.Fatalf("accepted another owner's vault for %s", id)
		}
	}
}

func TestFleetDepotCustodyScope(t *testing.T) {
	ctx, b := context.Background(), depotContext()
	if err := db.CheckDepotCustody(ctx, nil, b.Dirty.DepotIDs()); err != nil {
		t.Fatal(err)
	}
	inTx(t, connect(t), func(tx pgx.Tx) {
		b.Height++
		vault := mustJSON(t, map[string]any{"ownerId": "12-990833", "vaultAddress": protocol.VaultAddress("12-990833"), "accountNumber": "990833", "accountCreated": true})
		if err := (vaultAddressHandler{}).Handle(ctx, tx, b, vault); err != nil {
			t.Fatal(err)
		}
		if err := FinishDepotBlock(ctx, tx, b); err == nil {
			t.Fatal("missed orphaned vault in changed set")
		}
		b.Dirty = readmodel.NewDirty()
		if err := FinishDepotBlock(ctx, tx, b); err != nil {
			t.Fatalf("unchanged custody should be skipped: %v", err)
		}
		b.Height--
		if err := FinishDepotBlock(ctx, tx, b); err == nil {
			t.Fatal("activation failed to audit orphaned vault outside changed set")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO structs.fleet_depot(id,guild_id,denom)
            VALUES ('12-990833','0-990833','uguild.0-990833')`); err != nil {
			t.Fatal(err)
		}
		if err := db.CheckDepotCustody(ctx, tx, []string{"12-990833"}); err == nil {
			t.Fatal("missing listings accepted")
		}
	})
}

func TestFleetDepotActivationAndShipments(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx, b := context.Background(), depotContext()
		b.TxIndex = 0
		type obj = map[string]any
		exec := func(sql string, args ...any) {
			t.Helper()
			if _, err := tx.Exec(ctx, sql, args...); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		check := func(sql string, args ...any) {
			t.Helper()
			var ok bool
			if err := tx.QueryRow(ctx, sql, args...).Scan(&ok); err != nil || !ok {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		handle := func(h Handler, v any) {
			t.Helper()
			b.EventIndex++
			if err := h.Handle(ctx, tx, b, mustJSON(t, v)); err != nil {
				t.Fatalf("%s: %v", h.CompositeKey(), err)
			}
		}
		actor := func(id string, v obj) obj {
			v["callerAddress"], v["playerId"] = "caller", "1-99080019"
			if id != "" {
				v["depotId"], v["guildId"] = "12-"+id, "0-"+id
			}
			return v
		}
		stock := func(id string, before, after int) obj {
			return obj{"depotId": "12-" + id, "guildId": "0-" + id, "denom": "uguild.0-" + id, "stockBefore": before, "stockAfter": after, "drawBefore": before * 12, "drawAfter": after * 12}
		}
		const a = "99080011"
		const c = "99080012"
		const player = "1-99080019"
		const oldID = "5-99080018"
		const newID = "5-99080019"
		const station = "4-99080019"
		const depotA = "12-" + a
		const depotC = "12-" + c
		const denom = "uguild.0-" + a
		vault := map[string]string{depotA: protocol.VaultAddress(depotA), depotC: protocol.VaultAddress(depotC), player: protocol.VaultAddress(player)}
		pay := func(payer, payee string, price, qty int) obj {
			return obj{"payerId": payer, "payeeId": payee, "payerAddress": vault[payer], "payeeAddress": vault[payee], "denom": denom, "unitPrice": price, "total": qty * price}
		}
		// Replay the same event positions through the bank pass. Unrelated
		// events are placeholders and never renumber a transfer or receipt.
		var stream []rpc.Event
		exchange := func(kind string, detail obj) BlockContext {
			t.Helper()
			p := detail["payment"].(obj)
			msg := rpc.Attribute{Key: "msg_index", Value: strconv.Itoa(b.MsgIndex)}
			for len(stream) <= b.EventIndex {
				stream = append(stream, rpc.Event{Type: "message"})
			}
			action := "/structs.structs.MsgFleetDepotBuy"
			if kind == "ShipOut" {
				action = "/structs.structs.MsgFleetDepotSell"
			}
			stream = append(stream, rpc.Event{Type: "message", Attributes: []rpc.Attribute{
				{Key: "action", Value: action}, msg,
			}}, rpc.Event{Type: "transfer", Attributes: []rpc.Attribute{
				{Key: "sender", Value: p["payerAddress"].(string)}, {Key: "recipient", Value: p["payeeAddress"].(string)},
				{Key: "amount", Value: fmt.Sprint(p["total"]) + denom}, msg,
			}}, rpc.Event{Type: "structs.structs.EventFleetDepot" + kind, Attributes: []rpc.Attribute{
				{Key: "eventFleetDepot" + kind + "Detail", Value: string(mustJSON(t, detail))}, msg,
			}})
			block, err := bank.MatchBlock(b.ChainID, b.Height, nil, []rpc.TxResult{{Events: stream}})
			if err != nil {
				t.Fatal(err)
			}
			b.EventIndex = len(stream) - 1
			tradeCtx := b
			tradeCtx.DepotPaymentIndex = block.DepotPaymentIndex(b.EventIndex)
			if tradeCtx.DepotPaymentIndex == nil || *tradeCtx.DepotPaymentIndex != b.EventIndex-1 {
				t.Fatalf("%s receipt %d lost original payment", kind, b.EventIndex)
			}
			if err := (depotHandler("FleetDepot" + kind)).Handle(ctx, tx, tradeCtx, mustJSON(t, detail)); err != nil {
				t.Fatal(err)
			}
			return tradeCtx
		}
		// Retire the pre-existing grant but keep a valid new grant in H.
		exec(`INSERT INTO structs.permission(id,object_id,val) VALUES ('5-99080018@1-99080019','5-99080018',2),('12-99080011@1-99080019','12-99080011',2)`)
		exec(`INSERT INTO structs.permission_guild_rank(object_id,guild_id,permission,rank) VALUES ('12-99080011','0-99080011',16,1)`)
		exec(`INSERT INTO structs.struct_type(id,passive_draw_p) SELECT i,3 FROM generate_series(2,13) i ON CONFLICT(id) DO UPDATE SET passive_draw_p=3`)
		exec(`INSERT INTO structs.substation(id) VALUES ('4-99080019')`)
		handle(gridHandler{}, obj{"attributeId": "6-4-99080019", "value": "120"})
		exec(`INSERT INTO structs.api_inventory(owner_type,owner_id,denom,balance) VALUES ('address',$1,'uguild.0-99080011',900)`, vault[depotA])
		exec(`INSERT INTO structs.api_inventory(owner_type,owner_id,denom,balance) VALUES ('address',$1,'uguild.0-99080011',220)`, vault[depotC])
		if err := StartDepotBlock(ctx, tx, b); err != nil {
			t.Fatal(err)
		}
		check(`SELECT NOT EXISTS (SELECT FROM structs.permission WHERE object_id IN ('5-99080018','12-99080011')) AND NOT EXISTS(SELECT FROM structs.permission_guild_rank WHERE object_id='12-99080011')`)
		for _, id := range []string{a, c} {
			handle(vaultAddressHandler{}, obj{"ownerId": "12-" + id, "vaultAddress": vault["12-"+id], "accountNumber": id, "accountCreated": id == a})
			if err := FinishDepotBlock(ctx, tx, b); err == nil {
				t.Fatal("orphan vault accepted")
			}
			var rows []obj
			for i := 2; i <= 13; i++ {
				row := obj{"typeId": i, "bid": "90", "ask": "110", "maximum": "18446744073709551615", "stock": "0"}
				if id == a && i == 2 {
					row["stock"] = "2"
				}
				rows = append(rows, row)
			}
			handle(depotHandler("FleetDepot"), obj{"guildId": "0-" + id, "denom": "uguild.0-" + id, "depot": obj{"id": "12-" + id, "substationId": "", "listings": rows}})
			handle(depotHandler("FleetDepotConnection"), actor(id, obj{"reason": "connect", "oldSubstationId": "", "newSubstationId": station, "supplyBefore": "0", "supplyAfter": "120"}))
		}
		check(`SELECT NOT EXISTS(SELECT FROM structs.asset_owner WHERE address IN ($1,$2))`, vault[depotA], vault[depotC])
		check(`SELECT draw=24 AND supply=120 AND balance=900 AND spendable=900 FROM view.fleet_depot WHERE id='12-99080011'`)
		check(`SELECT bid_quantity=8 AND ask_quantity=2 FROM view.fleet_depot_listing WHERE depot_id='12-99080011' AND type_id=2`)
		check(`SELECT spendable IS NULL FROM view.fleet_depot WHERE id='12-99080012'`)
		check(`SELECT count(*)=24 AND bool_and(maximum=18446744073709551615)
              FROM structs.fleet_depot_listing WHERE depot_id IN ('12-99080011','12-99080012')`)
		if err := db.CheckDepotCustody(ctx, tx, b.Dirty.DepotIDs()); err != nil {
			t.Fatal(err)
		}
		sp, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sp.Exec(ctx, `UPDATE structs.vault SET address=$1 WHERE owner_id=$2`, protocol.VaultAddress("12-99080099"), depotA); err != nil {
			t.Fatal(err)
		}
		if err := db.CheckDepotCustody(ctx, sp, []string{depotA}); err == nil {
			t.Fatal("misattributed vault accepted by custody checks")
		}
		if err := sp.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		handle(permissionHandler{}, obj{"permissionId": "12-99080011@1-99080019", "value": "1042"})
		handle(guildRankPermissionHandler{}, obj{"objectId": "12-99080011", "guildId": "0-99080011", "permissions": "16", "rank": "2"})
		check(`SELECT object_type='fleetDepot' AND val=1042 FROM structs.permission WHERE id='12-99080011@1-99080019'`)
		// Use the PostgreSQL 18 status upsert on production-shaped fixtures.
		// Older local servers can still exercise the same lifecycle trace.
		var version int
		if err := tx.QueryRow(ctx, "SELECT current_setting('server_version_num')::integer").Scan(&version); err != nil {
			t.Fatal(err)
		}
		status := func(id string, mask int) {
			t.Helper()
			v := obj{"attributeId": "1-" + id, "value": strconv.Itoa(mask)}
			if version >= 180000 {
				handle(structAttributeHandler{}, v)
				return
			}
			b.EventIndex++
			if _, err := recordHull(ctx, tx, b, id, "status", payload.Uint64(mask).PgValue(), nil, mustJSON(t, v)); err != nil {
				t.Fatal(err)
			}
		}
		create := func(id string) {
			handle(structHandler{}, obj{"id": id, "index": id[2:], "type": "2", "locationType": "fleet", "locationId": "9-99080019", "operatingAmbit": "land", "slot": 0, "owner": player})
		}
		trade := func(id string, before, after int) obj {
			return actor(a, obj{"structId": id, "fleetId": "9-99080019", "planetId": "2-99080019", "typeId": 2, "quantity": 1, "slot": 0, "operatingAmbit": "land", "stock": stock(a, before, after)})
		}
		create(oldID)
		b.MsgIndex++
		if version >= 180000 {
			// The defense clear and the terminal status are buffered until
			// after shipOut removes the protected hull and its owner mapping.
			exec(`INSERT INTO structs.fleet(id,owner,location_type,location_id,status)
				VALUES ('9-99080019','1-99080019','planet','2-99080019','away');
				INSERT INTO structs.player_object(object_id,player_id) VALUES ('5-99080017','1-99080019');
				INSERT INTO structs.struct_defender(defending_struct_id,protected_struct_id)
				VALUES ('5-99080017','5-99080018');
				INSERT INTO structs.struct_attribute(id,object_id,object_type,attribute_type,val)
				VALUES ('5-5-99080017','5-99080017','struct','protectedStructIndex',99080018)`)
			handle(structDefenderClearHandler{}, obj{"defendingStructId": "5-99080017", "protectedStructId": oldID})
		}
		handle(deleteHandler{}, oldID)
		status(oldID, 256)
		status(oldID, 0)
		if err := FinishDepotBlock(ctx, tx, b); err == nil {
			t.Fatal("missing sale receipt accepted")
		}
		sale := trade(oldID, 2, 3)
		sale["payment"], sale["statusBefore"], sale["terminalStatus"] = pay(depotA, player, 90, 1), 7, 256
		saleCtx := exchange("ShipOut", sale)
		if err := (depotHandler("FleetDepotShipOut")).Handle(ctx, tx, saleCtx, mustJSON(t, sale)); err != nil {
			t.Fatal("replay", err)
		}
		wrong := saleCtx
		other := *saleCtx.DepotPaymentIndex - 1
		wrong.DepotPaymentIndex = &other
		if err := (depotHandler("FleetDepotShipOut")).Handle(ctx, tx, wrong, mustJSON(t, sale)); err == nil {
			t.Fatal("conflicting payment link accepted")
		}
		sale["callerAddress"] = "changed"
		if err := (depotHandler("FleetDepotShipOut")).Handle(ctx, tx, saleCtx, mustJSON(t, sale)); err == nil {
			t.Fatal("conflicting replay accepted")
		}
		check(`SELECT NOT EXISTS(SELECT FROM structs.struct WHERE id='5-99080018') AND NOT EXISTS(SELECT FROM structs.player_object WHERE object_id='5-99080018')`)
		check(`SELECT string_agg(action||COALESCE(status::text,''),',' ORDER BY event_index)='delete,status256,status0,shipOut256' FROM structs.struct_lifecycle WHERE struct_id='5-99080018'`)
		if version >= 180000 {
			flushBuf(t, ctx, tx, b)
			check(`SELECT structs.object_owner('5-99080018') IS NULL AND
				array_agg(role ORDER BY role)=ARRAY['defender','owner','protected']
				FROM structs.planet_activity_player
				WHERE planet_id='2-99080019' AND player_id='1-99080019' AND block_height=4796000
				  AND category IN ('struct_status','struct_defense_remove')`)
		}
		b.MsgIndex++
		create(newID)
		status(newID, 135)
		buy := trade(newID, 3, 2)
		buy["payment"], buy["initialStatus"] = pay(player, depotA, 110, 1), 135
		exchange("ShipIn", buy)
		b.MsgIndex++
		handle(deleteHandler{}, obj{"objectId": newID})
		status(newID, 384)
		status(newID, 0)
		resale := trade(newID, 2, 3)
		resale["payment"], resale["statusBefore"], resale["terminalStatus"] = pay(depotA, player, 90, 1), 135, 384
		exchange("ShipOut", resale)
		b.MsgIndex++
		b.Dirty = readmodel.NewDirty()
		exchange("Import", actor("", obj{"typeId": 2, "quantity": 2, "source": stock(a, 3, 1), "receiver": stock(c, 0, 2), "payment": pay(depotC, depotA, 110, 2)}))
		if len(b.Dirty.Depots) != 2 {
			t.Fatal("import must mark both depots for validation")
		}
		handle(depotHandler("FleetDepotListing"), actor(a, obj{"denom": denom, "listing": obj{"typeId": 2, "bid": "1", "ask": "1", "maximum": "0", "stock": "1"}}))
		handle(depotHandler("FleetDepotTreasury"), actor(a, obj{"direction": "fund", "payerAddress": "from", "payeeAddress": "to", "amount": "900" + denom}))
		exec(`UPDATE structs.substation SET deletion_pending=TRUE WHERE id='4-99080019'`)
		check(`SELECT closing AND supply=0 AND shortage=24 FROM view.fleet_depot WHERE id='12-99080012'`)
		handle(depotHandler("FleetDepotConnection"), obj{"callerAddress": "", "playerId": "", "depotId": depotC, "guildId": "0-" + c, "reason": "stationClosed", "oldSubstationId": station, "newSubstationId": "", "supplyBefore": 0, "supplyAfter": 0})
		handle(depotHandler("FleetDepotSabotage"), actor("", obj{"typeId": 2, "quantity": 2, "stock": stock(c, 2, 0), "supply": 0, "shortageBefore": 24, "shortageAfter": 0}))
		check(`SELECT stock=1 AND maximum=0 AND bid_quantity=0 FROM view.fleet_depot_listing WHERE depot_id='12-99080011' AND type_id=2`)
		check(`SELECT stock=0 FROM structs.fleet_depot_listing WHERE depot_id='12-99080012' AND type_id=2`)
		check(`SELECT balance=900 FROM view.fleet_depot WHERE id='12-99080011'`)
		capture := bank.Capture(b.Height, nil, []rpc.TxResult{{Events: stream}})
		for _, expected := range []int{8, 0} {
			buf := buffers.New()
			if err := bank.ProcessBuffer(buf, b.BlockTime, b.ChainID, capture); err != nil {
				t.Fatal(err)
			}
			deltas, err := buf.Flush(ctx, tx)
			if err != nil || len(deltas) != expected {
				t.Fatalf("expected %d new bank deltas, got %+v (%v)", expected, deltas, err)
			}
			dirty := readmodel.NewDirty()
			dirty.Ledger(buf.Ledger)
			if err = readmodel.Recompute(ctx, tx, dirty, b.Height, b.BlockTime, readmodel.InventoryFromDeltas(deltas)); err != nil {
				t.Fatal(err)
			}
		}
		check(`SELECT balance=1050 FROM view.fleet_depot WHERE id='12-99080011'`)
		check(`SELECT balance=70 FROM structs.api_inventory WHERE owner_id=$1 AND denom='uguild.0-99080011'`, vault[player])
		check(`SELECT count(*)=8 AND sum(l.amount_p)=10 AND bool_and(l.amount=l.amount_p)
			FROM structs.ledger l JOIN structs.fleet_depot_receipt r
			  ON (r.chain_id,r.block_height,r.tx_index,r.msg_index,r.event_index) =
			     (l.chain_id,l.block_height,l.tx_index,l.msg_index,l.event_index/8)
			JOIN structs.ledger p
			  ON (p.time,p.chain_id,p.block_height,p.tx_index,p.msg_index) =
			     (r.block_time,r.chain_id,r.block_height,r.tx_index,-1)
			 AND p.event_index=r.payment_event_index*8 + CASE l.direction WHEN 'credit' THEN 0 ELSE 1 END
			 AND p.denom=r.detail->'payment'->>'denom' AND p.address=l.address
			 AND p.action=l.action AND p.amount_p=(r.detail->'payment'->>'total')::numeric
			WHERE l.denom='struct-2' AND r.depot_id='12-99080011'`)
		check(`SELECT count(*)=1 FROM structs.ledger WHERE address=$1 AND counterparty=$2
		      AND denom='struct-2' AND amount_p=2 AND action='purchase' AND direction='credit'`, vault[depotC], vault[depotA])
		check(`SELECT NOT EXISTS(SELECT FROM structs.api_inventory WHERE denom='struct-2')`)
		check(`SELECT NOT EXISTS(SELECT FROM structs.api_inventory_address_expected(
		       ARRAY[$1,$2,$3]::varchar[],TRUE) WHERE denom='struct-2')`, vault[depotA], vault[depotC], vault[player])
		check(`SELECT count(*)=0 FROM structs.struct_lifecycle WHERE action='destroyed' AND struct_id IN ('5-99080018','5-99080019')`)
		if err := FinishDepotBlock(ctx, tx, b); err != nil {
			t.Fatal(err)
		}
		b.Height++
		if err := StartDepotBlock(ctx, tx, b); err != nil {
			t.Fatal(err)
		}
		check(`SELECT rank=2 FROM structs.permission_guild_rank WHERE object_id='12-99080011'`)
		// One casualty; the delayed store cleanup has no second cause.
		create("5-99080020")
		status("5-99080020", 35)
		handle(depotHandler("StructDestroyed"), obj{"structId": "5-99080020", "ownerId": player, "typeId": 2, "locationType": "fleet", "locationId": "9-99080019", "operatingAmbit": "land", "slot": 0, "cause": "combat"})
		b.Height += 100
		status("5-99080020", 0)
		handle(deleteHandler{}, "5-99080020")
		check(fmt.Sprintf(`SELECT is_destroyed AND destroyed_block=%d FROM structs.struct WHERE id='5-99080020'`, protocol.V024TestnetHeight+1))
		check(`SELECT count(cause)=1 AND max(cause)='combat' FROM structs.struct_lifecycle WHERE struct_id='5-99080020'`)
		if err := FinishDepotBlock(ctx, tx, b); err != nil {
			t.Fatal(err)
		}
	})
}

func TestFleetDepotVisitorAndDefenseLinks(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx, b := context.Background(), depotContext()
		apply := func(h Handler, raw string) {
			t.Helper()
			b.EventIndex++
			if err := h.Handle(ctx, tx, b, json.RawMessage(raw)); err != nil {
				t.Fatalf("%s: %v", h.CompositeKey(), err)
			}
		}
		check := func(sql string) {
			t.Helper()
			var ok bool
			if err := tx.QueryRow(ctx, sql).Scan(&ok); err != nil || !ok {
				t.Fatalf("%s: %v", sql, err)
			}
		}
		exec := func(sql string) {
			t.Helper()
			if _, err := tx.Exec(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		b.Height--
		apply(planetHandler{}, `{"id":"2-990833","locationListEnd":"9-4"}`)
		check(`SELECT location_list_end='9-4' AND location_list_count IS NULL AND location_list_extra IS NULL FROM structs.planet WHERE id='2-990833'`)
		apply(planetHandler{}, `{"id":"2-990833","locationListStart":"9-5","locationListLast":"9-6","locationListCount":"2","locationListExtra":"18446744073709551615"}`)
		check(`SELECT location_list_end='9-6' AND location_list_count=2 AND location_list_extra=18446744073709551615 FROM structs.planet WHERE id='2-990833'`)
		b.Height++
		apply(planetHandler{}, `{"id":"2-990833","locationListStart":"","locationListLast":"","locationListCount":"0","locationListExtra":"0"}`)
		check(`SELECT location_list_end='' AND location_list_count=0 AND location_list_extra=0 FROM structs.planet WHERE id='2-990833'`)

		exec(`INSERT INTO structs.struct(id,location_type,location_id)
            VALUES ('5-990831','fleet','9-990831'),('5-990832','planet','2-990833');
            INSERT INTO structs.fleet(id,location_id) VALUES ('9-990831','2-990833');
            INSERT INTO structs.struct_attribute(id,object_id,attribute_type,val)
            VALUES ('5-5-990831','5-990831','protectedStructIndex',990832)`)
		apply(structDefenderHandler{}, `{"defendingStructId":"5-990831","protectedStructId":"5-990832"}`)
		check(`SELECT in_range FROM view.struct_defender_v024 WHERE defending_struct_id='5-990831'`)
		exec(`UPDATE structs.fleet SET location_id='2-990834' WHERE id='9-990831'`)
		apply(structDefenderClearHandler{}, `{"defendingStructId":"5-990831","protectedStructId":"5-990830"}`)
		check(`SELECT NOT in_range AND NOT ready FROM view.struct_defender_v024 WHERE defending_struct_id='5-990831'`)
		check(`SELECT val=990832 FROM structs.struct_attribute WHERE id='5-5-990831'`)
		apply(structDefenderClearHandler{}, `{"defendingStructId":"5-990831","protectedStructId":"5-990832"}`)
		check(`SELECT NOT EXISTS(SELECT FROM structs.struct_attribute WHERE id='5-5-990831') AND
                     NOT EXISTS(SELECT FROM structs.struct_defender WHERE defending_struct_id='5-990831')`)
	})
}

func TestV024FleetDepotGuildCoverage(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx, b := context.Background(), depotContext()
		guild := func(id string) {
			t.Helper()
			handle(t, ctx, tx, guildHandler{}, b, mustJSON(t, map[string]any{
				"id": "0-" + id, "index": id, "owner": "1-" + id,
				"rankPurchaseBasePrice": "0", "rankPurchaseStepIncrease": "0", "rankPurchaseMinimumRank": "0", "joinByRankPurchaseEnabled": false,
			}))
		}
		b.Height--
		guild("990876")
		if len(b.Dirty.DepotIDs()) != 0 {
			t.Fatal("required a depot before v0.24")
		}
		b.Height++
		if err := FinishDepotBlock(ctx, tx, b); err == nil {
			t.Fatal("accepted missing migration events")
		}
		if err := db.ConfirmDepotSkips(ctx, tx, nil); err == nil {
			t.Fatal("guessed a migration exception")
		}
		const key = "FleetDepot/skipped/0-990876"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("data") != fmt.Sprintf("0x%X", key) {
				http.Error(w, "wrong key", 400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"response": map[string]any{
				"height": "4796000", "key": []byte(key), "value": []byte{1},
			}}})
		}))
		defer srv.Close()
		if err := db.ConfirmDepotSkips(ctx, tx, rpc.NewClient([]string{srv.URL}, time.Second, 1)); err != nil {
			t.Fatal(err)
		}
		if err := FinishDepotBlock(ctx, tx, b); err != nil {
			t.Fatal(err)
		}
		b.Height++
		guild("990876")
		if err := FinishDepotBlock(ctx, tx, b); err != nil {
			t.Fatal("updating skipped guild", err)
		}
		guild("990877")
		if err := FinishDepotBlock(ctx, tx, b); err == nil {
			t.Fatal("new guild without a depot passed custody check")
		}
	})
}
