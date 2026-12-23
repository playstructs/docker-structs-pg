package events

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"sync-state/internal/ibc"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func TestVaultSendWireCompatibility(t *testing.T) {
	const guild, depot = "0-4", "12-4"
	// Keep the final endpoints when checking whether a receipt is required.
	endpoints := append(recoveryWireField(2, []byte(depot)), recoveryWireField(2, []byte(guild))...)
	endpoints = append(endpoints, recoveryWireField(3, []byte("1-4"))...)
	if err := checkVaultSend(0, endpoints, ""); err != nil {
		t.Fatalf("ordinary send: %v", err)
	}
	endpoints = append(endpoints, recoveryWireField(3, []byte(depot))...)
	receipt, err := json.Marshal(depotEvent{
		DepotID: depot, GuildID: guild, Direction: "fund",
		PayerAddress: protocol.VaultAddress(guild), PayeeAddress: protocol.VaultAddress(depot),
		Amount: "22uguild.0-4",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		amounts []string
		ok      bool
	}{
		{"decimal", []string{"22"}, true},
		{"positive sign", []string{"+22"}, true},
		{"hex", []string{"0x16"}, true},
		{"octal", []string{"026"}, true},
		{"repeated", []string{"1", "22"}, true},
		{"different value", []string{"022"}, false},
		{"absent", nil, false},
		{"invalid", []string{"22.0"}, false},
		{"overflow", []string{"0x1" + strings.Repeat("0", 64)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coin := recoveryWireField(1, []byte("uguild.0-4"))
			for _, amount := range tc.amounts {
				coin = append(coin, recoveryWireField(2, []byte(amount))...)
			}
			msg := append(endpoints, recoveryWireField(4, coin)...)
			if err := checkVaultSend(0, msg, string(receipt)); (err == nil) != tc.ok {
				t.Fatalf("expected success=%v, got %v", tc.ok, err)
			}
		})
	}
}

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
