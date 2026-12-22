package events

import (
	"context"
	"testing"

	"sync-state/internal/payload"
	"sync-state/internal/protocol"
)

func TestV024ProductionPayout(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		kind          uint32
		handler       Handler
		denom, amount string
	}{
		{1, oreMineHandler{}, "ore", "1"}, {2, alphaRefineHandler{}, "ualpha", "1000000"},
	} {
		t.Run(tc.denom, func(t *testing.T) {
			const player = "1-9"
			block := func() BlockContext {
				b := workBlock()
				b.Height++
				b.TxIndex, b.MsgIndex, b.Work = 0, 1, NewWorkCoverage()
				return b
			}
			payout := func(b BlockContext, id, amount, vault string) error {
				return tc.handler.Handle(ctx, nil, b, mustJSON(t, map[string]string{"playerId": id, "primaryAddress": "primary", "amount": amount, "vaultAddress": vault}))
			}
			vault := protocol.VaultAddress(player)
			receipt := func(b BlockContext) {
				t.Helper()
				if err := payout(b, player, "1", vault); err != nil {
					t.Fatal(err)
				}
			}
			slot := payload.ProductionSlot{StructID: "5-9", PlanetID: "2-9", Attempt: 1, HasSolved: true, SolvedDay: 20000}
			credit := func(b BlockContext, id string, kind, step uint32, paid bool) error {
				return workHandler("EventProduction").Handle(ctx, nil, b, mustJSON(t, map[string]any{"production": map[string]any{
					"action": "credited", "creditedStep": step, "payout": paid,
					"window": map[string]any{"chainId": b.ChainID, "height": b.Height, "day": 20000},
					"production": map[string]any{"playerId": id, "kind": kind, "required": 3, "solvedToday": true,
						"structId": slot.StructID, "planetId": slot.PlanetID, "attempt": 1, "hasSolved": true, "solvedDay": 20000, "progress": step % 3},
				}}))
			}
			owner := func(b BlockContext, step uint32) error {
				var s payload.ProductionSnapshot
				s.Owner.PlayerID = player
				final := slot
				final.Progress = step % 3
				if tc.kind == 1 {
					s.Owner.Mine = &final
				} else {
					s.Owner.Refine = &final
				}
				return b.observeOwner(s)
			}
			for _, step := range []uint32{2, 3} {
				b := block()
				if step == 3 {
					receipt(b)
				}
				if err := credit(b, player, tc.kind, step, step == 3); err != nil {
					t.Fatal(err)
				}
				if err := owner(b, step); err != nil {
					t.Fatal(err)
				}
				if err := b.Work.Check(ctx, nil, b.Height); err != nil {
					t.Fatal(err)
				}
				b.MsgIndex++
				if payout(b, player, "1", vault) == nil {
					t.Fatal("second payout accepted after clearing owner snapshot")
				}
				if step == 2 {
					if len(b.Buf.Ledger) != 0 {
						t.Fatal("intermediate credit generated ledger rows")
					}
					continue
				}
				rows := b.Buf.Ledger
				if len(rows) != int(tc.kind) {
					t.Fatalf("unexpected ledger rows: %+v", rows)
				}
				last := rows[len(rows)-1]
				if last.Direction != "credit" || last.Denom != tc.denom || last.AmountP != tc.amount {
					t.Fatalf("wrong payout: %+v", last)
				}
				if tc.kind == 2 && (last.Address != vault || rows[0].Direction != "debit" || rows[0].AmountP != "1" || rows[0].Denom != "ore") {
					t.Fatalf("wrong conversion: %+v", rows)
				}
			}
			b := block()
			if err := credit(b, player, tc.kind, 3, true); err == nil {
				t.Fatal("paid credit accepted without payout")
			}
			if err := credit(b, player, tc.kind, 3, false); err == nil {
				t.Fatal("unpaid final step accepted")
			}
			if err := payout(b, player, "2", vault); err == nil {
				t.Fatal("accepted wrong amount")
			}
			if tc.kind == 2 && payout(b, player, "1", protocol.VaultAddress("1-8")) == nil {
				t.Fatal("accepted another player's vault")
			}
			receipt(b)
			if payout(b, player, "1", vault) == nil {
				t.Fatal("duplicate payout accepted")
			}
			if b.Work.Check(ctx, nil, b.Height) == nil || owner(b, 3) == nil {
				t.Fatal("missing operation accepted")
			}
			if credit(b, "1-8", tc.kind, 3, true) == nil || credit(b, player, 3-tc.kind, 3, true) == nil {
				t.Fatal("receipt applied to another player or kind")
			}
			if credit(b, player, tc.kind, 2, false) == nil || credit(b, player, tc.kind, 2, true) == nil {
				t.Fatal("intermediate payout accepted")
			}
			b.MsgIndex++
			if credit(b, player, tc.kind, 3, true) == nil {
				t.Fatal("receipt from previous message accepted")
			}
			b.MsgIndex--
			b.TxIndex++
			if credit(b, player, tc.kind, 3, true) == nil {
				t.Fatal("receipt from previous transaction accepted")
			}
			b = workBlock()
			b.Height--
			if err := payout(b, "", "2", "legacy-vault"); err != nil {
				t.Fatalf("legacy payout blocked: %v", err)
			}
		})
	}
}
