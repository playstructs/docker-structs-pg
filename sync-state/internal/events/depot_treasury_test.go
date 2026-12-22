package events

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"sync-state/internal/ibc"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func TestV024DepotTreasuryEndpoints(t *testing.T) {
	const guild = "0-4"
	const depot = "12-4"
	const mixed = "41ualpha,22uguild.0-4"
	vault := func(owner string) string { return protocol.ModuleAddress("structs/vault/" + owner) }
	txBody := func(from, to string, multi bool) string {
		msg := append(recoveryWireField(2, []byte(from)), recoveryWireField(3, []byte(to))...)
		add := func(d, n string) {
			coin := append(recoveryWireField(1, []byte(d)), recoveryWireField(2, []byte(n))...)
			msg = append(msg, recoveryWireField(4, coin)...)
		}
		if multi {
			add("ualpha", "41")
		}
		add("uguild.0-4", "22")
		wrapped := append(recoveryWireField(1, []byte(vaultSendAction)), recoveryWireField(2, msg)...)
		return base64.StdEncoding.EncodeToString(recoveryWireField(1, recoveryWireField(1, wrapped)))
	}
	for _, tc := range []struct {
		name, from, to, direction, amount string
		multi                             bool
		ok                                bool
	}{
		{"fund", guild, depot, "fund", "22uguild.0-4", false, true},
		{"withdraw", depot, guild, "withdraw", mixed, true, true},
		{"missing", depot, guild, "", "", true, false},
		{"reversed", depot, guild, "fund", mixed, true, false},
		{"missing coin", depot, guild, "withdraw", "22uguild.0-4", true, false},
		{"wrong parent", depot, "0-3", "withdraw", mixed, true, false},
		{"ordinary", guild, "1-4", "", "", false, true},
		{"ordinary with receipt", guild, "1-4", "fund", "22uguild.0-4", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := depotContext()
			b.Height++
			raw := txBody(tc.from, tc.to, tc.multi)
			evs := []rpc.Event{packetTestEvent("message", "msg_index", "0", "action", vaultSendAction)}
			if tc.direction != "" {
				receipt, err := json.Marshal(depotEvent{DepotID: depot, GuildID: guild, Direction: tc.direction, PayerAddress: vault(tc.from), PayeeAddress: vault(tc.to), Amount: tc.amount})
				if err != nil {
					t.Fatal(err)
				}
				evs = append(evs, packetTestEvent("structs.structs.EventFleetDepotTreasury", "msg_index", "0", "eventFleetDepotTreasuryDetail", string(receipt)))
			}
			results := []rpc.TxResult{{Events: evs}}
			err := ProjectV024Settlements(context.Background(), nil, b, []string{raw}, results, ibc.Matches{})
			if (err == nil) != tc.ok {
				t.Fatalf("expected success=%v, got %v", tc.ok, err)
			}
			b.Height -= 2
			if err := ProjectV024Settlements(context.Background(), nil, b, nil, results, ibc.Matches{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
