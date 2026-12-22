package bank

import (
	"fmt"
	"math/big"

	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

var (
	bondedPool    = protocol.ModuleAddress("bonded_tokens_pool")
	notBondedPool = protocol.ModuleAddress("not_bonded_tokens_pool")
)

// DelegateCoins and UndelegateCoins emit adjacent spent/received events
// without the transfer event that normally produces both bank ledger rows.
func stakingPair(spent, received rpc.Event) (coin, error) {
	if spent.Type != "coin_spent" || received.Type != "coin_received" {
		return coin{}, fmt.Errorf("missing staking bank pair")
	}
	out, err := eventCoins(spent)
	if err != nil || len(out) != 1 || out[0].denom != "ualpha" {
		return coin{}, fmt.Errorf("expected one staking spend in ualpha")
	}
	in, err := eventCoins(received)
	if err != nil || len(in) != 1 || in[0] != out[0] {
		return coin{}, fmt.Errorf("staking receipt disagrees with spend")
	}
	return in[0], nil
}

// Staking hooks can emit gameplay events between the bank pair and the
// delegation receipt. Search only this operation within the scoped message.
// A self-delegation starts unbonded and has no delegator on its receipt.
func stakingDeposit(before []rpc.Event, ev rpc.Event, amount coin) (owner, pool string, err error) {
	for i := len(before) - 1; i >= 0; i-- {
		received := before[i]
		if isStakingEvent(received.Type) {
			break // never borrow a pair from a preceding operation
		}
		if received.Type != "coin_received" {
			continue
		}
		if i+1 < len(before) && before[i+1].Type == "transfer" {
			continue // already accounted for by handleTransfer
		}
		target := findAttr(received, "receiver")
		if target != bondedPool && target != notBondedPool {
			continue
		}
		if pool != "" || i == 0 {
			return "", "", fmt.Errorf("ambiguous or incomplete staking deposit")
		}
		spent := before[i-1]
		moved, err := stakingPair(spent, received)
		if err != nil || moved != amount {
			return "", "", fmt.Errorf("staking deposit does not match bank pair")
		}
		owner, pool = findAttr(spent, "spender"), target
		if owner == "" || (ev.Type == "delegate" && owner != findAttr(ev, "delegator")) ||
			(ev.Type == "create_validator" && pool != notBondedPool) {
			return "", "", fmt.Errorf("unexpected staking depositor or pool")
		}
	}
	if pool == "" {
		return "", "", fmt.Errorf("missing staking deposit")
	}
	return owner, pool, nil
}

// CompleteUnbonding pays each mature entry separately, then emits one
// receipt for their total. A previous completion or transfer ends the run.
func verifyUnbonding(before []rpc.Event, owner string, amount coin) error {
	var total big.Int
	for i := len(before) - 1; i >= 1 && before[i].Type == "coin_received"; i -= 2 {
		spent, received := before[i-1], before[i]
		moved, err := stakingPair(spent, received)
		if err != nil || findAttr(spent, "spender") != notBondedPool || findAttr(received, "receiver") != owner {
			return fmt.Errorf("invalid unbonding payout")
		}
		n, _ := new(big.Int).SetString(moved.amount, 10) // validated by eventCoins
		total.Add(&total, n)
	}
	if amount.denom != "ualpha" || total.String() != amount.amount {
		return fmt.Errorf("unbonding payout disagrees with completion")
	}
	return nil
}
