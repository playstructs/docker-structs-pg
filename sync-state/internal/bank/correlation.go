package bank

import (
	"encoding/json"
	"fmt"
	"math/big"

	"sync-state/internal/payload"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// DepositRefinedAlpha mints one Alpha and sends it from the module to
// the player's vault before EventAlphaRefine. Consume each pair exactly
// once, including when a wrapper groups more than one operation. Other
// mints (e.g. guild tokens) and transfers are independent ledger entries.
func verifyRefinements(group []rpc.Event, matches []bool) error {
	const amount = "1000000ualpha"
	module := protocol.ModuleAddress("structs")
	var minted bool
	transfer := -1
	paid := make(map[string]bool)
	for i, ev := range group {
		switch ev.Type {
		case "coinbase":
			if findAttr(ev, "minter") == module && findAttr(ev, "amount") == amount {
				if minted {
					return fmt.Errorf("duplicate module mint")
				}
				minted = true
			}
		case "transfer":
			if minted && findAttr(ev, "sender") == module && findAttr(ev, "amount") == amount {
				if transfer >= 0 {
					return fmt.Errorf("duplicate vault transfer")
				}
				transfer = i
			}
		case "structs.structs.EventAlphaRefine":
			r, err := payload.DecodeRequired[payload.AlphaRefine](json.RawMessage(findAttr(ev, "eventAlphaRefineDetail")), "playerId", "primaryAddress", "amount", "vaultAddress")
			if err != nil {
				return err
			}
			if r.Amount != 1 || !playerIDPattern.MatchString(r.PlayerID) || r.PrimaryAddress == "" || paid[r.PlayerID] ||
				transfer < 0 || findAttr(group[transfer], "recipient") != r.VaultAddress || r.VaultAddress != protocol.VaultAddress(r.PlayerID) {
				return fmt.Errorf("missing or inconsistent minted transfer for %s", r.PlayerID)
			}
			paid[r.PlayerID] = true
			matches[transfer] = true
			minted, transfer = false, -1
		}
	}
	if minted {
		return fmt.Errorf("unmatched module mint")
	}
	return nil
}

// A group is already scoped to one execution phase, transaction and message.
// Metadata absence stays distinct from message zero. Matching still requires
// address, denomination and amount: one message can move several assets.
func transferOverlap(ev rpc.Event, group []rpc.Event, id eventIdent, height int64) (skipSent, skipReceived bool, err error) {
	amount, denom, ok := findAmount(ev)
	if !ok || denom != "ualpha" {
		return false, false, nil
	}
	sender, recipient := findAttr(ev, "sender"), findAttr(ev, "recipient")
	// v0.24 receipts were paired to one exact transfer during grouping.
	// An independent mint by another module must still credit its recipient.
	skipReceived = id.refinement
	for _, receipt := range group {
		switch receipt.Type {
		case "structs.structs.EventAlphaRefine":
			if protocol.V024Active(id.ChainID, height) {
				continue
			}
			p, err := payload.DecodeRequired[payload.AlphaRefine](json.RawMessage(findAttr(receipt, "eventAlphaRefineDetail")), "primaryAddress", "amount")
			if err != nil {
				return false, false, err
			}
			address := p.VaultAddress
			if address == "" {
				address = p.PrimaryAddress
			}
			micro := new(big.Int).Mul(new(big.Int).SetUint64(uint64(p.Amount)), big.NewInt(1000000)).String()
			if recipient == address && amount == micro {
				for _, mint := range group {
					if mint.Type != "coinbase" || findAttr(mint, "minter") != sender {
						continue
					}
					match, err := containsCoin(mint, amount, denom)
					if err != nil {
						return false, false, err
					}
					if match {
						skipReceived = true
					}
				}
			}
		case "structs.structs.EventAlphaInfuse":
			p, err := payload.DecodeRequired[payload.AlphaRefine](json.RawMessage(findAttr(receipt, "eventAlphaInfuseDetail")), "primaryAddress", "amount")
			if err != nil {
				return false, false, err
			}
			address := p.VaultAddress
			if address == "" {
				address = p.PrimaryAddress
			}
			if sender != address || amount != p.Amount.String() {
				continue
			}
			// Reactor unbonding also emits AlphaInfuse, but never this matched
			// account-to-module transfer and burn. It is not a deposit delta.
			for _, burn := range group {
				if burn.Type != "burn" || findAttr(burn, "burner") != recipient {
					continue
				}
				match, err := containsCoin(burn, amount, denom)
				if err != nil {
					return false, false, err
				}
				if match {
					skipSent = true
				}
			}
		}
	}
	if skipSent || skipReceived {
		matches := 0
		for _, candidate := range group {
			if candidate.Type != "transfer" || findAttr(candidate, "sender") != sender || findAttr(candidate, "recipient") != recipient {
				continue
			}
			match, err := containsCoin(candidate, amount, denom)
			if err != nil {
				return false, false, err
			}
			if match {
				matches++
			}
		}
		if matches != 1 || (skipSent && skipReceived) {
			return false, false, fmt.Errorf("ambiguous overlapping transfer accounting")
		}
	}
	return skipSent, skipReceived, nil
}

func redelegationOwner(group []rpc.Event, before int, validator string) (string, error) {
	if before > len(group) {
		return "", fmt.Errorf("invalid redelegation coordinate")
	}
	owner := ""
	// Staking/distribution withdraws source rewards before emitting redelegate.
	// Stop at the preceding operation; never borrow its owner's receipt.
	for i := before - 1; i >= 0; i-- {
		ev := group[i]
		if ev.Type == "redelegate" {
			break
		}
		if ev.Type != "withdraw_rewards" || findAttr(ev, "validator") != validator {
			continue
		}
		candidate := findAttr(ev, "delegator")
		if candidate == "" || (owner != "" && owner != candidate) {
			return "", fmt.Errorf("ambiguous redelegation owner")
		}
		owner = candidate
	}
	if owner == "" {
		return "", fmt.Errorf("redelegation has no preceding source reward owner")
	}
	return owner, nil
}
