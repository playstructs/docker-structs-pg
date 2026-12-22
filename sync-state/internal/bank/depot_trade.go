package bank

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"sync-state/internal/buffers"
	"sync-state/internal/payload"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

type depotTransfer struct {
	payer, payee string
	amount       string // canonical SDK Coins.String()
	paymentIndex int    // original transaction event ordinal, before ledger leg encoding
}

type depotTrade struct {
	depotTransfer
	typeID, quantity payload.Uint64
}

const (
	depotListingAction    = "/structs.structs.MsgFleetDepotUpdateListing"
	depotSabotageAction   = "/structs.structs.MsgFleetDepotSabotage"
	depotCreateAction     = "/structs.structs.MsgGuildCreate"
	depotConnectAction    = "/structs.structs.MsgSubstationFleetDepotConnect"
	depotDisconnectAction = "/structs.structs.MsgSubstationFleetDepotDisconnect"
	vaultSendAction       = "/structs.structs.MsgVaultSend"
	depotBuyAction        = "/structs.structs.MsgFleetDepotBuy"
	depotSellAction       = "/structs.structs.MsgFleetDepotSell"
)

// The SDK prepends a message action before the associated game events.
// Require a matching receipt even for changes without a bank leg. A normal
// VaultSend has no treasury receipt. Settlement checks the original message
// body to distinguish a missing treasury receipt from an ordinary send.
// Only shipments reclassify money or add Struct history to the ledger.
func matchDepotTrades(ordered []rpc.PositionedEvent, results []rpc.TxResult) (map[int]*depotTrade, error) {
	type scope struct {
		tx, msg int
		authz   string
	}
	type command struct {
		action   string
		received bool
		payment  *depotTransfer
		trade    *depotTrade
	}
	commands := make(map[scope]*command)
	trades := make(map[int]*depotTrade)
	for i, p := range ordered {
		if p.Phase != rpc.Transaction || results[p.TxIndex].Code != 0 {
			continue
		}
		s := scope{p.TxIndex, p.MsgIndex, p.AuthzPath}
		if p.Event.Type == "message" {
			var action string
			count := 0
			for _, attr := range p.Event.Attributes {
				if attr.Key == "action" {
					count++
					switch attr.Value {
					case depotBuyAction, depotSellAction, depotListingAction, depotSabotageAction,
						depotConnectAction, depotDisconnectAction, depotCreateAction, vaultSendAction:
						action = attr.Value
					}
				}
			}
			if action == "" {
				continue
			}
			if _, exists := commands[s]; exists || count != 1 {
				return nil, fmt.Errorf("duplicate depot action tx=%d msg=%d", s.tx, s.msg)
			}
			commands[s] = &command{action: action}
			continue
		}
		kind, ok := strings.CutPrefix(p.Event.Type, "structs.structs.EventFleetDepot")
		if !ok {
			continue
		}
		var expected string
		switch kind {
		case "ShipIn", "Import":
			expected = depotBuyAction
		case "ShipOut":
			expected = depotSellAction
		case "Treasury":
			expected = vaultSendAction
		case "Listing":
			expected = depotListingAction
		case "Sabotage":
			expected = depotSabotageAction
		case "":
			expected = depotCreateAction
		case "Connection":
			var detail struct{ Reason string }
			if err := json.Unmarshal([]byte(findAttr(p.Event, "eventFleetDepotConnectionDetail")), &detail); err != nil {
				return nil, err
			}
			switch detail.Reason {
			case "stationClosed":
				continue // An unrelated station closure can detach many depots.
			case "connect", "move":
				expected = depotConnectAction
			case "disconnect", "eject":
				expected = depotDisconnectAction
			default:
				return nil, fmt.Errorf("unknown depot connection reason %q", detail.Reason)
			}
		default:
			continue
		}
		cmd := commands[s]
		if cmd == nil || cmd.action != expected || cmd.received {
			return nil, fmt.Errorf("unexpected depot %s receipt tx=%d msg=%d", kind, s.tx, s.msg)
		}
		cmd.received = true
		switch expected {
		case depotBuyAction, depotSellAction:
			trade, err := decodeDepotTrade(p, kind)
			if err != nil {
				return nil, fmt.Errorf("depot trade tx=%d event=%d: %w", p.TxIndex, p.EventIndex, err)
			}
			cmd.trade, cmd.payment = trade, &trade.depotTransfer
			trades[i] = trade
		case vaultSendAction:
			payment, err := decodeTreasuryTransfer(p)
			if err != nil {
				return nil, fmt.Errorf("depot treasury tx=%d event=%d: %w", p.TxIndex, p.EventIndex, err)
			}
			cmd.payment = payment
		}
	}
	if len(commands) == 0 {
		return nil, nil
	}
	for i, p := range ordered {
		if p.Event.Type != "transfer" || p.Phase != rpc.Transaction {
			continue
		}
		cmd := commands[scope{p.TxIndex, p.MsgIndex, p.AuthzPath}]
		if cmd == nil || cmd.payment == nil {
			continue
		}
		payment := cmd.payment
		if findAttr(p.Event, "sender") != payment.payer ||
			findAttr(p.Event, "recipient") != payment.payee || findAttr(p.Event, "amount") != payment.amount {
			continue
		}
		if payment.paymentIndex >= 0 {
			return nil, fmt.Errorf("ambiguous depot transfers tx=%d msg=%d", p.TxIndex, p.MsgIndex)
		}
		// Reject duplicate attributes before either side reaches the ledger.
		if _, err := eventCoins(p.Event); err != nil {
			return nil, fmt.Errorf("depot transfer tx=%d event=%d: %w", p.TxIndex, p.EventIndex, err)
		}
		payment.paymentIndex = p.EventIndex
		if cmd.trade != nil {
			trades[i] = cmd.trade
		}
	}
	for s, cmd := range commands {
		if !cmd.received && cmd.action != vaultSendAction {
			return nil, fmt.Errorf("missing depot receipt for %s tx=%d msg=%d", cmd.action, s.tx, s.msg)
		}
		if cmd.payment != nil && cmd.payment.paymentIndex < 0 {
			return nil, fmt.Errorf("unmatched depot payment tx=%d msg=%d", s.tx, s.msg)
		}
	}
	return trades, nil
}

// Ship quantities are history only. They flow opposite to the guild tokens,
// and their source is the typed receipt, with its own message and event IDs.
func (trade *depotTrade) appendShipment(buf *buffers.Buffer, chainID string, height int64, t time.Time, p rpc.PositionedEvent) {
	sale := buffers.LedgerRow{
		ChainID: chainID, BlockHeight: height, Time: t, TxIndex: p.TxIndex, MsgIndex: p.MsgIndex,
		EventIndex: buffers.EncodeLedgerEventIndex(p.EventIndex, 0),
		Address:    trade.payee, Counterparty: trade.payer, Action: "sale", Direction: "debit",
		Denom: "struct-" + trade.typeID.String(), AmountP: trade.quantity.String(),
	}
	purchase := sale
	purchase.EventIndex = buffers.EncodeLedgerEventIndex(p.EventIndex, 1)
	purchase.Address, purchase.Counterparty = trade.payer, trade.payee
	purchase.Action, purchase.Direction = "purchase", "credit"
	buf.Ledger = append(buf.Ledger, sale, purchase)
}

var playerIDPattern = regexp.MustCompile(`^1-[1-9][0-9]*$`)
var tradeDepotID = regexp.MustCompile(`^12-[1-9][0-9]*$`)

// Stock, ship identity and status transitions are checked by the depot
// projection. Here we need the payment contract, ship type and quantity.
func decodeDepotTrade(p rpc.PositionedEvent, kind string) (*depotTrade, error) {
	raw, err := depotDetail(p.Event, kind)
	if err != nil {
		return nil, err
	}
	type detail struct {
		TypeID   payload.Uint64  `json:"typeId"`
		Quantity payload.Uint64  `json:"quantity"`
		Payment  json.RawMessage `json:"payment"`
	}
	type payment struct {
		Payer        string         `json:"payerId"`
		Payee        string         `json:"payeeId"`
		PayerAddress string         `json:"payerAddress"`
		PayeeAddress string         `json:"payeeAddress"`
		Denom        string         `json:"denom"`
		UnitPrice    payload.Uint64 `json:"unitPrice"`
		Total        payload.Uint64 `json:"total"`
	}
	d, err := payload.DecodeRequired[detail](raw, "typeId", "quantity", "payment")
	if err != nil {
		return nil, err
	}
	if d.TypeID < 2 || d.TypeID > 13 {
		return nil, fmt.Errorf("invalid depot ship type")
	}
	pay, err := payload.DecodeRequired[payment](d.Payment, "payerId", "payeeId", "payerAddress", "payeeAddress", "denom", "unitPrice", "total")
	if err != nil {
		return nil, err
	}
	if d.Quantity == 0 || (kind != "Import" && d.Quantity != 1) || pay.UnitPrice == 0 ||
		pay.UnitPrice > math.MaxUint64/d.Quantity || pay.Total != pay.UnitPrice*d.Quantity ||
		pay.PayerAddress == "" || pay.PayeeAddress == "" || pay.PayerAddress == pay.PayeeAddress {
		return nil, fmt.Errorf("invalid depot payment")
	}
	// Retail sale retires the player's hull: the depot pays the player.
	// For imports the receiving depot pays in the source depot's currency.
	depot, other, partner := pay.Payee, pay.Payer, playerIDPattern
	if kind == "ShipOut" {
		depot, other = pay.Payer, pay.Payee
	} else if kind == "Import" {
		partner = tradeDepotID
	}
	if !tradeDepotID.MatchString(depot) || !partner.MatchString(other) || depot == other || pay.Denom != "uguild.0-"+depot[3:] {
		return nil, fmt.Errorf("invalid depot payment parties or currency")
	}
	// Matching SDK and shipment addresses alone cannot establish ownership.
	// Verify both against the same module addresses that the keeper derives.
	if pay.PayerAddress != protocol.VaultAddress(pay.Payer) || pay.PayeeAddress != protocol.VaultAddress(pay.Payee) {
		return nil, fmt.Errorf("depot payment address does not match owner")
	}
	return &depotTrade{
		depotTransfer: depotTransfer{payer: pay.PayerAddress, payee: pay.PayeeAddress, amount: pay.Total.String() + pay.Denom,
			paymentIndex: -1},
		typeID: d.TypeID, quantity: d.Quantity,
	}, nil
}

func depotDetail(ev rpc.Event, kind string) (json.RawMessage, error) {
	var raw json.RawMessage
	for _, attr := range ev.Attributes {
		if attr.Key == "eventFleetDepot"+kind+"Detail" {
			if raw != nil {
				return nil, fmt.Errorf("duplicate depot %s detail", kind)
			}
			raw = json.RawMessage(attr.Value)
		}
	}
	return raw, nil
}

func decodeTreasuryTransfer(p rpc.PositionedEvent) (*depotTransfer, error) {
	raw, err := depotDetail(p.Event, "Treasury")
	if err != nil {
		return nil, err
	}
	type detail struct{ PayerAddress, PayeeAddress, Amount, Direction string }
	d, err := payload.DecodeRequired[detail](raw, "payerAddress", "payeeAddress", "amount", "direction")
	if err != nil {
		return nil, err
	}
	coins, err := parseCoins(d.Amount)
	if err != nil || len(coins) == 0 || d.PayerAddress == "" || d.PayeeAddress == "" || d.PayerAddress == d.PayeeAddress || (d.Direction != "fund" && d.Direction != "withdraw") {
		return nil, fmt.Errorf("invalid treasury transfer")
	}
	// Fund can use any guild token. A withdrawal can rescue other currencies.
	var canonical []string
	for i, c := range coins {
		if (i > 0 && coins[i-1].denom >= c.denom) || (d.Direction == "fund" && !strings.HasPrefix(c.denom, "uguild.0-")) {
			return nil, fmt.Errorf("invalid treasury denominations")
		}
		canonical = append(canonical, c.amount+c.denom)
	}
	if strings.Join(canonical, ",") != d.Amount {
		return nil, fmt.Errorf("noncanonical treasury amount")
	}
	return &depotTransfer{payer: d.PayerAddress, payee: d.PayeeAddress, amount: d.Amount, paymentIndex: -1}, nil
}
