package bank

import (
	"strings"
	"testing"

	"github.com/cosmos/btcutil/bech32"

	"sync-state/internal/buffers"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func stakingMove(from, to, amount string, tail ...rpc.Event) []rpc.Event {
	return append([]rpc.Event{
		nativeEvent("coin_spent", "spender", from, "amount", amount),
		nativeEvent("coin_received", "receiver", to, "amount", amount),
	}, tail...)
}

func TestStakingPoolLedgerAcrossCutover(t *testing.T) {
	const (
		bonded = "structs1fl48vsnmsdzcv85q5d2q4z5ajdha8yu336xgfl"
		idle   = "structs1tygms3xhhs3yv487phx3dw4a95jn7t7l966elt"
		h      = protocol.V024TestnetHeight
	)
	// Same amount in a normal transfer and three operations in one wrapper.
	// The reactor hooks run before the first delegation receipt.
	tx := stakingMove(idle, bonded, "10ualpha", transferEventTest(idle, bonded, "10ualpha"))
	tx = append(tx, stakingMove("first", bonded, "10ualpha",
		nativeEvent("structs.structs.EventInfusion"),
		nativeEvent("delegate", "delegator", "first", "validator", "v1", "amount", "10ualpha"))...)
	tx = append(tx, stakingMove("second", idle, "10ualpha",
		nativeEvent("delegate", "delegator", "second", "validator", "v2", "amount", "10ualpha"))...)
	tx = append(tx, stakingMove("self", idle, "10ualpha",
		nativeEvent("create_validator", "validator", "v3", "amount", "10ualpha"))...)
	for i := range tx {
		tx[i] = withMessage(tx[i], "2")
	}
	// Multiple mature entries for one owner are paid in separate moves and
	// reported with a single total. Preserve exact base units above uint64.
	end := stakingMove(idle, "first", "18446744073709551616ualpha")
	end = append(end, stakingMove(idle, "first", "2ualpha",
		nativeEvent("complete_unbonding", "delegator", "first", "validator", "v1", "amount", "18446744073709551618ualpha"))...)
	end = append(end, stakingMove(idle, "second", "10ualpha",
		nativeEvent("complete_unbonding", "delegator", "second", "validator", "v2", "amount", "10ualpha"))...)
	for i := range end {
		end[i].Attributes = append(end[i].Attributes, rpc.Attribute{Key: "mode", Value: "EndBlock"})
	}
	results := []rpc.TxResult{{}, {Events: tx}}
	for _, height := range []int64{h - 1, h, h + 1} {
		b := buffers.New()
		if err := ProcessBuffer(b, fixedTime(), protocol.TestnetChainID, Capture(height, end, results)); err != nil {
			t.Fatalf("height %d: %v", height, err)
		}
		if len(b.Ledger) != 22 || b.Ledger[0].Action != "sent" || b.Ledger[1].Action != "received" {
			t.Fatalf("unexpected ordinary transfer or staking rows: %+v", b.Ledger)
		}
		for i, want := range []struct {
			tx, event int
			addresses [4]string
			amount    string
		}{
			{1, 6, [4]string{"first", "first", "v1", bonded}, "10"},
			{1, 9, [4]string{"second", "second", "v2", idle}, "10"},
			{1, 12, [4]string{"self", "v3", "self", idle}, "10"},
			{-1, 4, [4]string{"v1", "first", "first", idle}, "18446744073709551618"},
			{-1, 7, [4]string{"v2", "second", "second", idle}, "10"},
		} {
			rows := b.Ledger[2+i*4 : 6+i*4]
			for leg, row := range rows {
				if row.TxIndex != want.tx || row.MsgIndex != -1 || row.EventIndex != want.event*8+leg ||
					row.BlockHeight != height || row.ChainID != protocol.TestnetChainID || row.Time != fixedTime() ||
					row.Address != want.addresses[leg] || row.AmountP != want.amount {
					t.Fatalf("operation %d leg %d: %+v", i, leg, row)
				}
			}
			action, direction, owner := "infused", "credit", rows[0].Address
			if want.tx < 0 {
				action, direction, owner = "defusion_completed", "debit", rows[2].Address
			}
			pool := rows[3]
			if pool.Denom != "ualpha" || pool.Counterparty != owner || pool.Action != action || pool.Direction != direction {
				t.Fatalf("wrong pool movement: %+v", pool)
			}
		}
	}
	changes, err := NativeChanges(end, results)
	if err != nil || len(changes.Addresses) != 5 || changes.Addresses[2] != "self" {
		t.Fatalf("wrong self-delegation owner: %+v %v", changes, err)
	}
}

func TestFailedStakingKeepsOnlyFeeTransfer(t *testing.T) {
	stream := []rpc.Event{transferEventTest("owner", "fees", "1ualpha")}
	stream = append(stream, stakingMove("owner", bondedPool, "10ualpha",
		nativeEvent("delegate", "delegator", "owner", "validator", "v", "amount", "10ualpha"))...)
	txs := []rpc.TxResult{{Code: 1, Events: stream}}
	b := buffers.New()
	if err := ProcessBlock(b, protocol.V024TestnetHeight, fixedTime(), protocol.TestnetChainID, nil, txs); err != nil {
		t.Fatal(err)
	}
	if len(b.Ledger) != 2 || b.Ledger[0].Action != "sent" || b.Ledger[1].Address != "fees" {
		t.Fatalf("failed staking changed ledger: %+v", b.Ledger)
	}
	changes, err := NativeChanges(nil, txs)
	if err != nil || len(changes.Addresses) != 0 || len(changes.Validators) != 0 {
		t.Fatalf("failed staking changed native claims: %+v %v", changes, err)
	}
}

func TestStakingRequiresUniqueBankEvidence(t *testing.T) {
	delegate := nativeEvent("delegate", "delegator", "owner", "validator", "v", "amount", "10ualpha")
	create := nativeEvent("create_validator", "validator", "v", "amount", "10ualpha")
	complete := nativeEvent("complete_unbonding", "delegator", "owner", "validator", "v", "amount", "10ualpha")
	deposit := stakingMove("owner", bondedPool, "10ualpha")
	payout := stakingMove(notBondedPool, "owner", "10ualpha")
	for name, events := range map[string][]rpc.Event{
		"no pair":           {delegate},
		"different message": {withMessage(deposit[0], "0"), withMessage(deposit[1], "0"), withMessage(delegate, "1")},
		"different authz":   {deposit[0], deposit[1], nativeEvent("delegate", "delegator", "owner", "validator", "v", "amount", "10ualpha", "authz_msg_index", "1")},
		"wrong spender":     stakingMove("other", bondedPool, "10ualpha", delegate),
		"wrong recipient":   stakingMove("owner", "other", "10ualpha", delegate),
		"wrong amount":      stakingMove("owner", bondedPool, "11ualpha", delegate),
		"wrong denom":       stakingMove("owner", bondedPool, "10uother", delegate),
		"mismatched pair":   {deposit[0], nativeEvent("coin_received", "receiver", bondedPool, "amount", "9ualpha"), delegate},
		"ordinary transfer": {deposit[0], deposit[1], transferEventTest("owner", bondedPool, "10ualpha"), delegate},
		"duplicate deposit": {deposit[0], deposit[1], deposit[0], deposit[1], delegate},
		"reused deposit":    {deposit[0], deposit[1], delegate, delegate},
		"bonded creation":   {deposit[0], deposit[1], create},
		"future deposit":    {delegate, deposit[0], deposit[1]},
		"wrong payout pool": stakingMove(bondedPool, "owner", "10ualpha", complete),
		"wrong payee":       stakingMove(notBondedPool, "other", "10ualpha", complete),
		"wrong total":       {payout[0], payout[1], payout[0], payout[1], complete},
		"reused payout":     {payout[0], payout[1], complete, complete},
	} {
		t.Run(name, func(t *testing.T) {
			err := ProcessBlock(buffers.New(), protocol.V024TestnetHeight, fixedTime(), protocol.TestnetChainID,
				nil, []rpc.TxResult{{Events: events}})
			if err == nil {
				t.Fatal("accepted invalid staking evidence")
			}
		})
	}
}

func nested(ev rpc.Event, outer string) rpc.Event {
	ev.Attributes = append(ev.Attributes, rpc.Attribute{Key: "authz_msg_index", Value: "1"},
		rpc.Attribute{Key: "authz_msg_index", Value: outer}, rpc.Attribute{Key: "msg_index", Value: "0"})
	return ev
}

func TestNestedStakingAndBankCasing(t *testing.T) {
	owner := protocol.ModuleAddress("actor")
	recipient := protocol.ModuleAddress("recipient")
	validator, err := bech32.EncodeFromBase256("structsvaloper", make([]byte, 20))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []int64{protocol.V024TestnetHeight - 1, protocol.V024TestnetHeight, protocol.V024TestnetHeight + 1} {
		deposit := stakingMove(owner, bondedPool, "10ualpha", nativeEvent("delegate", "validator", strings.ToUpper(validator), "delegator", strings.ToUpper(owner), "amount", "10ualpha"))
		events := []rpc.Event{
			nested(transferEventTest(strings.ToUpper(owner), strings.ToUpper(recipient), "7ualpha"), "0"),
			nested(deposit[0], "1"), nested(deposit[1], "1"), nested(deposit[2], "1"),
		}
		results := []rpc.TxResult{{Events: events}}
		buf := buffers.New()
		if err := ProcessBlock(buf, h, fixedTime(), protocol.TestnetChainID, nil, results); err != nil {
			t.Fatal(err)
		}
		if len(buf.Ledger) != 6 || buf.Ledger[0].Address != owner || buf.Ledger[1].Address != recipient ||
			buf.Ledger[2].Address != owner || buf.Ledger[2].Counterparty != validator || buf.Ledger[5].Counterparty != owner {
			t.Fatalf("split uppercase identities at %d: %+v", h, buf.Ledger)
		}
		changes, err := NativeChanges(nil, results)
		if err != nil || len(changes.Addresses) != 1 || len(changes.Validators) != 1 || changes.Addresses[0] != owner || changes.Validators[0] != validator {
			t.Fatalf("invalid native changes %+v, err=%v", changes, err)
		}
		for _, outer := range []string{"2", "-1", "1/2"} {
			events[3] = nested(deposit[2], outer)
			if err := ProcessBlock(buffers.New(), h, fixedTime(), protocol.TestnetChainID, nil, results); err == nil {
				t.Fatalf("borrowed bank pair across authorization %s", outer)
			}
		}
		events[3] = nested(deposit[2], "1")
		events[3].Attributes = append(events[3].Attributes, rpc.Attribute{Key: "amount", Value: "10ualpha"})
		if err := ProcessBlock(buffers.New(), h, fixedTime(), protocol.TestnetChainID, nil, results); err == nil {
			t.Fatal("accepted duplicate business attribute")
		}
	}
}

func TestImmediateRedelegationThenUnbond(t *testing.T) {
	owner := protocol.ModuleAddress("actor")
	src, _ := bech32.EncodeFromBase256("structsvaloper", make([]byte, 20))
	dst, _ := bech32.EncodeFromBase256("structsvaloper", []byte("destination operator"))
	events := []rpc.Event{
		nested(nativeEvent("withdraw_rewards", "delegator", "other", "validator", src), "0"),
		nested(nativeEvent("withdraw_rewards", "delegator", owner, "validator", src), "1"),
		nested(nativeEvent("redelegate", "source_validator", strings.ToUpper(src), "destination_validator", strings.ToUpper(dst), "amount", "7ualpha", "completion_time", "0001-01-01T00:00:00Z"), "1"),
		nested(nativeEvent("unbond", "delegator", strings.ToUpper(owner), "validator", strings.ToUpper(dst), "amount", "7ualpha", "completion_time", "2027-01-01T00:00:00Z"), "2"),
	}
	for _, h := range []int64{protocol.V024TestnetHeight - 1, protocol.V024TestnetHeight} {
		buf := buffers.New()
		if err := ProcessBlock(buf, h, fixedTime(), protocol.TestnetChainID, nil, []rpc.TxResult{{Events: events}}); err != nil {
			t.Fatal(err)
		}
		if len(buf.Ledger) != 8 || len(buf.Defusion) != 1 || buf.Defusion[0].DefusionType != "u" ||
			buf.Defusion[0].DelegatorAddress != owner || buf.Defusion[0].ValidatorAddress != dst {
			t.Fatalf("unexpected pending claims %+v", buf.Defusion)
		}
		for i, addr := range []string{src, owner, dst, owner, dst, owner, dst, owner} {
			row := buf.Ledger[i]
			if row.Address != addr || row.AmountP != "7" || (i < 6 && row.Denom != "ualpha.infused") || (i >= 6 && row.Denom != "ualpha.defusing") ||
				(i%4 < 2) != (row.Direction == "debit") || ((i == 2 || i == 3) && row.Action != "diversion_completed") {
				t.Fatalf("incorrect immediate redelegation leg %d: %+v", i, row)
			}
		}
	}
	bad := []rpc.TxResult{{Events: []rpc.Event{events[0], events[2]}}}
	if _, err := NativeChanges(nil, bad); err == nil {
		t.Fatal("borrowed source rewards from sibling authorization")
	}
}
