package events

import (
	"encoding/json"
	"fmt"
	"strings"

	"sync-state/internal/payload"
	"sync-state/internal/protocol"
)

// VaultSend is also used for ordinary player and guild transfers. The signed
// endpoints decide if a treasury receipt is mandatory. Validate the receipt
// against that message here. The bank matcher independently checks that one
// transfer in the same message paid this exact set of coins.
func checkVaultSend(index int, value []byte, raw string) error {
	owner, err := singleWireField(value, 2)
	if err != nil {
		return err
	}
	recipient, err := singleWireField(value, 3)
	if err != nil {
		return err
	}
	from, to := string(owner), string(recipient)
	if !depotIDPattern.MatchString(from) && !depotIDPattern.MatchString(to) {
		if raw != "" {
			return fmt.Errorf("unexpected depot receipt on ordinary send %d", index)
		}
		return nil
	}
	if raw == "" {
		return fmt.Errorf("missing depot treasury receipt at message %d", index)
	}
	receipt, err := payload.Decode[depotEvent](json.RawMessage(raw))
	if err != nil {
		return err
	}
	depot, guild, direction := from, to, "withdraw"
	if depotIDPattern.MatchString(to) {
		depot, guild, direction = to, from, "fund"
	}
	if !validDepot(depot, guild) || receipt.DepotID != depot || receipt.GuildID != guild || receipt.Direction != direction ||
		receipt.PayerAddress != protocol.VaultAddress(from) || receipt.PayeeAddress != protocol.VaultAddress(to) {
		return fmt.Errorf("inconsistent treasury endpoints at message %d", index)
	}
	var amounts strings.Builder
	err = walkWireField(value, 4, func(i int, coin []byte) error {
		denom, err := singleWireField(coin, 1)
		if err != nil {
			return err
		}
		amount, err := singleWireField(coin, 2)
		if err != nil {
			return err
		}
		if i != 0 {
			amounts.WriteByte(',')
		}
		amounts.Write(amount)
		amounts.Write(denom)
		return nil
	})
	if err != nil {
		return err
	}
	if amounts.Len() == 0 || amounts.String() != receipt.Amount {
		return fmt.Errorf("inconsistent treasury amount at message %d", index)
	}
	return nil
}
