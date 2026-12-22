// Package ibc correlates ICS-20 callbacks with the local bank movements they caused.
package ibc

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"github.com/cosmos/btcutil/bech32"

	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// Transfer describes the local side only. EventIndex refers to the bank transfer.
// Timeout callbacks omit the remote address, so Remote is empty for those refunds.
type Transfer struct {
	EventIndex                           int
	Action, Local, Remote, Denom, Amount string
}

// Match takes one successful transaction's original events. Keys are raw core
// packet event indices. ibc-go v10 emits the bank transfer before send_packet,
// or between a receive/refund core event and its application callback. Windows
// end at a message, core or callback boundary, so a transfer is used at most once.
func Match(events []rpc.Event) map[int]Transfer {
	var matches map[int]Transfer
	for i, e := range events {
		switch e.Type {
		case "send_packet", "recv_packet", "acknowledge_packet", "timeout_packet":
		default:
			continue
		}
		msg := message(e)
		if msg.index < 0 {
			continue
		}
		end := boundary(events, i, msg, 1)
		if end == len(events) || message(events[end]) != msg {
			continue
		}
		core := attrs(e)
		p, ok := packetData(core, e.Type, events, end, msg)
		if !ok {
			continue
		}
		t, account, ok := p.localTransfer(core, e.Type)
		if !ok {
			continue
		}
		start, sender, recipient := i+1, account, t.Local
		if e.Type == "send_packet" {
			start, end = boundary(events, i, msg, -1)+1, i
			sender, recipient = t.Local, account
		}
		index := bankIndex(events, start, end, sender, recipient, t.Amount+t.Denom)
		if index >= 0 {
			if matches == nil {
				matches = make(map[int]Transfer)
			}
			t.EventIndex = index
			matches[i] = t
		}
	}
	return matches
}

func bankIndex(events []rpc.Event, start, end int, sender, recipient, coin string) int {
	index := -1
	for j := start; j < end; j++ {
		if events[j].Type != "transfer" {
			continue
		}
		a := attrs(events[j])
		if protocol.LocalAddress(a["sender"]) == sender && protocol.LocalAddress(a["recipient"]) == recipient && a["amount"] == coin {
			if index != -1 {
				return -1 // ambiguous
			}
			index = j
		}
	}
	return index
}

type messageScope struct {
	index int
	authz string
}

func message(e rpc.Event) messageScope {
	p, err := rpc.PositionEvent(e, 0, 0)
	if err != nil {
		return messageScope{index: -1}
	}
	return messageScope{p.MsgIndex, p.AuthzPath}
}

func boundary(events []rpc.Event, i int, msg messageScope, step int) int {
	for i += step; i >= 0 && i < len(events); i += step {
		if message(events[i]) != msg {
			break
		}
		switch events[i].Type {
		case "send_packet", "recv_packet", "acknowledge_packet", "timeout_packet", "write_acknowledgement",
			"ibc_transfer", "fungible_token_packet", "ibccallbackerror-fungible_token_packet", "timeout":
			return i
		}
	}
	return i
}

func attrs(e rpc.Event) map[string]string {
	a := make(map[string]string, len(e.Attributes))
	for _, attr := range e.Attributes {
		if attr.Key == "authz_msg_index" {
			continue // retained by messageScope
		}
		if _, duplicate := a[attr.Key]; duplicate {
			return nil
		}
		a[attr.Key] = attr.Value
	}
	return a
}

type packet struct {
	Sender, Receiver, Denom, Amount string
}

func packetData(core map[string]string, kind string, events []rpc.Event, end int, msg messageScope) (packet, bool) {
	callback := events[end]
	a := attrs(callback)
	p := packet{a["sender"], a["receiver"], a["denom"], a["amount"]}
	switch kind {
	case "send_packet", "recv_packet":
		if kind == "send_packet" && callback.Type != "ibc_transfer" ||
			kind == "recv_packet" && (callback.Type != "fungible_token_packet" || a["success"] != "true" || a["error"] != "") {
			return packet{}, false
		}
		data, err := hex.DecodeString(core["packet_data_hex"])
		var wire packet
		return p, err == nil && json.Unmarshal(data, &wire) == nil && wire == p
	case "acknowledge_packet":
		// The packet fields and the result/error are separate callback events.
		if callback.Type != "fungible_token_packet" || a["acknowledgement"] == "" {
			return packet{}, false
		}
		result := boundary(events, end, msg, 1)
		if result >= len(events) || events[result].Type != "fungible_token_packet" || message(events[result]) != msg {
			return packet{}, false
		}
		outcome := attrs(events[result])
		return p, outcome["error"] != "" && outcome["success"] == ""
	case "timeout_packet":
		// v10 emits a single transfer.types.Token, with a structured denom.
		var token struct {
			Amount string
			Denom  struct {
				Base  string
				Trace []struct {
					Port    string `json:"port_id"`
					Channel string `json:"channel_id"`
				}
			}
		}
		if callback.Type != "timeout" || json.Unmarshal([]byte(a["refund_tokens"]), &token) != nil || token.Denom.Base == "" {
			return packet{}, false
		}
		var path strings.Builder
		for _, hop := range token.Denom.Trace {
			if hop.Port == "" || !traceID(hop.Channel) {
				return packet{}, false
			}
			path.WriteString(hop.Port + "/" + hop.Channel + "/")
		}
		path.WriteString(token.Denom.Base)
		return packet{Sender: a["receiver"], Denom: path.String(), Amount: token.Amount}, true
	}
	return packet{}, false
}

var transferModule = protocol.ModuleAddress("transfer")

// ICS-20 echoes the wire address while bank events use the SDK's canonical
// encoding. Match the local codec's Bech32 limit, prefix and address length.
// Counterparty addresses belong to another chain and stay byte-for-byte intact.
func localAddress(wire string) (string, bool) {
	hrp, words, err := bech32.Decode(wire, 1023)
	if err != nil || hrp != "structs" {
		return "", false
	}
	data, err := bech32.ConvertBits(words, 5, 8, false)
	if err != nil || len(data) == 0 || len(data) > 255 {
		return "", false
	}
	address, err := bech32.EncodeFromBase256(hrp, data)
	return address, err == nil
}

// localTransfer mirrors ibc-go transfer/keeper/relay.go. The counterparty is
// the transfer module for mint/burn and the channel escrow for lock/unlock.
func (p packet) localTransfer(core map[string]string, kind string) (Transfer, string, bool) {
	src, dst := core["packet_src_port"], core["packet_dst_port"]
	srcChannel, dstChannel := core["packet_src_channel"], core["packet_dst_channel"]
	if src == "" || dst == "" || srcChannel == "" || dstChannel == "" ||
		p.Sender == "" || (p.Receiver == "" && kind != "timeout_packet") || p.Denom == "" {
		return Transfer{}, "", false
	}
	// Match sdkmath.NewIntFromString, including its 256-bit bound.
	amount, ok := new(big.Int).SetString(p.Amount, 0)
	if !ok || amount.Sign() <= 0 || amount.BitLen() > 256 {
		return Transfer{}, "", false
	}
	t := Transfer{Action: "ibc_refunded", Local: p.Sender, Remote: p.Receiver, Amount: amount.String()}
	// The handshake constrains the local port only.
	localPort, channel := src, srcChannel
	path, returning := strings.CutPrefix(p.Denom, src+"/"+srcChannel+"/")
	module := returning
	if kind == "recv_packet" {
		t.Action, t.Local, t.Remote = "ibc_received", p.Receiver, p.Sender
		localPort, channel, module = dst, dstChannel, !returning
		if !returning {
			path = dst + "/" + dstChannel + "/" + p.Denom
		}
	} else {
		path = p.Denom
		if kind == "send_packet" {
			t.Action = "ibc_sent"
		}
	}
	t.Local, ok = localAddress(t.Local)
	if !ok || localPort != "transfer" || path == "" {
		return Transfer{}, "", false
	}
	t.Denom = bankDenom(path)
	if module {
		return t, transferModule, true
	}
	// GetEscrowAddress uses the same truncated SHA-256 and Bech32 encoding
	// as ModuleAddress, with the ICS-20 version and a NUL before the path.
	return t, protocol.ModuleAddress("ics20-1\x00transfer/" + channel), true
}

// ibc-go's ExtractDenomFromPath accepts both channel and client identifiers.
// Native denominations such as factory/<address>/<subdenom> also contain '/'.
var clientID = regexp.MustCompile(`^\w+([\w-]+\w)?-[0-9]{1,20}$`)

func traceID(id string) bool {
	if id == "09-localhost" {
		return true
	}
	if !clientID.MatchString(id) {
		return false
	}
	_, err := strconv.ParseUint(id[strings.LastIndexByte(id, '-')+1:], 10, 64)
	return err == nil
}

func bankDenom(path string) string {
	_, rest, _ := strings.Cut(path, "/")
	if id, _, ok := strings.Cut(rest, "/"); ok && traceID(id) {
		return fmt.Sprintf("ibc/%X", sha256.Sum256([]byte(path)))
	}
	return path
}
