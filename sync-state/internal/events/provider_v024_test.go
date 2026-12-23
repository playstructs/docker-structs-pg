package events

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protowire"

	"sync-state/internal/ibc"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

const (
	providerTestChain = "structstestnet-111"
	providerTestID    = "10-990670"
	// Computed independently by the v0.24 SDK auth.NewModuleAddress.
	providerTestCollateral = "structs14j8q4qwuv95awcd4s8v8fycprvclqqa28rn3xt"
	providerTestEarnings   = "structs1u0ktahdmc5422lxz2yqwh79g9y2075kfx7gw86"
)

func TestV024ProviderAccounting(t *testing.T) {
	for _, tc := range [][2]string{
		{"-1", ""}, {"+1", "2"}, {"1e10", ""}, {"NaN", ""}, {"1.0000000000000000001", ""},
		{"", "1.1"}, {"", "-1"}, {"", " 23 "},
	} {
		if _, _, err := providerAccounting(tc[0], tc[1]); err == nil {
			t.Fatalf("invalid amounts accepted %v", tc)
		}
	}
	if reserve, pending, err := providerAccounting("", ""); err != nil || reserve != "0" || pending != "0" {
		t.Fatal("empty accounting did not reset to zero")
	}
	ctx := context.Background()
	b := BlockContext{ChainID: providerTestChain, Height: protocol.V024TestnetHeight}
	if err := (providerHandler{}).Handle(ctx, nil, b, json.RawMessage(`{"id":"10-1"}`)); err == nil {
		t.Error("legacy snapshot accepted at H")
	}
	if err := (providerLedgerHandler{}).Handle(ctx, nil, b, json.RawMessage(`{"providerId":"10-1","collateralReserve":"","pendingEarnings":""}`)); err == nil {
		t.Error("missing hold treated as false")
	}
	b.Height--
	for _, h := range providerV024Handlers() {
		if err := h.Handle(ctx, nil, b, nil); err == nil {
			t.Fatalf("%s active before H", h.CompositeKey())
		}
	}
}

func recoveryWireField(field protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, field, protowire.BytesType), value)
}

func recoveryTestTx(ids ...string) string {
	var body []byte
	for _, id := range ids {
		msg := append(recoveryWireField(1, []byte("creator")), recoveryWireField(2, []byte(id))...)
		anyMsg := append(recoveryWireField(1, []byte(recoverAction)), recoveryWireField(2, msg)...)
		body = append(body, recoveryWireField(1, anyMsg)...)
	}
	return base64.StdEncoding.EncodeToString(recoveryWireField(1, body))
}

func TestV024RecoveryBody(t *testing.T) {
	repeated := func(last string) string {
		msg := append(recoveryWireField(2, []byte("10-1")), recoveryWireField(2, []byte(last))...)
		wrapped := append(recoveryWireField(1, []byte(recoverAction)), recoveryWireField(2, msg)...)
		return base64.StdEncoding.EncodeToString(recoveryWireField(1, recoveryWireField(1, wrapped)))
	}
	recovery := map[int]string{0: ""}
	if err := decodeRecoveryIDs(repeated("10-2"), recovery); err != nil || recovery[0] != "10-2" {
		t.Fatalf("wrong final recovery ID: %v err=%v", recovery, err)
	}
	ids := map[int]string{1: ""}
	if err := decodeRecoveryIDs(recoveryTestTx("10-1", "10-2"), ids); err != nil || ids[1] != "10-2" {
		t.Fatalf("ids=%v err=%v", ids, err)
	}
	for _, invalid := range []string{"?", "", "CgH/", recoveryTestTx(""), repeated(""), recoveryTestTx("10-1")[:8],
		base64.StdEncoding.EncodeToString([]byte{0x0a, 0xff, 0xff, 0xff, 0xff, 0x0f}),
		base64.StdEncoding.EncodeToString(recoveryWireField(1, recoveryWireField(1, recoveryWireField(1, []byte("other"))))),
	} {
		if err := decodeRecoveryIDs(invalid, map[int]string{0: ""}); err == nil {
			t.Errorf("accepted malformed recovery body %q", invalid)
		}
	}
	if err := decodeRecoveryIDs(recoveryTestTx("10-1"), map[int]string{1000000000: ""}); err == nil {
		t.Fatal("out of range index accepted")
	}
}

func TestV024ProviderIntegration(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx := context.Background()
		b := bctx()
		b.ChainID, b.Height = providerTestChain, protocol.V024TestnetHeight-1
		check := func(sql string) {
			t.Helper()
			var ok bool
			err := tx.QueryRow(ctx, sql, providerTestID).Scan(&ok)
			if err != nil || !ok {
				t.Fatalf("provider assertion failed: %s err=%v", sql, err)
			}
		}
		apply := func(h Handler, data any) {
			t.Helper()
			if err := h.Handle(ctx, tx, b, mustJSON(t, data)); err != nil {
				t.Fatalf("%s: %v", h.CompositeKey(), err)
			}
			b.EventIndex++
		}
		p := map[string]any{
			"id": providerTestID, "index": "990670", "owner": "1-990670", "substationId": "4-990670",
			"rate": map[string]any{"amount": "10", "denom": "ualpha"}, "capacityMinimum": "1",
			"capacityMaximum": "18446744073709551615", "accessPolicy": "openMarket",
		}
		apply(providerHandler{}, p)
		check(`SELECT rate_capacity=1 AND NOT closing AND collateral_reserve IS NULL
			AND pending_earnings IS NULL AND NOT reserve_set_aside FROM structs.provider WHERE id=$1`)
		b.Height++
		p["rateCapacity"], p["closing"], p["reserveSetAside"] = "0", false, false
		p["collateralReserve"], p["pendingEarnings"] = "", ""
		apply(providerHandler{}, p)
		check(`SELECT rate_capacity=1 AND collateral_reserve=0 AND pending_earnings=0 FROM structs.provider WHERE id=$1`)
		p["rateCapacity"], p["closing"] = "4", true
		b.TxIndex, b.MsgIndex, b.EventIndex = 0, 0, 0
		apply(providerHandler{}, p)
		ledger := map[string]any{"providerId": providerTestID, "collateralReserve": "12345678901234567890.000000000000000001",
			"pendingEarnings": "18446744073709551616", "reserveSetAside": true}
		apply(providerLedgerHandler{}, ledger)
		check(`SELECT rate_capacity=4 AND closing AND reserve_set_aside AND rate_amount=10
			AND collateral_reserve=12345678901234567890.000000000000000001 AND pending_earnings=18446744073709551616
			FROM structs.provider WHERE id=$1`)
		check(`SELECT NOT EXISTS(SELECT FROM structs.provider_offer WHERE id=$1)`)
		ledger["collateralReserve"], ledger["pendingEarnings"], ledger["reserveSetAside"] = "", "", false
		apply(providerLedgerHandler{}, ledger)
		check(`SELECT rate_capacity=4 AND closing AND NOT reserve_set_aside AND collateral_reserve=0
			AND pending_earnings=0 FROM structs.provider WHERE id=$1`)
		p["closing"] = false
		apply(providerHandler{}, p)
		check(`SELECT rate_per_mw=2.5 AND access_policy='openMarket' FROM structs.provider_offer WHERE id=$1`)
		p["accessPolicy"] = "closedMarket"
		apply(providerHandler{}, p)
		check(`SELECT NOT EXISTS(SELECT FROM structs.provider_offer WHERE id=$1)`)
		p["accessPolicy"] = "guildMarket"
		apply(providerHandler{}, p)
		check(`SELECT rate_per_mw=2.5 AND access_policy='guildMarket' FROM structs.provider_offer WHERE id=$1`)
		if err := (providerLedgerHandler{}).Handle(ctx, tx, b, json.RawMessage(
			`{"providerId":"10-990671","collateralReserve":"","pendingEarnings":"","reserveSetAside":false}`)); err == nil {
			t.Fatal("missing provider accepted")
		}
		sweep := map[string]any{"providerId": providerTestID, "source": providerTestCollateral, "destination": "vault", "operation": "delete"}
		deletePos := b
		apply(sweepIncompleteHandler{}, sweep)
		sweep["source"] = providerTestEarnings
		apply(sweepIncompleteHandler{}, sweep)
		apply(deleteHandler{}, map[string]any{"objectId": providerTestID})
		check(`SELECT NOT EXISTS(SELECT FROM structs.provider WHERE id=$1)`)
		check(`SELECT count(*)=2 FROM structs.sweep_incomplete WHERE provider_id=$1`)
		check(`SELECT owner_id='1-990670' AND rate_denom='ualpha'
			AND collateral_address='structs14j8q4qwuv95awcd4s8v8fycprvclqqa28rn3xt'
			AND earnings_address='structs1u0ktahdmc5422lxz2yqwh79g9y2075kfx7gw86'
			FROM structs.provider_recovery WHERE provider_id=$1`)

		b.Height++
		b.TxIndex, b.MsgIndex, b.EventIndex = 0, 0, 1
		sweep["operation"] = "recover"
		apply(sweepIncompleteHandler{}, sweep)
		result := rpc.TxResult{Events: []rpc.Event{{Type: "message", Attributes: []rpc.Attribute{
			{Key: "action", Value: recoverAction}, {Key: "msg_index", Value: "0"},
		}}}}
		settle := func() {
			t.Helper()
			if err := ProjectV024Settlements(ctx, tx, b, []string{recoveryTestTx(providerTestID)}, []rpc.TxResult{result}, ibc.Matches{}); err != nil {
				t.Fatal(err)
			}
		}
		settle()
		check(`SELECT EXISTS(SELECT FROM structs.provider_recovery WHERE provider_id=$1)`)
		b.Height++
		result.Code = 1
		settle()
		check(`SELECT EXISTS(SELECT FROM structs.provider_recovery WHERE provider_id=$1)`)
		result.Code = 0
		settle()
		settle()
		b = deletePos
		sweep["operation"], sweep["source"] = "delete", providerTestCollateral
		apply(sweepIncompleteHandler{}, sweep)
		check(`SELECT NOT EXISTS(SELECT FROM structs.provider_recovery WHERE provider_id=$1)`)
		check(`SELECT count(*)=3 FROM structs.sweep_incomplete WHERE provider_id=$1`)
	})
}
