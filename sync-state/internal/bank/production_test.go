package bank

import (
	"fmt"
	"testing"

	"sync-state/internal/buffers"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func TestV024RefinementBankEvidence(t *testing.T) {
	const amount = "1000000ualpha"
	module, vault := protocol.ModuleAddress("structs"), protocol.VaultAddress("1-8")
	mint := rpc.Event{Type: "coinbase", Attributes: []rpc.Attribute{{Key: "minter", Value: module}, {Key: "amount", Value: amount}}}
	transfer := transferEventTest(module, vault, amount)
	refine := func(id, address string) rpc.Event {
		raw := fmt.Sprintf(`{"playerId":"%s","primaryAddress":"primary","amount":"1","vaultAddress":"%s"}`, id, address)
		return rpc.Event{Type: "structs.structs.EventAlphaRefine", Attributes: []rpc.Attribute{{Key: "eventAlphaRefineDetail", Value: raw}}}
	}
	process := func(height int64, txs ...rpc.TxResult) (*buffers.Buffer, error) {
		buf := buffers.New()
		err := ProcessBlock(buf, height, fixedTime(), protocol.TestnetChainID, nil, txs)
		return buf, err
	}
	const h = protocol.V024TestnetHeight
	m, send, credit := withMessage(mint, "0"), withMessage(transfer, "0"), withMessage(refine("1-8", vault), "0")
	buf, err := process(h, rpc.TxResult{Events: []rpc.Event{m, send, credit}})
	if err != nil {
		t.Fatal(err)
	}
	if len(buf.Ledger) != 2 || buf.Ledger[0].Action != "minted" || buf.Ledger[0].Address != module || buf.Ledger[1].Direction != "debit" || buf.Ledger[1].Address != module || buf.Ledger[1].Counterparty != vault {
		t.Fatalf("bank should only mint and send, typed refinement credits the vault: %+v", buf.Ledger)
	}
	independentMint := withMessage(rpc.Event{Type: "coinbase", Attributes: []rpc.Attribute{{Key: "minter", Value: "independent"}, {Key: "amount", Value: amount}}}, "0")
	independentSend := withMessage(transferEventTest("independent", vault, amount), "0")
	buf, err = process(h, rpc.TxResult{Events: []rpc.Event{m, send, credit, independentMint, independentSend}})
	if err != nil || len(buf.Ledger) != 5 || buf.Ledger[4].Address != vault || buf.Ledger[4].Direction != "credit" {
		t.Fatalf("unrelated mint lost its recipient: %+v, %v", buf.Ledger, err)
	}
	other := protocol.VaultAddress("1-9")
	for name, events := range map[string][]rpc.Event{
		"missing mint":      {send, credit},
		"missing transfer":  {m, credit},
		"no bank":           {credit},
		"late transfer":     {m, credit, send},
		"early transfer":    {send, m, credit},
		"wrong recipient":   {m, withMessage(transferEventTest(module, other, amount), "0"), credit},
		"wrong amount":      {m, withMessage(transferEventTest(module, vault, "999999ualpha"), "0"), credit},
		"wrong sender":      {m, withMessage(transferEventTest(other, vault, amount), "0"), credit},
		"forged vault":      {m, send, withMessage(refine("1-9", vault), "0")},
		"different message": {withMessage(mint, "1"), send, credit},
		"missing ordinal":   {mint, transfer, refine("1-8", vault)},
		"duplicate mint":    {m, m, send, credit},
		"trailing mint":     {m, send, credit, m},
		"duplicate send":    {m, send, send, credit},
		"duplicate result":  {m, send, credit, credit},
		"double payment":    {m, send, credit, m, send, credit},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := process(h, rpc.TxResult{Events: events}); err == nil {
				t.Fatal("invalid refinement accepted")
			}
		})
	}
	if _, err := process(h, rpc.TxResult{Events: []rpc.Event{m}}, rpc.TxResult{Events: []rpc.Event{send, credit}}); err == nil {
		t.Fatal("mint in a different transaction accepted")
	}
	if _, err := process(h, rpc.TxResult{Code: 1, Events: []rpc.Event{credit}}); err != nil {
		t.Fatalf("failed refinement required bank evidence: %v", err)
	}
	if _, err := process(h-1, rpc.TxResult{Events: []rpc.Event{credit}}); err != nil {
		t.Fatalf("legacy receipts were blocked: %v", err)
	}
	buf, err = process(h, rpc.TxResult{Events: []rpc.Event{m, send, credit, m, withMessage(transferEventTest(module, other, amount), "0"), withMessage(refine("1-9", other), "0")}})
	if err != nil || len(buf.Ledger) != 4 {
		t.Fatalf("independent payouts in one message: %+v, %v", buf.Ledger, err)
	}
}
