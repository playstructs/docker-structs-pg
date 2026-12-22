package bank

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/buffers"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func TestV024EmptyAddressMigration(t *testing.T) {
	const chain = "structstestnet-111"
	const h = protocol.V024TestnetHeight
	// auth.NewModuleAddress("structs"), encoded by the v0.24 SDK.
	const module = "structs1rwfvu2k78ajl5nljj8hfl79zmm0l96xyqw0tc9"
	burn := func(burner, amount string) rpc.Event {
		return rpc.Event{Type: "burn", Attributes: []rpc.Attribute{
			{Key: "burner", Value: burner}, {Key: "amount", Value: amount},
		}}
	}
	collect := transferEventTest("", module, "1000000ualpha")
	destroy := burn(module, "1000000ualpha")
	finalize := []rpc.Event{
		{Type: "coin_spent"}, collect, {Type: "message"}, destroy,
		transferEventTest("", module, "18446744073709551616ibc/ABC"),
		burn(module, "18446744073709551616ibc/ABC"),
	}
	// An unrelated ordinary burn in H remains independent.
	txs := []rpc.TxResult{{Events: []rpc.Event{destroy}}}
	buf := buffers.New()
	if err := ProcessBlock(buf, h, time.Time{}, chain, finalize, txs); err != nil {
		t.Fatal(err)
	}
	if len(buf.Ledger) != 7 {
		t.Fatalf("expected two triples plus one normal burn, got %+v", buf.Ledger)
	}
	for i, denom := range []string{"ualpha", "ibc/ABC"} {
		legs := buf.Ledger[3*i : 3*i+3]
		if legs[0].Address != "" || legs[0].Direction != "debit" || legs[0].Counterparty != module ||
			legs[1].Address != module || legs[1].Direction != "credit" || legs[1].Action != "received" ||
			legs[2].Address != module || legs[2].Direction != "debit" || legs[2].Action != "burned" {
			t.Fatalf("incorrect migration legs: %+v", legs)
		}
		for _, leg := range legs {
			if leg.Denom != denom || leg.AmountP != legs[0].AmountP || leg.TxIndex != -1 {
				t.Fatalf("mismatched migration legs: %+v", legs)
			}
		}
	}
	replay := buffers.New()
	if err := ProcessBlock(replay, h, time.Time{}, chain, finalize, txs); err != nil || !reflect.DeepEqual(buf.Ledger, replay.Ledger) {
		t.Fatalf("unstable replay: %v", err)
	}
	if err := ProcessBlock(buffers.New(), h, time.Time{}, chain, nil, nil); err != nil {
		t.Fatalf("empty migration: %v", err)
	}
	begin := transferEventTest("", module, "1000000ualpha")
	begin.Attributes = append(begin.Attributes, rpc.Attribute{Key: "mode", Value: "BeginBlock"})
	noSender := rpc.Event{Type: "transfer", Attributes: []rpc.Attribute{
		{Key: "recipient", Value: module}, {Key: "amount", Value: "1000000ualpha"},
	}}
	for _, tc := range []struct {
		name, network string
		height        int64
		events        []rpc.Event
	}{
		{"old", chain, h - 1, finalize}, {"next", chain, h + 1, finalize}, {"other", "other", h, finalize},
		{"missing sender", chain, h, []rpc.Event{noSender, destroy}},
		{"wrong phase", chain, h, []rpc.Event{begin, destroy}},
		{"missing burn", chain, h, []rpc.Event{collect}},
		{"burn before transfer", chain, h, []rpc.Event{destroy, collect}},
		{"wrong burner", chain, h, []rpc.Event{collect, burn("other", "1000000ualpha")}},
		{"wrong recipient", chain, h, []rpc.Event{transferEventTest("", "other", "1000000ualpha"), destroy}},
		{"wrong amount", chain, h, []rpc.Event{collect, burn(module, "1ualpha")}},
		{"wrong denomination", chain, h, []rpc.Event{collect, burn(module, "1000000ibc/ABC")}},
		{"duplicate burn", chain, h, []rpc.Event{collect, destroy, destroy}},
		{"duplicate denomination", chain, h, []rpc.Event{collect, destroy, collect, destroy}},
		{"new empty recipient", chain, h, []rpc.Event{transferEventTest("sender", "", "1ualpha")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ProcessBlock(buffers.New(), tc.height, time.Time{}, tc.network, tc.events, nil); err == nil {
				t.Error("accepted unverified empty-address movement")
			}
		})
	}
	if err := ProcessBlock(buffers.New(), h, time.Time{}, chain, nil, []rpc.TxResult{{Events: finalize}}); err == nil {
		t.Error("accepted a transaction as a migration")
	}
}

func TestV024EmptyAddressLedgerIntegration(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx := context.Background()
		const h = protocol.V024TestnetHeight
		module := protocol.ModuleAddress("structs")
		for _, height := range []int64{h - 1, h, h} {
			var events []rpc.Event
			for _, amount := range []string{"4ualpha", "18446744073709551616ibc/ABC"} {
				if height < h {
					events = append(events, transferEvent("legacy-sender", "", amount))
					continue
				}
				events = append(events, transferEvent("", module, amount), rpc.Event{Type: "burn", Attributes: []rpc.Attribute{
					{Key: "burner", Value: module}, {Key: "amount", Value: amount},
				}})
			}
			buf := buffers.New()
			if err := ProcessBlock(buf, height, fixedTime().Add(time.Duration(height-h)*time.Second), "structstestnet-111", events, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := buf.Flush(ctx, tx); err != nil {
				t.Fatal(err)
			}
		}
		var ok bool
		err := tx.QueryRow(ctx, `WITH totals AS (
			SELECT denom, count(*) AS legs,
				sum(CASE WHEN direction='credit' THEN amount_p ELSE -amount_p END) FILTER (WHERE address='') AS empty_balance,
				sum(CASE WHEN direction='credit' THEN amount_p ELSE -amount_p END) FILTER (WHERE address=$1) AS module_delta,
				sum(amount_p) FILTER (WHERE action='burned') AS burned
			FROM structs.ledger WHERE chain_id='structstestnet-111' AND block_height BETWEEN $2-1 AND $2
				AND time BETWEEN $3::timestamptz - interval '1 second' AND $3
			GROUP BY denom)
			SELECT count(*)=2 AND bool_and(legs=5 AND empty_balance=0 AND module_delta=0)
				AND bool_or(denom='ualpha' AND burned=4)
				AND bool_or(denom='ibc/ABC' AND burned=18446744073709551616)
			FROM totals`, module, h, fixedTime()).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("empty-address ledger mismatch: %v", err)
		}
	})
}
