package events

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protowire"

	"sync-state/internal/buffers"
	"sync-state/internal/db"
	"sync-state/internal/ibc"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

const vaultSendAction = "/structs.structs.MsgVaultSend"
const recoverAction = "/structs.structs.MsgProviderRecoverBalance"

// ProjectV024Settlements runs after all typed events in the same block
// transaction. Neither a full recovery nor an outbound transfer's result
// has a dedicated Structs event. Use committed SDK evidence for both.
func ProjectV024Settlements(ctx context.Context, tx pgx.Tx, b BlockContext, rawTxs []string, results []rpc.TxResult, matches ibc.Matches) error {
	chainID, height := b.ChainID, b.Height
	if !protocol.V024Active(chainID, height) {
		return nil
	}
	// MigrateProviderReserves re-emits each legacy provider with its
	// normalized increment and initialized ledger, including held offers.
	if height == protocol.V024TestnetHeight {
		var missing int
		if err := tx.QueryRow(ctx, "SELECT count(*) FROM structs.provider WHERE collateral_reserve IS NULL").Scan(&missing); err != nil {
			return err
		}
		if missing != 0 {
			return fmt.Errorf("v0.24 provider migration: %d providers have no ledger snapshot", missing)
		}
	}
	for i, result := range results {
		if result.Code != 0 {
			continue
		}
		var recoveries, vaultSends map[int]string
		for j, event := range result.Events {
			switch event.Type {
			case "message":
				action := packetAttr(event, "action")
				if action != recoverAction && action != vaultSendAction {
					continue
				}
				claims := &recoveries
				if action == vaultSendAction {
					claims = &vaultSends
				}
				if *claims == nil {
					*claims = make(map[int]string)
				}
				pos, err := rpc.PositionEvent(event, i, j)
				if err != nil || pos.MsgIndex < 0 {
					return fmt.Errorf("%s tx %d missing message index", action, i)
				}
				if _, exists := (*claims)[pos.MsgIndex]; exists {
					return fmt.Errorf("%s tx %d duplicate message %d", action, i, pos.MsgIndex)
				}
				(*claims)[pos.MsgIndex] = ""
			case "structs.structs.EventFleetDepotTreasury":
				pos, err := rpc.PositionEvent(event, i, j)
				raw := packetAttr(event, "eventFleetDepotTreasuryDetail")
				if prev, ok := vaultSends[pos.MsgIndex]; err != nil || !ok || prev != "" || raw == "" {
					return fmt.Errorf("unexpected depot treasury tx %d event %d", i, j)
				}
				vaultSends[pos.MsgIndex] = raw
			case "send_packet", "recv_packet", "acknowledge_packet", "timeout_packet":
				localPort := "packet_src_port"
				if event.Type == "recv_packet" {
					localPort = "packet_dst_port"
				}
				if packetAttr(event, localPort) != "transfer" {
					continue
				}
				if err := recordPacket(ctx, tx, b, i, j, result.Events, matches.Packet(i, j)); err != nil {
					return fmt.Errorf("IBC packet tx %d event %d: %w", i, j, err)
				}
			}
		}
		if len(recoveries) == 0 && len(vaultSends) == 0 {
			continue
		}
		if i >= len(rawTxs) {
			return fmt.Errorf("settlement tx %d missing body", i)
		}
		if len(vaultSends) > 0 {
			if err := checkMessages(rawTxs[i], vaultSendAction, vaultSends, checkVaultSend); err != nil {
				return fmt.Errorf("vault send tx %d: %w", i, err)
			}
		}
		if len(recoveries) == 0 {
			continue
		}
		if err := decodeRecoveryIDs(rawTxs[i], recoveries); err != nil {
			return fmt.Errorf("provider recovery tx %d: %w", i, err)
		}
		// A successful recovery without an incomplete receipt removes the
		// recovery record, even if no balance remained to transfer. Match
		// the exact message so a later call can finish a partial one.
		for msg, id := range recoveries {
			_, err := tx.Exec(ctx, `DELETE FROM structs.provider_recovery WHERE provider_id=$1
				AND NOT EXISTS (SELECT FROM structs.sweep_incomplete
					WHERE chain_id=$2 AND height=$3 AND tx_index=$4 AND msg_index=$5
					  AND provider_id=$1 AND operation='recover')`, id, chainID, height, i, msg)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// The Structs ante handler forbids nested gameplay messages. Read the
// requested top-level TxBody.messages only, without decoding unrelated Anys
// or allocating slices sized by untrusted indexes or length prefixes.
func checkMessages(encoded, action string, claims map[int]string, check func(int, []byte, string) error) error {
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return err
	}
	body, err := requiredWireField(raw, 1) // TxRaw.body_bytes
	if err != nil {
		return err
	}
	checked := 0
	err = walkWireField(body, 1, func(i int, msg []byte) error {
		claim, wanted := claims[i]
		if !wanted {
			return nil
		}
		url, err := requiredWireField(msg, 1)
		if err != nil || string(url) != action {
			return fmt.Errorf("unexpected message type at index %d", i)
		}
		value, err := requiredWireField(msg, 2) // Any.value
		if err != nil {
			return err
		}
		checked++
		return check(i, value, claim)
	})
	if err == nil && checked != len(claims) {
		return fmt.Errorf("missing %s message", action)
	}
	return err
}

func decodeRecoveryIDs(encoded string, ids map[int]string) error {
	return checkMessages(encoded, recoverAction, ids, func(i int, value []byte, _ string) error {
		id, err := requiredWireField(value, 2) // MsgProviderRecoverBalance.providerId
		if err != nil {
			return err
		}
		ids[i] = string(id)
		return nil
	})
}

// The chain's generated decoders overwrite singular strings and bytes on
// each occurrence. Require the final value and validate the entire message.
func requiredWireField(buf []byte, field protowire.Number) ([]byte, error) {
	var value []byte
	err := walkWireField(buf, field, func(_ int, b []byte) error {
		value = b
		return nil
	})
	if err == nil && len(value) == 0 {
		return nil, fmt.Errorf("missing protobuf field %d", field)
	}
	return value, err
}

func walkWireField(buf []byte, field protowire.Number, visit func(int, []byte) error) error {
	index := 0
	for len(buf) > 0 {
		num, typ, n := protowire.ConsumeTag(buf)
		if n < 0 {
			return protowire.ParseError(n)
		}
		buf = buf[n:]
		if num == field {
			if typ != protowire.BytesType {
				return fmt.Errorf("invalid protobuf wire type %d for field %d", typ, field)
			}
			value, size := protowire.ConsumeBytes(buf)
			if size < 0 {
				return protowire.ParseError(size)
			}
			if err := visit(index, value); err != nil {
				return err
			}
			index++
			buf = buf[size:]
		} else {
			size := protowire.ConsumeFieldValue(num, typ, buf)
			if size < 0 {
				return protowire.ParseError(size)
			}
			buf = buf[size:]
		}
	}
	return nil
}

func packetAttr(ev rpc.Event, key string) string {
	for _, attr := range ev.Attributes {
		if attr.Key == key {
			return attr.Value
		}
	}
	return ""
}

// ibc-go emits its transfer callback after the core channel event. A
// successful relayer transaction alone is not evidence of an acknowledgement
// result or refund. Retain unknown states if the callback is absent.
func packetCallback(core rpc.Event, following []rpc.Event) (success, refunded *bool, failure *string) {
	if core.Type == "send_packet" {
		return nil, nil, nil
	}
	source, err := rpc.PositionEvent(core, 0, 0)
	if err != nil {
		return nil, nil, nil
	}
	for _, ev := range following {
		pos, err := rpc.PositionEvent(ev, 0, 0)
		if err != nil || pos.MsgIndex != source.MsgIndex || pos.AuthzPath != source.AuthzPath {
			break
		}
		switch ev.Type {
		case "acknowledge_packet", "timeout_packet", "send_packet", "recv_packet":
			return nil, nil, nil
		case "timeout":
			if core.Type == "timeout_packet" && packetAttr(ev, "refund_tokens") != "" {
				paid := true
				return nil, &paid, nil
			}
		case "ibccallbackerror-fungible_token_packet", "fungible_token_packet":
			if core.Type == "recv_packet" {
				// ibc-go prefixes reverted application events and their
				// attributes on an error acknowledgement.
				prefix := strings.TrimSuffix(ev.Type, "fungible_token_packet")
				reason := packetAttr(ev, prefix+"error")
				ok := packetAttr(ev, prefix+"success")
				if reason != "" {
					accepted := false
					return &accepted, nil, &reason
				}
				if ok == "true" || ok == "false" {
					accepted := ok == "true" && prefix == ""
					return &accepted, nil, nil
				}
			}
			if core.Type == "acknowledge_packet" {
				reason := packetAttr(ev, "error")
				ok, paid := reason == "", reason != ""
				if !ok {
					return &ok, &paid, &reason
				}
				if packetAttr(ev, "success") != "" {
					return &ok, &paid, nil
				}
			}
		}
	}
	return nil, nil, nil
}

func recordPacket(ctx context.Context, tx pgx.Tx, b BlockContext, txIndex, eventIndex int, events []rpc.Event, movement ibc.Transfer) error {
	ev := events[eventIndex]
	pos, err := rpc.PositionEvent(ev, txIndex, eventIndex)
	if err != nil {
		return err
	}
	srcPort, channel := packetAttr(ev, "packet_src_port"), packetAttr(ev, "packet_src_channel")
	dstPort, dstChannel := packetAttr(ev, "packet_dst_port"), packetAttr(ev, "packet_dst_channel")
	timeoutHeight := packetAttr(ev, "packet_timeout_height")
	sequence := packetAttr(ev, "packet_sequence")
	timestamp := packetAttr(ev, "packet_timeout_timestamp")
	if srcPort == "" || channel == "" || dstPort == "" || dstChannel == "" || timeoutHeight == "" {
		return fmt.Errorf("missing transfer channel or timeout")
	}
	if n, err := strconv.ParseUint(sequence, 10, 64); err != nil || n == 0 {
		return fmt.Errorf("invalid packet sequence")
	}
	if _, err := strconv.ParseUint(timestamp, 10, 64); err != nil {
		return fmt.Errorf("invalid timeout timestamp")
	}
	var data []byte
	if ev.Type == "send_packet" || ev.Type == "recv_packet" {
		data, err = hex.DecodeString(packetAttr(ev, "packet_data_hex"))
		if err != nil || (len(data) == 0 && ev.Type == "send_packet") {
			return fmt.Errorf("missing or malformed packet data")
		}
	}
	success, refunded, failure := packetCallback(ev, events[eventIndex+1:])
	if failure != nil {
		*failure = db.MirrorText(*failure)
	}
	var ledgerIndex *int
	var denom, remote, local, amount *string
	if movement.Action != "" {
		leg := 1
		if movement.Action == "ibc_sent" {
			leg = 0
		}
		idx := buffers.EncodeLedgerEventIndex(movement.EventIndex, leg)
		ledgerIndex, denom, local, amount = &idx, &movement.Denom, &movement.Local, &movement.Amount
		// Acknowledgements may lack raw packet data. Keep the remote
		// identity reversible even when the counterparty included NUL.
		if movement.Remote != "" {
			encoded := db.MirrorText(movement.Remote)
			remote = &encoded
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO structs.ibc_packet_event
		(chain_id,height,tx_index,msg_index,event_index,source_channel,sequence,destination_port,
		 destination_channel,timeout_height,timeout_timestamp,packet_data,kind,ack_success,ack_error,refunded,
		 block_time,ledger_event_index,local_denom,remote_address,source_port,local_address,local_amount)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23)
		ON CONFLICT (chain_id,height,tx_index,event_index) DO NOTHING`, b.ChainID, b.Height, txIndex, pos.MsgIndex, eventIndex, channel, sequence, dstPort,
		dstChannel, timeoutHeight, timestamp, data, ev.Type, success, failure, refunded, b.BlockTime, ledgerIndex, denom, remote, srcPort, local, amount)
	return err
}
