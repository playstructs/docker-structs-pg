package ibc_test

import (
	"encoding/hex"
	"fmt"
	"maps"
	"strings"
	"testing"

	"sync-state/internal/ibc"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

const (
	remote   = "Osmo1Receiver"
	amount   = "18446744073709551616"
	voucher9 = "ibc/45C001A5AE212D09879BE4627C45B64D5636086285590D5145A51E18E9D16722"
	voucher7 = "ibc/25418646C017D377ADF3202FF1E43590D0DAE3346E594E8D78176A139A928F88"
	multihop = "ibc/EDB96ECD204DC1020C87574540A0FC1DE71D72D0D65BE48EE086B486C71D46B7"
)

var (
	local  = protocol.ModuleAddress("vault")
	module = protocol.ModuleAddress("transfer")
	escrow = protocol.ModuleAddress("ics20-1\x00transfer/channel-9")
)

func event(kind string, pairs ...string) rpc.Event {
	e := rpc.Event{Type: kind, Attributes: []rpc.Attribute{{Key: "msg_index", Value: "0"}}}
	for i := 0; i < len(pairs); i += 2 {
		e.Attributes = append(e.Attributes, rpc.Attribute{Key: pairs[i], Value: pairs[i+1]})
	}
	return e
}

func bank(from, to, denom string) rpc.Event {
	return event("transfer", "sender", from, "recipient", to, "amount", amount+denom)
}

func core(kind, denom string) rpc.Event {
	src, dst, from, to := "channel-9", "channel-3", local, remote
	if kind == "recv_packet" {
		src, dst, from, to = dst, src, to, from
	}
	pairs := []string{"packet_src_port", "transfer", "packet_dst_port", "transfer", "packet_src_channel", src, "packet_dst_channel", dst, "packet_sequence", "12"}
	if kind == "send_packet" || kind == "recv_packet" {
		wire := fmt.Sprintf(`{"sender":%q,"receiver":%q,"amount":%q,"denom":%q,"memo":"arbitrary"}`, from, to, amount, denom)
		pairs = append(pairs, "packet_data_hex", hex.EncodeToString([]byte(wire)))
	}
	return event(kind, pairs...)
}

func sent(denom string) rpc.Event {
	return event("ibc_transfer", "sender", local, "receiver", remote, "amount", amount, "denom", denom)
}

func received(denom string) rpc.Event {
	return event("fungible_token_packet", "sender", remote, "receiver", local, "amount", amount, "denom", denom, "success", "true")
}

func ack(denom string) rpc.Event {
	return event("fungible_token_packet", "sender", local, "receiver", remote, "amount", amount, "denom", denom, "acknowledgement", `error:"rejected"`)
}

// Synthetic ICS-20 events exercise denom parsing independently of the chain's
// send policy. At v0.24.0 no native Alpha export routes have been approved.
func TestMatchSend(t *testing.T) {
	for _, tc := range []struct{ path, denom, target string }{
		{"ualpha", "ualpha", escrow},
		{"factory/structs1guild/token", "factory/structs1guild/token", escrow},
		{"transfer/channel-9/uatom", voucher9, module},
		{"transfer/channel-7/uatom", voucher7, escrow},
		{"transfer/07-tendermint-0/uatom", "ibc/AA94CCB258D1D17591544A8EDE1CE39BBD53000D07B4289572F216A602ED1858", escrow},
	} {
		t.Run(tc.path, func(t *testing.T) {
			events := []rpc.Event{
				bank(local, "fee-collector", tc.denom), bank(local, tc.target, tc.denom),
				event("message"), core("send_packet", tc.path), event("message"), sent(tc.path),
			}
			want := map[int]ibc.Transfer{3: {EventIndex: 1, Action: "ibc_sent", Local: local, Remote: remote, Denom: tc.denom, Amount: amount}}
			if got := ibc.Match(events); !maps.Equal(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestMatchReceive(t *testing.T) {
	for _, tc := range []struct{ path, denom, from string }{
		{"uatom", voucher9, module},
		{"transfer/channel-7/uatom", multihop, module},
		{"transfer/channel-3/ualpha", "ualpha", escrow},
		{"transfer/channel-3/transfer/channel-7/uatom", voucher7, escrow},
	} {
		t.Run(tc.path, func(t *testing.T) {
			events := []rpc.Event{
				bank("relayer", "fee-collector", tc.denom), core("recv_packet", tc.path), event("message"),
				bank(tc.from, local, tc.denom), received(tc.path), event("message"), event("write_acknowledgement"),
			}
			want := map[int]ibc.Transfer{1: {EventIndex: 3, Action: "ibc_received", Local: local, Remote: remote, Denom: tc.denom, Amount: amount}}
			if got := ibc.Match(events); !maps.Equal(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestMatchLocalAddressCodec(t *testing.T) {
	for _, tc := range []struct {
		wire  string
		valid bool
	}{
		{local, true},
		{strings.ToUpper(local), true},
		{"S" + local[1:], false},
		{local + "x", false},
	} {
		wire := fmt.Sprintf(`{"sender":%q,"receiver":%q,"amount":%q,"denom":"uatom"}`, remote, tc.wire, amount)
		p := core("recv_packet", "uatom")
		p.Attributes[len(p.Attributes)-1].Value = hex.EncodeToString([]byte(wire))
		callback := event("fungible_token_packet", "sender", remote, "receiver", tc.wire, "amount", amount, "denom", "uatom", "success", "true")
		got := ibc.Match([]rpc.Event{p, bank(module, local, voucher9), callback})
		if tc.valid != (len(got) == 1) || tc.valid && (got[0].Local != local || got[0].Remote != remote) {
			t.Fatalf("receiver %q: unexpected match %+v", tc.wire, got)
		}
	}
}

func TestMatchRefunds(t *testing.T) {
	for _, tc := range []struct{ path, denom, from, token string }{
		{"ualpha", "ualpha", escrow, `{"base":"ualpha","trace":null}`},
		{"transfer/channel-9/uatom", voucher9, module, `{"base":"uatom","trace":[{"port_id":"transfer","channel_id":"channel-9"}]}`},
		{"transfer/channel-7/uatom", voucher7, escrow, `{"base":"uatom","trace":[{"port_id":"transfer","channel_id":"channel-7"}]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			b := bank(tc.from, local, tc.denom)
			timeout := event("timeout", "receiver", strings.ToUpper(local), "refund_tokens", fmt.Sprintf(`{"denom":%s,"amount":%q}`, tc.token, amount))
			events := []rpc.Event{
				core("timeout_packet", ""), event("message"), b, timeout,
				core("acknowledge_packet", ""), b, ack(tc.path), event("message"), event("fungible_token_packet", "error", "rejected"),
			}
			want := map[int]ibc.Transfer{
				0: {EventIndex: 2, Action: "ibc_refunded", Local: local, Denom: tc.denom, Amount: amount},
				4: {EventIndex: 5, Action: "ibc_refunded", Local: local, Remote: remote, Denom: tc.denom, Amount: amount},
			}
			if got := ibc.Match(events); !maps.Equal(got, want) {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestMatchEachTransferOnce(t *testing.T) {
	s, c, b := sent("ualpha"), core("send_packet", "ualpha"), bank(local, escrow, "ualpha")
	events := []rpc.Event{b, c, s, c, s, b, c, s}
	want := map[int]ibc.Transfer{
		1: {EventIndex: 0, Action: "ibc_sent", Local: local, Remote: remote, Denom: "ualpha", Amount: amount},
		6: {EventIndex: 5, Action: "ibc_sent", Local: local, Remote: remote, Denom: "ualpha", Amount: amount},
	}
	if got := ibc.Match(events); !maps.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestOmitUnmatched(t *testing.T) {
	s, c, b := sent("ualpha"), core("send_packet", "ualpha"), bank(local, escrow, "ualpha")
	recv, credit, refunded := core("recv_packet", "uatom"), bank(module, local, voucher9), bank(escrow, local, "ualpha")
	ackCore, ackError := core("acknowledge_packet", ""), event("fungible_token_packet", "error", "rejected")
	otherBank := bank(local, escrow, "ualpha")
	otherBank.Attributes[0].Value = "1"
	otherResult := event("fungible_token_packet", "error", "rejected")
	otherResult.Attributes[0].Value = "1"
	duplicate := bank(local, escrow, "ualpha")
	duplicate.Attributes = append(duplicate.Attributes, rpc.Attribute{Key: "amount", Value: amount + "ualpha"})
	badPacket := core("send_packet", "ualpha")
	badPacket.Attributes[len(badPacket.Attributes)-1].Value = "bad"
	missingMessage := core("send_packet", "ualpha")
	missingMessage.Attributes = missingMessage.Attributes[1:]
	wrongPort := core("send_packet", "ualpha")
	wrongPort.Attributes[1].Value = "other"
	for name, events := range map[string][]rpc.Event{
		"no message index": {b, missingMessage, s},
		"wrong port":       {b, wrongPort, s},
		"reverted receive followed by another callback": {recv, credit, event("ibccallbackerror-fungible_token_packet", "ibccallbackerror-error", "rejected"), received("uatom")},
		"quiet":                        nil,
		"wrong sender":                 {bank("relayer", escrow, "ualpha"), c, s},
		"wrong escrow":                 {bank(local, module, "ualpha"), c, s},
		"wrong coin":                   {bank(local, escrow, "uguild"), c, s},
		"wrong amount":                 {event("transfer", "sender", local, "recipient", escrow, "amount", "1ualpha"), c, s},
		"ambiguous":                    {b, b, c, s},
		"duplicate attr":               {duplicate, c, s},
		"wrong message":                {otherBank, c, s},
		"missing callback":             {b, c},
		"missing wire data":            {b, badPacket, s},
		"changed callback":             {b, c, sent("uguild")},
		"wrong order":                  {c, b, s},
		"other core":                   {b, ackCore, c, s},
		"unsuccessful receive":         {recv, credit, event("fungible_token_packet", "success", "false", "error", "rejected")},
		"reverted receive":             {recv, credit, event("ibccallbackerror-fungible_token_packet", "ibccallbackerror-error", "rejected")},
		"missing receive":              {recv, credit, event("write_acknowledgement"), received("uatom")},
		"wrong voucher hash":           {recv, bank(module, local, voucher7), received("uatom")},
		"ack success":                  {ackCore, refunded, ack("ualpha"), event("fungible_token_packet", "success", "\x01")},
		"missing ack":                  {ackCore, refunded, ackError},
		"error in other message":       {ackCore, refunded, ack("ualpha"), otherResult},
		"ack error after other packet": {ackCore, refunded, ack("ualpha"), ackCore, ackError},
		"bad timeout token":            {core("timeout_packet", ""), refunded, event("timeout", "receiver", local, "refund_tokens", "1ualpha")},
	} {
		t.Run(name, func(t *testing.T) {
			if got := ibc.Match(events); len(got) != 0 {
				t.Fatalf("unexpected match %+v", got)
			}
		})
	}
}

func TestMatchBlockBoundary(t *testing.T) {
	const chain = "structstestnet-111"
	events := []rpc.Event{bank(local, escrow, "ualpha"), core("send_packet", "ualpha"), sent("ualpha")}
	results := []rpc.TxResult{{Code: 1, Events: events}, {Events: events}}
	empty := ibc.Transfer{}
	for _, tc := range []struct {
		chain  string
		height int64
		active bool
	}{
		{chain, 4795999, false}, {chain, 4796000, true}, {chain, 4796001, true}, {"other", 4796000, false},
	} {
		m := ibc.MatchBlock(tc.chain, tc.height, results)
		if m.Packet(0, 1) != empty || m.Bank(0, 0) != empty {
			t.Fatal("matched failed transaction")
		}
		want := empty
		if tc.active {
			want = ibc.Transfer{EventIndex: 0, Action: "ibc_sent", Local: local, Remote: remote, Denom: "ualpha", Amount: amount}
		}
		if m.Packet(1, 1) != want || m.Bank(1, 0) != want || m.Packet(1, 0) != empty || m.Bank(1, 1) != empty {
			t.Fatalf("%s %d: incorrect packet or bank index", tc.chain, tc.height)
		}
	}
}

func TestRemotePort(t *testing.T) {
	send := core("send_packet", "transfer/channel-7/uatom")
	send.Attributes[2].Value = "other"
	path := "other/channel-3/transfer/channel-7/uatom"
	recv := core("recv_packet", path)
	recv.Attributes[1].Value = "other"
	events := []rpc.Event{
		bank(local, escrow, voucher7), send, sent("transfer/channel-7/uatom"),
		recv, bank(escrow, local, voucher7), received(path),
	}
	want := map[int]ibc.Transfer{
		1: {EventIndex: 0, Action: "ibc_sent", Local: local, Remote: remote, Denom: voucher7, Amount: amount},
		3: {EventIndex: 4, Action: "ibc_received", Local: local, Remote: remote, Denom: voucher7, Amount: amount},
	}
	if got := ibc.Match(events); !maps.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestMatchSDKAmount(t *testing.T) {
	const maxAmount = "115792089237316195423570985008687907853269984665640564039457584007913129639935"
	const overflow = "115792089237316195423570985008687907853269984665640564039457584007913129639936"
	for _, tc := range []struct {
		raw, decimal string
		valid        bool
	}{
		{"0", "0", false}, {maxAmount, maxAmount, true}, {overflow, overflow, false}, {"0x10", "16", true},
	} {
		timeout := event("timeout", "receiver", local, "refund_tokens", fmt.Sprintf(`{"denom":{"base":"ualpha"},"amount":%q}`, tc.raw))
		transfer := event("transfer", "sender", escrow, "recipient", local, "amount", tc.decimal+"ualpha")
		got := ibc.Match([]rpc.Event{core("timeout_packet", ""), transfer, timeout})
		if (len(got) == 1) != tc.valid || tc.valid && got[0].Amount != tc.decimal {
			t.Fatalf("%s: unexpected match %+v", tc.raw, got)
		}
	}
}

func TestNestedAuthorization(t *testing.T) {
	events := []rpc.Event{bank(strings.ToUpper(local), escrow, "ualpha"), core("send_packet", "ualpha"), sent("ualpha")}
	for i := range events {
		events[i].Attributes = append(events[i].Attributes, rpc.Attribute{Key: "authz_msg_index", Value: "3"}, rpc.Attribute{Key: "authz_msg_index", Value: "7"})
	}
	if got := ibc.Match(events); len(got) != 1 || got[1].Action != "ibc_sent" {
		t.Fatalf("nested transfer lost: %+v", got)
	}
	for i := range events {
		attr := &events[i].Attributes[len(events[i].Attributes)-1]
		attr.Value = "8"
		if got := ibc.Match(events); len(got) != 0 {
			t.Fatalf("borrowed event %d across sibling authorization: %+v", i, got)
		}
		attr.Value = "7"
	}
	events[2].Attributes = append(events[2].Attributes, rpc.Attribute{Key: "amount", Value: amount})
	if got := ibc.Match(events); len(got) != 0 {
		t.Fatalf("accepted repeated amount: %+v", got)
	}
}
