package bank

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"sync-state/internal/buffers"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func tradeReceipt(kind, payer, payee, price, quantity, total string) rpc.Event {
	detail := fmt.Sprintf(`{"typeId":"2","quantity":"%s","payment":{"payerId":"%s","payeeId":"%s","payerAddress":"%s","payeeAddress":"%s","denom":"uguild.0-4","unitPrice":"%s","total":"%s"}}`,
		quantity, payer, payee, protocol.VaultAddress(payer), protocol.VaultAddress(payee), price, total)
	return rpc.Event{Type: "structs.structs.EventFleetDepot" + kind, Attributes: []rpc.Attribute{
		{Key: "eventFleetDepot" + kind + "Detail", Value: detail},
	}}
}

func tradeAction(kind string) rpc.Event {
	action := "/structs.structs.MsgFleetDepotBuy"
	if kind == "ShipOut" {
		action = "/structs.structs.MsgFleetDepotSell"
	}
	return rpc.Event{Type: "message", Attributes: []rpc.Attribute{{Key: "action", Value: action}}}
}

func TestDepotTradeExchangesShipsForTokensAtOriginalPositions(t *testing.T) {
	const h = protocol.V024TestnetHeight
	const chain = protocol.TestnetChainID
	const max = "18446744073709551615"
	for _, tc := range []struct {
		kind, payer, payee, price, quantity, total string
		height                                     int64
	}{
		{"ShipIn", "1-8", "12-4", max, "1", max, h},
		{"ShipOut", "12-4", "1-8", "26", "1", "26", h + 1},
		{"Import", "12-9", "12-4", "33", "3", "99", h + 2},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			from, to := protocol.VaultAddress(tc.payer), protocol.VaultAddress(tc.payee)
			transfer := transferEventTest(from, to, tc.total+"uguild.0-4")
			receipt := tradeReceipt(tc.kind, tc.payer, tc.payee, tc.price, tc.quantity, tc.total)
			shipDenom := "struct-2"
			if tc.kind == "Import" {
				receipt.Attributes[0].Value = strings.Replace(receipt.Attributes[0].Value, `"typeId":"2"`, `"typeId":13`, 1)
				shipDenom = "struct-13"
			}
			txs := []rpc.TxResult{{}, {Events: []rpc.Event{
				withMessage(tradeAction(tc.kind), "2"), withMessage(transfer, "2"), {Type: "coin_received"}, withMessage(receipt, "2"),
			}}}
			buf := buffers.New()
			if err := ProcessBlock(buf, tc.height, fixedTime(), chain, nil, txs); err != nil {
				t.Fatal(err)
			}
			debit := buffers.LedgerRow{
				ChainID: chain, BlockHeight: tc.height, Time: fixedTime(), TxIndex: 1, MsgIndex: -1,
				EventIndex: buffers.EncodeLedgerEventIndex(1, 0), Address: from, Counterparty: to,
				Action: "purchase", Direction: "debit", AmountP: tc.total, Denom: "uguild.0-4",
			}
			credit := debit
			credit.Address, credit.Counterparty = to, from
			credit.EventIndex, credit.Action, credit.Direction = buffers.EncodeLedgerEventIndex(1, 1), "sale", "credit"
			shipSale := buffers.LedgerRow{
				ChainID: chain, BlockHeight: tc.height, Time: fixedTime(), TxIndex: 1, MsgIndex: 2,
				EventIndex: buffers.EncodeLedgerEventIndex(3, 0), Address: to, Counterparty: from,
				Action: "sale", Direction: "debit", AmountP: tc.quantity, Denom: shipDenom,
			}
			shipPurchase := shipSale
			shipPurchase.Address, shipPurchase.Counterparty = from, to
			shipPurchase.EventIndex, shipPurchase.Action, shipPurchase.Direction = buffers.EncodeLedgerEventIndex(3, 1), "purchase", "credit"
			if !slices.Equal(buf.Ledger, []buffers.LedgerRow{debit, credit, shipSale, shipPurchase}) {
				t.Fatalf("unexpected trade legs: %+v", buf.Ledger)
			}
			replay := buffers.New()
			if err := ProcessBuffer(replay, fixedTime(), chain, Capture(tc.height, nil, txs)); err != nil || !slices.Equal(buf.Ledger, replay.Ledger) {
				t.Fatalf("capture changed trade: %+v, %v", replay.Ledger, err)
			}
		})
	}
}

func TestDepotTradeScopeAndActivation(t *testing.T) {
	const h = protocol.V024TestnetHeight
	const chain = protocol.TestnetChainID
	transfer := transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "7uguild.0-4")
	receipt := tradeReceipt("ShipIn", "1-8", "12-4", "7", "1", "7")
	treasury := treasuryTestReceipt("withdraw", protocol.VaultAddress("12-4"), protocol.VaultAddress("0-4"), "7uguild.0-4")
	txs := []rpc.TxResult{
		{Code: 1, Events: []rpc.Event{tradeAction("ShipIn"), transfer, receipt}},
		{Events: []rpc.Event{transfer}},
		{Events: []rpc.Event{
			withMessage(depotTestCommand(vaultSendAction), "0"), withMessage(transferEventTest(protocol.VaultAddress("12-4"), protocol.VaultAddress("0-4"), "7uguild.0-4"), "0"), withMessage(treasury, "0"),
			withMessage(tradeAction("ShipIn"), "1"), withMessage(transfer, "1"), withMessage(receipt, "1"),
			withMessage(transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "4ualpha,9uguild.0-4"), "1"),
			tradeAction("ShipIn"), receipt, transfer, // all three lack message metadata
		}},
	}
	for _, tc := range []struct {
		height  int64
		network string
		trades  bool
	}{{h - 1, chain, false}, {h, "other", false}, {h, chain, true}} {
		buf := buffers.New()
		captured := Capture(tc.height, []rpc.Event{transfer}, txs)
		if err := ProcessBuffer(buf, fixedTime(), tc.network, captured); err != nil {
			t.Fatal(err)
		}
		var money, ships []buffers.LedgerRow
		for _, row := range buf.Ledger {
			if strings.HasPrefix(row.Denom, "struct-") {
				ships = append(ships, row)
			} else {
				money = append(money, row)
			}
		}
		if len(money) != 16 || (tc.trades && len(ships) != 4) || (!tc.trades && len(ships) != 0) {
			t.Fatalf("transfer legs lost or duplicated: %+v", buf.Ledger)
		}
		if tc.trades && (ships[0].MsgIndex != 1 || ships[2].MsgIndex != -1 ||
			ships[2].EventIndex != buffers.EncodeLedgerEventIndex(8, 0) || ships[2].TxIndex != 2) {
			t.Fatalf("incorrect shipment coordinates: %+v", ships)
		}
		for i := 0; i < len(money); i += 2 {
			debit, credit := "sent", "received"
			if tc.trades && (i == 8 || i == 14) {
				debit, credit = "purchase", "sale"
			}
			if money[i].Action != debit || money[i+1].Action != credit {
				t.Fatalf("cross-scope trade at %s/%d, pair %d: %+v", tc.network, tc.height, i/2, money[i:i+2])
			}
		}
	}
}

func TestDepotTradeRequiresCompleteMessages(t *testing.T) {
	transfer := transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "7uguild.0-4")
	receipt := tradeReceipt("ShipIn", "1-8", "12-4", "7", "1", "7")
	buy, sell := tradeAction("ShipIn"), tradeAction("ShipOut")
	for name, events := range map[string][]rpc.Event{
		"missing buy receipt":  {buy, transfer},
		"missing sell receipt": {sell},
		"missing action":       {transfer, receipt},
		"wrong action":         {sell, receipt, transfer},
		"two actions":          {buy, buy, receipt, transfer},
		"incomplete second message": {
			withMessage(buy, "0"), withMessage(transfer, "0"), withMessage(receipt, "0"),
			withMessage(buy, "1"), withMessage(transfer, "1"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				height  int64
				code    int
				invalid bool
			}{
				{protocol.V024TestnetHeight - 1, 0, false},
				{protocol.V024TestnetHeight, 1, false},
				{protocol.V024TestnetHeight + 1, 0, true},
			} {
				buf := buffers.New()
				captured := Capture(tc.height, nil, []rpc.TxResult{{Code: tc.code, Events: events}})
				err := ProcessBuffer(buf, fixedTime(), protocol.TestnetChainID, captured)
				if (err != nil) != tc.invalid || tc.invalid && len(buf.Ledger) != 0 {
					t.Fatalf("height=%d code=%d: %+v %v", tc.height, tc.code, buf.Ledger, err)
				}
			}
		})
	}
}

func TestDepotTradeIdenticalPayments(t *testing.T) {
	transfer := transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "7uguild.0-4")
	first := tradeReceipt("ShipIn", "1-8", "12-4", "7", "1", "7")
	second := tradeReceipt("ShipIn", "1-8", "12-4", "7", "1", "7")
	second.Attributes[0].Value = strings.Replace(second.Attributes[0].Value, `"typeId":"2"`, `"typeId":"3"`, 1)
	txs := []rpc.TxResult{{Events: []rpc.Event{
		withMessage(tradeAction("ShipIn"), "0"), withMessage(transfer, "0"), withMessage(first, "0"),
		withMessage(tradeAction("ShipIn"), "1"), withMessage(second, "1"), {Type: "coin_received"}, withMessage(transfer, "1"),
	}}}
	block, err := MatchBlock(protocol.TestnetChainID, protocol.V024TestnetHeight, nil, txs)
	if err != nil {
		t.Fatal(err)
	}
	buf := buffers.New()
	if err := block.Process(buf, fixedTime()); err != nil || len(buf.Ledger) != 8 {
		t.Fatalf("ledger %+v, %v", buf.Ledger, err)
	}
	for receipt, payment := range map[int]int{2: 1, 4: 6} {
		got := block.DepotPaymentIndex(receipt)
		if got == nil || *got != payment || block.DepotPaymentIndex(payment) != nil {
			t.Fatalf("receipt %d: expected bank event %d", receipt, payment)
		}
	}
	if buf.Ledger[0].MsgIndex != -1 || buf.Ledger[6].MsgIndex != -1 ||
		buf.Ledger[2].Denom != "struct-2" || buf.Ledger[4].Denom != "struct-3" {
		t.Fatalf("lost payment or shipment identity: %+v", buf.Ledger)
	}
}

func TestDepotTradeRejectsAmbiguousOrMalformedEvidence(t *testing.T) {
	transfer := transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "7uguild.0-4")
	receipt := tradeReceipt("ShipIn", "1-8", "12-4", "7", "1", "7")
	duplicate := receipt
	duplicate.Attributes = append(duplicate.Attributes, receipt.Attributes[0])
	duplicateSender := transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "7uguild.0-4")
	duplicateSender.Attributes = append(duplicateSender.Attributes, rpc.Attribute{Key: "sender", Value: "extra"})
	noPayment := rpc.Event{Type: receipt.Type, Attributes: []rpc.Attribute{{Key: receipt.Attributes[0].Key, Value: `{"typeId":"2","quantity":"1"}`}}}
	badType := func(field string) rpc.Event {
		ev := tradeReceipt("ShipIn", "1-8", "12-4", "7", "1", "7")
		ev.Attributes[0].Value = strings.Replace(ev.Attributes[0].Value, `"typeId":"2",`, field, 1)
		return ev
	}
	for name, events := range map[string][]rpc.Event{
		"duplicate transfers": {transfer, transfer, receipt},
		"duplicate receipts":  {transfer, receipt, receipt},
		"duplicate details":   {transfer, duplicate},
		"duplicate sender":    {receipt, duplicateSender},
		"missing payment":     {transfer, noPayment},
		"missing type":        {transfer, badType("")},
		"invalid low type":    {transfer, badType(`"typeId":"1",`)},
		"invalid high type":   {transfer, badType(`"typeId":14,`)},
		"fractional type":     {transfer, badType(`"typeId":2.5,`)},
		"wrong message":       {withMessage(transfer, "0"), withMessage(receipt, "1")},
		"missing message":     {transfer, withMessage(receipt, "0")},
		"reversed parties":    {transferEventTest(protocol.VaultAddress("12-4"), protocol.VaultAddress("1-8"), "7uguild.0-4"), receipt},
		"wrong denom":         {transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "7uguild.0-5"), receipt},
		"wrong total":         {transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "6uguild.0-4"), receipt},
		"multiple coins":      {transferEventTest(protocol.VaultAddress("1-8"), protocol.VaultAddress("12-4"), "1ualpha,7uguild.0-4"), receipt},
		"invalid roles":       {transfer, tradeReceipt("ShipOut", "1-8", "12-4", "7", "1", "7")},
		"invalid total":       {transfer, tradeReceipt("ShipIn", "1-8", "12-4", "8", "1", "7")},
		"zero quantity":       {transfer, tradeReceipt("ShipIn", "1-8", "12-4", "7", "0", "7")},
		"overflow":            {transferEventTest(protocol.VaultAddress("12-8"), protocol.VaultAddress("12-4"), "2uguild.0-4"), tradeReceipt("Import", "12-8", "12-4", "9223372036854775809", "2", "2")},
	} {
		t.Run(name, func(t *testing.T) {
			buf := buffers.New()
			action := tradeAction("ShipIn")
			if name == "invalid roles" {
				action = tradeAction("ShipOut")
			}
			events = append([]rpc.Event{action}, events...)
			if err := ProcessBlock(buf, protocol.V024TestnetHeight, fixedTime(), protocol.TestnetChainID, nil, []rpc.TxResult{{Events: events}}); err == nil || len(buf.Ledger) != 0 {
				t.Fatalf("unverified trade accepted: %+v, %v", buf.Ledger, err)
			}
		})
	}
	txs := []rpc.TxResult{{Events: []rpc.Event{transfer}}, {Events: []rpc.Event{tradeAction("ShipIn"), receipt}}}
	if err := ProcessBlock(buffers.New(), protocol.V024TestnetHeight, fixedTime(), protocol.TestnetChainID, nil, txs); err == nil {
		t.Fatal("used a payment from another transaction")
	}
}

func depotTestCommand(name string) rpc.Event {
	return rpc.Event{Type: "message", Attributes: []rpc.Attribute{{Key: "action", Value: name}}}
}

func treasuryTestReceipt(direction, from, to, amount string) rpc.Event {
	raw := fmt.Sprintf(`{"direction":"%s","payerAddress":"%s","payeeAddress":"%s","amount":"%s"}`, direction, from, to, amount)
	return rpc.Event{Type: "structs.structs.EventFleetDepotTreasury", Attributes: []rpc.Attribute{{Key: "eventFleetDepotTreasuryDetail", Value: raw}}}
}

func TestV024DepotCommandEvidence(t *testing.T) {
	const h = protocol.V024TestnetHeight
	for _, tc := range []struct{ action, kind, reason string }{
		{depotSabotageAction, "Sabotage", ""}, {depotListingAction, "Listing", ""}, {depotCreateAction, "", ""},
		{depotConnectAction, "Connection", "move"}, {depotDisconnectAction, "Connection", "eject"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			action := depotTestCommand(tc.action)
			receipt := rpc.Event{Type: "structs.structs.EventFleetDepot" + tc.kind, Attributes: []rpc.Attribute{
				{Key: "eventFleetDepot" + tc.kind + "Detail", Value: `{"reason":"` + tc.reason + `"}`}}}
			for _, c := range []struct {
				height int64
				code   int
				events []rpc.Event
				ok     bool
			}{
				{h - 1, 0, []rpc.Event{action}, true},
				{h, 1, []rpc.Event{action}, true},
				{h, 0, []rpc.Event{action}, false},
				{h + 1, 0, []rpc.Event{action, receipt}, true},
				{h, 0, []rpc.Event{action, receipt, receipt}, false},
				{h, 0, []rpc.Event{withMessage(action, "0"), withMessage(receipt, "1")}, false},
			} {
				_, err := MatchBlock(protocol.TestnetChainID, c.height, nil, []rpc.TxResult{{Code: c.code, Events: c.events}})
				if (err == nil) != c.ok {
					t.Fatalf("height=%d events=%+v: %v", c.height, c.events, err)
				}
			}
		})
	}
}

func TestV024DepotTreasuryEvidence(t *testing.T) {
	const coins = "41ualpha,22uguild.0-4"
	const h = protocol.V024TestnetHeight
	action := depotTestCommand(vaultSendAction)
	transfer := transferEventTest("d", "g", coins)
	receipt := treasuryTestReceipt("withdraw", "d", "g", coins)
	for name, events := range map[string][]rpc.Event{
		"missing":            {action, receipt},
		"duplicate":          {action, transfer, transfer, receipt},
		"wrong leg":          {action, transferEventTest("g", "d", coins), receipt},
		"incomplete":         {action, transferEventTest("d", "g", "41ualpha"), receipt},
		"wrong message":      {withMessage(action, "1"), withMessage(transfer, "0"), withMessage(receipt, "1")},
		"fund foreign denom": {action, transfer, treasuryTestReceipt("fund", "d", "g", coins)},
		"receipt only":       {receipt},
	} {
		t.Run(name, func(t *testing.T) {
			buf := buffers.New()
			err := ProcessBlock(buf, h, fixedTime(), protocol.TestnetChainID, nil, []rpc.TxResult{{Events: events}})
			if err == nil || len(buf.Ledger) > 0 {
				t.Fatalf("accepted invalid treasury: %v, %+v", err, buf.Ledger)
			}
		})
	}
	buf := buffers.New()
	if err := ProcessBlock(buf, h, fixedTime(), protocol.TestnetChainID, nil, []rpc.TxResult{{Events: []rpc.Event{action, transfer, receipt}}}); err != nil {
		t.Fatal(err)
	}
	if len(buf.Ledger) != 4 || buf.Ledger[0].Action != "sent" || buf.Ledger[1].Action != "received" || buf.Ledger[2].Action != "sent" || buf.Ledger[3].Action != "received" {
		t.Fatalf("treasury changed bank ledger: %+v", buf.Ledger)
	}
}

func TestV024DepotTradeForgedVault(t *testing.T) {
	for _, tc := range []struct{ kind, payer, payee string }{
		{"ShipIn", "1-8", "12-4"}, {"ShipOut", "12-4", "1-8"}, {"Import", "12-9", "12-4"},
	} {
		for _, id := range []string{tc.payer, tc.payee} {
			t.Run(tc.kind+"/"+id, func(t *testing.T) {
				receipt := tradeReceipt(tc.kind, tc.payer, tc.payee, "7", "1", "7")
				wrong := protocol.VaultAddress("12-88")
				receipt.Attributes[0].Value = strings.Replace(receipt.Attributes[0].Value, protocol.VaultAddress(id), wrong, 1)
				from, to := protocol.VaultAddress(tc.payer), protocol.VaultAddress(tc.payee)
				if id == tc.payer {
					from = wrong
				} else {
					to = wrong
				}
				txs := []rpc.TxResult{{Events: []rpc.Event{
					withMessage(tradeAction(tc.kind), "0"), withMessage(transferEventTest(from, to, "7uguild.0-4"), "0"), withMessage(receipt, "0"),
				}}}
				buf := buffers.New()
				if err := ProcessBlock(buf, protocol.V024TestnetHeight, fixedTime(), protocol.TestnetChainID, nil, txs); err == nil || len(buf.Ledger) != 0 {
					t.Fatalf("bank transfer corroborated the wrong vault for %s: %+v, %v", id, buf.Ledger, err)
				}
			})
		}
	}
}
