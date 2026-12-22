package events

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/db"
	"sync-state/internal/ibc"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

func packetTestEvent(kind string, fields ...string) rpc.Event {
	ev := rpc.Event{Type: kind}
	for i := 0; i < len(fields); i += 2 {
		ev.Attributes = append(ev.Attributes, rpc.Attribute{Key: fields[i], Value: fields[i+1]})
	}
	return ev
}

func TestV024IBCCallbackEvidence(t *testing.T) {
	ack := packetTestEvent("acknowledge_packet", "msg_index", "0")
	ok := packetTestEvent("fungible_token_packet", "success", "\x01", "msg_index", "0")
	fail := packetTestEvent("fungible_token_packet", "error", "rejected", "msg_index", "0")
	wrong := packetTestEvent("fungible_token_packet", "success", "\x01", "msg_index", "1")
	if success, refunded, reason := packetCallback(ack, []rpc.Event{ok}); success == nil || !*success || refunded == nil || *refunded || reason != nil {
		t.Error("successful acknowledgement mishandled")
	}
	if success, refunded, reason := packetCallback(ack, []rpc.Event{fail}); success == nil || *success || refunded == nil || !*refunded || reason == nil || *reason != "rejected" {
		t.Error("negative acknowledgement mishandled")
	}
	for _, other := range [][]rpc.Event{nil, {wrong}, {ack, ok}} {
		if success, refunded, _ := packetCallback(ack, other); success != nil || refunded != nil {
			t.Error("inferred transfer outcome from another packet")
		}
	}
}

func TestV024IBCIntegration(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx := context.Background()
		packet := func(kind, sequence string) rpc.Event {
			return packetTestEvent(kind, "packet_src_port", "transfer", "packet_src_channel", "channel-990670",
				"packet_dst_port", "transfer", "packet_dst_channel", "channel-7", "packet_sequence", sequence,
				"packet_timeout_height", "0-0", "packet_timeout_timestamp", "18446744073709551615",
				"packet_data_hex", "7b7d", "msg_index", "0")
		}
		results := []rpc.TxResult{
			{Events: []rpc.Event{packet("send_packet", "18446744073709551615")}},
			{Events: []rpc.Event{packet("acknowledge_packet", "18446744073709551615"),
				packetTestEvent("fungible_token_packet", "acknowledgement", "ack", "msg_index", "0"),
				packetTestEvent("fungible_token_packet", "error", "rejected", "msg_index", "0")}},
			{Events: []rpc.Event{packet("timeout_packet", "2"),
				packetTestEvent("timeout", "refund_tokens", "refund", "msg_index", "0")}},
			{Code: 1, Events: []rpc.Event{packet("send_packet", "3")}},
			{Events: []rpc.Event{packet("acknowledge_packet", "4"),
				packetTestEvent("fungible_token_packet", "error", "counterparty\x00failed", "msg_index", "0")}},
		}
		for _, h := range []int64{protocol.V024TestnetHeight - 1, protocol.V024TestnetHeight + 1, protocol.V024TestnetHeight + 1} {
			if err := ProjectV024Settlements(ctx, tx, BlockContext{ChainID: providerTestChain, Height: h, BlockTime: bctx().BlockTime}, nil, results, ibc.MatchBlock(providerTestChain, h, results)); err != nil {
				t.Fatal(err)
			}
		}
		var ok bool
		err := tx.QueryRow(ctx, `SELECT count(*)=4 AND
			bool_or(kind='acknowledge_packet' AND sequence=4 AND NOT ack_success AND refunded AND ack_error=$1) AND
			bool_or(kind='send_packet' AND packet_data=decode('7b7d','hex')
				AND timeout_timestamp=18446744073709551615 AND refunded IS NULL) AND
			bool_or(kind='acknowledge_packet' AND sequence=18446744073709551615
				AND NOT ack_success AND ack_error='rejected' AND refunded) AND
			bool_or(kind='timeout_packet' AND sequence=2 AND ack_success IS NULL AND refunded)
			FROM structs.ibc_packet_event WHERE source_channel='channel-990670'`, db.MirrorText("counterparty\x00failed")).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("missing or duplicate packet evidence: %v", err)
		}
	})
}

func TestNestedPacketCallbackScopes(t *testing.T) {
	core := packetTestEvent("acknowledge_packet", "msg_index", "0", "authz_msg_index", "1", "authz_msg_index", "3")
	result := packetTestEvent("fungible_token_packet", "success", "\x00", "msg_index", "0", "authz_msg_index", "1", "authz_msg_index", "3")
	if success, refunded, _ := packetCallback(core, []rpc.Event{result}); success == nil || !*success || refunded == nil || *refunded {
		t.Fatal("ignored successful binary acknowledgement")
	}
	result.Attributes[len(result.Attributes)-1].Value = "4"
	if success, refunded, _ := packetCallback(core, []rpc.Event{result}); success != nil || refunded != nil {
		t.Fatal("used callback from a sibling authorization")
	}
}
