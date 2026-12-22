package bank

import (
	"fmt"

	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// burnEmptyAddress runs in the v0.24 upgrade PreBlocker, collecting and
// burning one positive coin per denomination. Only these verified transfers
// may debit the historical zero-length address. Other module activity is
// independent, and keeps its original event positions.
func migrationTransfers(events []rpc.PositionedEvent) (map[int]bool, error) {
	module := protocol.ModuleAddress("structs")
	verified := make(map[int]bool)
	seen := make(map[string]bool)
	var pending coin
	for _, p := range events {
		if p.Phase != rpc.PreBlock || p.TxIndex >= 0 {
			continue
		}
		ev := p.Event
		switch ev.Type {
		case "transfer":
			sender, present := lookupAttr(ev, "sender")
			if !present || sender != "" {
				continue
			}
			coins, err := eventCoins(ev)
			if err != nil || len(coins) != 1 || findAttr(ev, "recipient") != module ||
				findAttr(ev, "amount") != coins[0].amount+coins[0].denom || seen[coins[0].denom] || pending.denom != "" {
				return nil, fmt.Errorf("invalid empty-address migration transfer at event %d", p.EventIndex)
			}
			pending = coins[0]
			seen[pending.denom] = true
			verified[p.EventIndex] = true
		case "burn":
			if findAttr(ev, "burner") != module {
				continue
			}
			coins, err := eventCoins(ev)
			if err != nil {
				return nil, err
			}
			if pending.denom != "" {
				if len(coins) != 1 || coins[0] != pending || findAttr(ev, "amount") != pending.amount+pending.denom {
					return nil, fmt.Errorf("mismatched empty-address migration burn at event %d", p.EventIndex)
				}
				pending = coin{}
			} else {
				for _, c := range coins {
					if seen[c.denom] {
						return nil, fmt.Errorf("duplicate empty-address migration burn for %s", c.denom)
					}
				}
			}
		}
	}
	if pending.denom != "" {
		return nil, fmt.Errorf("missing empty-address migration burn for %s", pending.denom)
	}
	return verified, nil
}
