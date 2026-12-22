package events

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/bank"
	"sync-state/internal/buffers"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

const (
	ibcLocal   = "structs14j8q4qwuv95awcd4s8v8fycprvclqqa28rn3xt"
	ibcRemote  = "remote-recipient"
	ibcChannel = "channel-990678"
)

func ibcLedgerBlock() []rpc.TxResult {
	module := protocol.ModuleAddress("transfer")
	outbound := "transfer/" + ibcChannel + "/uosmo"
	coin := fmt.Sprintf("7ibc/%X", sha256.Sum256([]byte(outbound)))
	voucher := fmt.Sprintf("ibc/%X", sha256.Sum256([]byte("transfer/"+ibcChannel+"/uatom")))
	event := func(kind string, fields ...string) rpc.Event {
		return packetTestEvent(kind, append(fields, "msg_index", "0")...)
	}
	packet := func(kind, seq string) rpc.Event {
		src, dst, from, to, denom := ibcChannel, "channel-7", ibcLocal, ibcRemote, outbound
		if kind == "recv_packet" {
			src, dst, from, to, denom = dst, src, to, strings.ToUpper(from), "uatom"
		}
		attrs := []string{"packet_src_port", "transfer", "packet_dst_port", "transfer",
			"packet_src_channel", src, "packet_dst_channel", dst, "packet_sequence", seq,
			"packet_timeout_height", "0-0", "packet_timeout_timestamp", "18446744073709551615"}
		if kind == "send_packet" || kind == "recv_packet" {
			data := fmt.Sprintf(`{"amount":"7","denom":"%s","sender":"%s","receiver":"%s"}`, denom, from, to)
			attrs = append(attrs, "packet_data_hex", hex.EncodeToString([]byte(data)))
		}
		return event(kind, attrs...)
	}
	send := func(seq string) rpc.TxResult {
		return rpc.TxResult{Events: []rpc.Event{
			event("transfer", "sender", ibcLocal, "recipient", module, "amount", coin),
			event("burn", "burner", module, "amount", coin),
			packet("send_packet", seq),
			event("ibc_transfer", "sender", ibcLocal, "receiver", ibcRemote, "amount", "7", "denom", outbound),
		}}
	}
	mint := event("coinbase", "minter", module, "amount", coin)
	refund := event("transfer", "sender", module, "recipient", ibcLocal, "amount", coin)
	ack := event("fungible_token_packet", "acknowledgement", "ack", "sender", ibcLocal, "receiver", ibcRemote, "amount", "7", "denom", outbound)
	failed := send("4")
	failed.Code = 1
	failed.Events = failed.Events[2:]
	return []rpc.TxResult{
		send("1"), send("2"), send("3"),
		{Events: []rpc.Event{packet("acknowledge_packet", "1"), ack, event("fungible_token_packet", "success", "\x01")}},
		{Events: []rpc.Event{packet("acknowledge_packet", "2"), mint, refund, ack, event("fungible_token_packet", "error", "rejected")}},
		{Events: []rpc.Event{packet("timeout_packet", "3"), mint, refund,
			event("timeout", "receiver", ibcLocal, "refund_tokens", `{"denom":{"base":"uosmo","trace":[{"port_id":"transfer","channel_id":"channel-990678"}]},"amount":"7"}`)}},
		{Events: []rpc.Event{packet("recv_packet", "1"), event("coinbase", "minter", module, "amount", "7"+voucher),
			event("transfer", "sender", module, "recipient", ibcLocal, "amount", "7"+voucher),
			event("fungible_token_packet", "sender", ibcRemote, "receiver", strings.ToUpper(ibcLocal), "amount", "7", "denom", "uatom", "success", "true")}},
		{Events: []rpc.Event{packet("recv_packet", "2"),
			event("ibccallbackerror-fungible_token_packet", "ibccallbackerror-success", "false", "ibccallbackerror-error", "invalid receiver")}},
		failed,
	}
}

// The user-side action is the only difference from ordinary bank processing.
// Check every leg, including module entries, minting and burning.
func TestV024IBCLedgerBoundary(t *testing.T) {
	b := bctx()
	results := ibcLedgerBlock()
	h := int64(protocol.V024TestnetHeight)
	legacy := buffers.New()
	if err := bank.ProcessBlock(legacy, h-1, b.BlockTime, providerTestChain, nil, results); err != nil {
		t.Fatal(err)
	}
	if len(legacy.Ledger) != 18 {
		t.Fatalf("unexpected v0.23 legs: %+v", legacy.Ledger)
	}
	actions := map[int]string{0: "ibc_sent", 1: "ibc_sent", 2: "ibc_sent", 4: "ibc_refunded", 5: "ibc_refunded", 6: "ibc_received"}
	for i, row := range legacy.Ledger {
		if row.Action != "sent" && row.Action != "received" && row.Action != "minted" && row.Action != "burned" {
			t.Fatal(row)
		}
		legacy.Ledger[i].BlockHeight = h
		if row.Address == ibcLocal {
			legacy.Ledger[i].Action = actions[row.TxIndex]
		}
	}
	replay := buffers.New()
	if err := bank.ProcessBuffer(replay, b.BlockTime, providerTestChain, bank.Capture(h, nil, results)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(legacy.Ledger, replay.Ledger) {
		t.Fatalf("unexpected replay at H: %+v", replay.Ledger)
	}
}

func TestV024IBCLedgerIntegration(t *testing.T) {
	inTx(t, connect(t), func(tx pgx.Tx) {
		ctx := context.Background()
		b := bctx()
		b.ChainID, b.Height = providerTestChain, protocol.V024TestnetHeight+1
		results := ibcLedgerBlock()
		for replay := 0; replay < 2; replay++ {
			block, err := bank.MatchBlock(b.ChainID, b.Height, nil, results)
			if err != nil {
				t.Fatal(err)
			}
			if err := ProjectV024Settlements(ctx, tx, b, nil, results, block.Packets); err != nil {
				t.Fatal(err)
			}
			buf := buffers.New()
			if err := block.Process(buf, b.BlockTime); err != nil {
				t.Fatal(err)
			}
			if err := buf.ValidateExistingLedger(ctx, tx); err != nil {
				t.Fatal(err)
			}
			deltas, err := buf.Flush(ctx, tx)
			if err != nil || (replay > 0 && len(deltas) != 0) {
				t.Fatalf("flush %d: %v %+v", replay, err, deltas)
			}
		}
		var ok bool
		err := tx.QueryRow(ctx, `SELECT count(*)=6 AND bool_and(remote_address=$1 AND amount_p=7)
          AND count(*) FILTER (WHERE action='ibc_sent' AND direction='debit')=3
          AND count(*) FILTER (WHERE action='ibc_sent' AND ack_success AND NOT refunded)=1
          AND count(*) FILTER (WHERE action='ibc_refunded' AND direction='credit' AND refunded)=2
          AND bool_or(action='ibc_refunded' AND ack_error='rejected')
          AND bool_or(action='ibc_refunded' AND kind='timeout_packet' AND ack_success IS NULL)
          AND bool_or(action='ibc_received' AND denom LIKE 'ibc/%' AND ack_success)
          AND sum(CASE direction WHEN 'credit' THEN amount_p ELSE -amount_p END) FILTER (WHERE action<>'ibc_received')=-7
          AND count(DISTINCT denom)=2 AND bool_and(denom LIKE 'ibc/%')
          FROM view.ibc_ledger WHERE address=$2 AND time=$3`, ibcRemote, ibcLocal, b.BlockTime).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("wrong local ledger or packet link: %v", err)
		}
		err = tx.QueryRow(ctx, `SELECT count(*)=8 AND bool_or(kind='recv_packet' AND NOT ack_success
            AND ack_error='invalid receiver' AND ledger_event_index IS NULL)
            FROM structs.ibc_packet_event WHERE chain_id=$1 AND block_time=$2`, b.ChainID, b.BlockTime).Scan(&ok)
		if err != nil || !ok {
			t.Fatalf("bad packet or receipt count: %v", err)
		}
	})
}
