package ibc

import (
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

type position struct{ tx, event int }

// Matches links two views of the same committed movement. Both projections
// use original event indices, including when replaying a captured block.
type Matches struct {
	packets map[position]Transfer
	bank    map[position]Transfer
}

func MatchBlock(chain string, height int64, results []rpc.TxResult) Matches {
	var m Matches
	if !protocol.V024Active(chain, height) {
		return m
	}
	for i, result := range results {
		if result.Code != 0 {
			continue
		}
		for packet, movement := range Match(result.Events) {
			if m.packets == nil {
				m.packets = make(map[position]Transfer)
				m.bank = make(map[position]Transfer)
			}
			m.packets[position{i, packet}] = movement
			m.bank[position{i, movement.EventIndex}] = movement
		}
	}
	return m
}

func (m Matches) Packet(tx, event int) Transfer {
	return m.packets[position{tx, event}]
}

func (m Matches) Bank(tx, event int) Transfer {
	return m.bank[position{tx, event}]
}
