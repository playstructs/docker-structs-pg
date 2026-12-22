package bank

import (
	"fmt"
	"time"

	"sync-state/internal/buffers"
	"sync-state/internal/ibc"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// ProcessBlock is the Go port of cache.PROCESS_BLOCK_LEDGER. It walks the
// finalize_block events and each tx's events in order, pushing
// structs.ledger / structs.defusion rows for the 10 bank/staking event
// types and matched depot shipments into buf. Rows are flushed via
// buf.Flush(ctx, tx) at end-of-block / end-of-window.
//
// All rows use height/blockTime instead of NOW(), matching the
// ledger-handler convention from Phase 5 (replay-safe + correct
// hypertable partitioning).
//
// Cross-event correlation is scoped to execution phase and message, with
// matching address/amount or staking operation evidence. Financial source
// coordinates remain the original unfiltered RPC ordinals.
func ProcessBlock(
	buf *buffers.Buffer,
	height int64,
	blockTime time.Time,
	chainID string,
	finalize []rpc.Event,
	txResults []rpc.TxResult,
) error {
	block, err := MatchBlock(chainID, height, finalize, txResults)
	if err != nil {
		return err
	}
	return block.Process(buf, blockTime)
}

// MatchedBlock shares the original ordering and verified bank links across
// event dispatch, settlement projection and ledger processing.
type MatchedBlock struct {
	Ordered []rpc.PositionedEvent
	Packets ibc.Matches
	chainID string
	height  int64
	trades  map[int]*depotTrade
	results []rpc.TxResult
}

func MatchBlock(chainID string, height int64, finalize []rpc.Event, txResults []rpc.TxResult) (*MatchedBlock, error) {
	ordered, err := rpc.OrderedEvents(finalize, txResults)
	if err != nil {
		return nil, err
	}
	block := &MatchedBlock{Ordered: ordered, chainID: chainID, height: height, results: txResults}
	if protocol.V024Active(chainID, height) {
		block.trades, err = matchDepotTrades(ordered, txResults)
		if err != nil {
			return nil, err
		}
	}
	block.Packets = ibc.MatchBlock(chainID, height, txResults)
	return block, nil
}

// DepotPaymentIndex returns the original bank event ordinal for a shipment.
func (block *MatchedBlock) DepotPaymentIndex(i int) *int {
	if trade := block.trades[i]; trade != nil && block.Ordered[i].Event.Type != "transfer" {
		return &trade.paymentIndex
	}
	return nil
}

func (block *MatchedBlock) Process(buf *buffers.Buffer, blockTime time.Time) error {
	ordered, trades := block.Ordered, block.trades
	chainID, height := block.chainID, block.height
	var migration map[int]bool
	if height == protocol.V024TestnetHeight && protocol.V024Active(chainID, height) {
		var err error
		migration, err = migrationTransfers(ordered)
		if err != nil {
			return err
		}
	}
	type scope struct {
		phase   rpc.ExecutionPhase
		tx, msg int
		authz   string
	}
	groups := make(map[scope][]rpc.Event)
	indices := make([]int, len(ordered))
	v024 := protocol.V024Active(chainID, height)
	var refinements map[scope][]bool
	for i, p := range ordered {
		key := scope{p.Phase, p.TxIndex, p.MsgIndex, p.AuthzPath}
		if v024 && p.Event.Type == "structs.structs.EventAlphaRefine" {
			if p.TxIndex >= 0 && block.results[p.TxIndex].Code != 0 {
				// A failed message's receipt cannot suppress a fee transfer.
				continue
			}
			if p.TxIndex < 0 || p.MsgIndex < 0 {
				return fmt.Errorf("refinement missing transaction or message coordinate")
			}
			if refinements == nil {
				refinements = make(map[scope][]bool)
			}
			refinements[key] = nil
		}
		indices[i] = len(groups[key])
		groups[key] = append(groups[key], p.Event)
	}
	for key := range refinements {
		refinements[key] = make([]bool, len(groups[key]))
		if err := verifyRefinements(groups[key], refinements[key]); err != nil {
			return fmt.Errorf("refinement tx=%d msg=%d: %w", key.tx, key.msg, err)
		}
	}
	for i, p := range ordered {
		if !IsBankEventType(p.Event.Type) {
			if trade := trades[i]; trade != nil {
				trade.appendShipment(buf, chainID, height, blockTime, p)
			}
			continue
		}
		// Fees survive a failed transaction. Staking operations do not.
		if p.TxIndex >= 0 && block.results[p.TxIndex].Code != 0 && isStakingEvent(p.Event.Type) {
			continue
		}
		key := scope{p.Phase, p.TxIndex, p.MsgIndex, p.AuthzPath}
		id := eventIdent{ChainID: chainID, TxIndex: p.TxIndex, EventIndex: p.EventIndex, CorrelationIndex: indices[i]}
		id.migrationTransfer = p.Phase == rpc.PreBlock && migration[p.EventIndex]
		id.depotTrade = trades[i] != nil
		if p.Event.Type == "transfer" && p.Phase == rpc.Transaction {
			id.packet = block.Packets.Bank(p.TxIndex, p.EventIndex)
			if matches := refinements[key]; matches != nil {
				id.refinement = matches[id.CorrelationIndex]
			}
		}
		if err := processEvent(buf, height, blockTime, id, p.Event, groups[key]); err != nil {
			return fmt.Errorf("phase=%d tx=%d event=%d %s: %w", p.Phase, p.TxIndex, p.EventIndex, p.Event.Type, err)
		}
	}
	return nil
}

// ProcessBuffer retains the original stream and coordinates, just like ingest.
func ProcessBuffer(buf *buffers.Buffer, blockTime time.Time, chainID string, evBuf EventBuffer) error {
	txs := make([]rpc.TxResult, len(evBuf.Txs))
	if protocol.V024Active(chainID, evBuf.Height) && len(evBuf.TxCodes) != len(txs) {
		return fmt.Errorf("bank event buffer missing transaction results")
	}
	for i, evs := range evBuf.Txs {
		txs[i].Events = evs
		if i < len(evBuf.TxCodes) {
			txs[i].Code = evBuf.TxCodes[i]
		}
	}
	return ProcessBlock(buf, evBuf.Height, blockTime, chainID, evBuf.Finalize, txs)
}

// Coin expansion never changes source coordinates or semantic leg numbers.
// Denomination is the extra dimension in the paired ledger uniqueness key.
func processEvent(buf *buffers.Buffer, height int64, t time.Time, id eventIdent, event rpc.Event, group []rpc.Event) error {
	coins, err := eventCoins(event)
	if err != nil {
		return err
	}
	if err := validateBankAddresses(event, id.migrationTransfer, !protocol.V024Active(id.ChainID, height)); err != nil {
		return err
	}
	switch event.Type {
	case "delegate", "create_validator", "complete_unbonding":
		if len(coins) == 0 && event.Type == "complete_unbonding" {
			return nil // empty or fully slashed completion
		}
		if len(coins) != 1 || coins[0].denom != "ualpha" {
			return fmt.Errorf("expected one positive native staking amount")
		}
		before := group[:id.CorrelationIndex]
		if event.Type == "complete_unbonding" {
			return handleCompleteUnbonding(buf, height, t, id, event, before, coins[0])
		}
		return handleDelegate(buf, height, t, id, event, before, coins[0])
	}
	for _, coin := range coins {
		ev := event
		ev.Attributes = append([]rpc.Attribute(nil), event.Attributes...)
		for i := range ev.Attributes {
			if ev.Attributes[i].Key == "amount" {
				ev.Attributes[i].Value = coin.amount + coin.denom
			}
		}
		switch ev.Type {
		case "transfer":
			err = handleTransfer(buf, height, t, id, ev, group)
		case "coinbase":
			err = handleCoinbase(buf, height, t, id, ev)
		case "burn":
			err = handleBurn(buf, height, t, id, ev)
		case "redelegate":
			err = handleRedelegate(buf, height, t, id, ev, group)
		case "complete_redelegation":
			err = handleCompleteRedelegation(buf, height, t, id, ev)
		case "unbond":
			err = handleUnbond(buf, height, t, id, ev)
		case "cancel_unbond":
			err = handleCancelUnbond(buf, height, t, id, ev)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// eventIdent is the chain coordinate of the event producing ledger rows.
// MsgIndex is always -1 for bank events (they are not proto message
// indexes). EventIndex is the in-block event offset; legs are encoded
// via buffers.EncodeLedgerEventIndex.
type eventIdent struct {
	packet            ibc.Transfer
	migrationTransfer bool
	depotTrade        bool
	refinement        bool
	ChainID           string
	TxIndex           int
	EventIndex        int
	CorrelationIndex  int // position within the same execution phase/message; never persisted
}

// --- buffer helpers ----------------------------------------------------

// pushLedger appends one structs.ledger row with the given counterparty
// and source-event identity. Use pushLedgerNoCp for actions without a
// counterparty (coinbase, burn).
func pushLedger(buf *buffers.Buffer, id eventIdent, leg int, address, counterparty, amount string, h int64, t time.Time, action, direction, denom string) {
	buf.Ledger = append(buf.Ledger, buffers.LedgerRow{
		Address:      address,
		Counterparty: counterparty,
		AmountP:      amount,
		BlockHeight:  h,
		Time:         t,
		Action:       action,
		Direction:    direction,
		Denom:        denom,
		ChainID:      id.ChainID,
		TxIndex:      id.TxIndex,
		MsgIndex:     -1,
		EventIndex:   buffers.EncodeLedgerEventIndex(id.EventIndex, leg),
	})
}

func pushLedgerNoCp(buf *buffers.Buffer, id eventIdent, leg int, address, amount string, h int64, t time.Time, action, direction, denom string) {
	pushLedger(buf, id, leg, address, "", amount, h, t, action, direction, denom)
}

func pushDefusion(buf *buffers.Buffer, id eventIdent, height int64, sourceValidator, validatorAddr, delegatorAddr, defusionType, amount, denom string, completed, created time.Time) {
	buf.Defusion = append(buf.Defusion, buffers.DefusionRow{
		ChainID:                id.ChainID,
		BlockHeight:            height,
		TxIndex:                id.TxIndex,
		EventIndex:             id.EventIndex,
		SourceValidatorAddress: sourceValidator,
		ValidatorAddress:       validatorAddr,
		DelegatorAddress:       delegatorAddr,
		DefusionType:           defusionType,
		AmountP:                amount,
		Denom:                  denom,
		CompletedAt:            completed,
		CreatedAt:              created,
	})
}

// parseChainTime accepts either RFC3339Nano (the canonical Cosmos format
// for completion_time) or RFC3339. Returns the value in UTC.
func parseChainTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

// --- attribute helpers -------------------------------------------------

// parseAmountDenom is used only after processEvent expands a validated coin set.
func parseAmountDenom(s string) (amount, denom string, ok bool) {
	coins, err := parseCoins(s)
	if err != nil || len(coins) != 1 {
		return "", "", false
	}
	return coins[0].amount, coins[0].denom, true
}

// findAttr returns the first attribute with key `k`, or "" if absent.
// Bank events tend to have unique keys per event so first-match is
// sufficient.
func findAttr(ev rpc.Event, k string) string {
	value, _ := lookupAttr(ev, k)
	return value
}

func lookupAttr(ev rpc.Event, k string) (string, bool) {
	for _, a := range ev.Attributes {
		if a.Key == k {
			switch k {
			case "sender", "recipient", "spender", "receiver", "minter", "burner", "delegator", "validator", "source_validator", "destination_validator":
				return protocol.LocalAddress(a.Value), true
			}
			return a.Value, true
		}
	}
	return "", false
}

// findAmount reads one normalized coin after processEvent has validated the
// required amount and expanded the full set. Empty sets never reach handlers.
func findAmount(ev rpc.Event) (amount, denom string, ok bool) {
	return parseAmountDenom(findAttr(ev, "amount"))
}

// handleTransfer ports the WHEN 'transfer' branch (cache-system.sql:1433-1452).
// 2 ledger rows: sender 'sent' debit + recipient 'received' credit.
//
// Struct infusion txs are an exception: emitInfusionLedger already records
// the player debit, so skip the sender 'sent' row but keep 'received' on the
// escrow pool so received+burned still net to zero there.
//
// Alpha refine txs are the mirror case: alphaRefineHandler already credits
// the player via 'refined', so skip the recipient 'received' row but keep
// 'sent' on the pool so minted+sent still net correctly there.
func handleTransfer(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event, group []rpc.Event) error {
	amt, denom, ok := findAmount(ev)
	if !ok {
		return nil
	}
	recipient := findAttr(ev, "recipient")
	sender := findAttr(ev, "sender")
	// Migration collection is already paired with its burn. Neither leg
	// can be replaced by a gameplay receipt elsewhere in the pre-block.
	var skipSent, skipReceived bool
	if !id.migrationTransfer {
		var err error
		skipSent, skipReceived, err = transferOverlap(ev, group, id, h)
		if err != nil {
			return err
		}
	}
	if skipSent {
		pushLedger(buf, id, 0, recipient, sender, amt, h, t, "received", "credit", denom)
		return nil
	}
	if skipReceived {
		pushLedger(buf, id, 0, sender, recipient, amt, h, t, "sent", "debit", denom)
		return nil
	}
	debit, credit := "sent", "received"
	if id.depotTrade {
		debit, credit = "purchase", "sale"
	}
	// An acknowledgement alone does not move funds. Preserve the module
	// or escrow counter-entry, supply events and normal ledger identities.
	if movement := id.packet; movement.Denom == denom && movement.Amount == amt {
		if id.depotTrade {
			return fmt.Errorf("conflicting depot and IBC transfer")
		}
		switch movement.Action {
		case "ibc_sent":
			debit = movement.Action
		case "ibc_received", "ibc_refunded":
			credit = movement.Action
		}
	}
	pushLedger(buf, id, 0, sender, recipient, amt, h, t, debit, "debit", denom)
	pushLedger(buf, id, 1, recipient, sender, amt, h, t, credit, "credit", denom)
	return nil
}

// handleCoinbase ports the WHEN 'coinbase' branch (cache-system.sql:1454-1469).
// 1 ledger row: minter 'minted' credit, no counterparty.
func handleCoinbase(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event) error {
	amt, denom, ok := findAmount(ev)
	if !ok {
		return nil
	}
	pushLedgerNoCp(buf, id, 0, findAttr(ev, "minter"), amt, h, t, "minted", "credit", denom)
	return nil
}

// handleBurn ports the WHEN 'burn' branch (cache-system.sql:1471-1486).
// 1 ledger row: burner 'burned' debit, no counterparty.
func handleBurn(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event) error {
	amt, denom, ok := findAmount(ev)
	if !ok {
		return nil
	}
	pushLedgerNoCp(buf, id, 0, findAttr(ev, "burner"), amt, h, t, "burned", "debit", denom)
	return nil
}

// Preserve the original leg numbers (including the reversed self-delegation
// credits) so a replay can add the native pool movement at leg 3 on its own.
func handleDelegate(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event, before []rpc.Event, amount coin) error {
	delegator, pool, err := stakingDeposit(before, ev, amount)
	if err != nil {
		return err
	}
	validator := findAttr(ev, "validator")
	amt, denom := amount.amount, amount.denom
	pushLedger(buf, id, 0, delegator, validator, amt, h, t, "infused", "debit", denom)
	if ev.Type == "create_validator" {
		pushLedger(buf, id, 1, validator, delegator, amt, h, t, "infused", "credit", denom+".infused")
		pushLedger(buf, id, 2, delegator, validator, amt, h, t, "infused", "credit", denom+".infused")
	} else {
		pushLedger(buf, id, 1, delegator, validator, amt, h, t, "infused", "credit", denom+".infused")
		pushLedger(buf, id, 2, validator, delegator, amt, h, t, "infused", "credit", denom+".infused")
	}
	pushLedger(buf, id, 3, pool, delegator, amt, h, t, "infused", "credit", denom)
	return nil
}

// Redelegation debits both source claims. Only delayed moves create
// temporary .defusing credits and a receipt pending a later completion.
func handleRedelegate(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event, group []rpc.Event) error {
	amt, denom, ok := findAmount(ev)
	if !ok {
		return nil
	}
	src := findAttr(ev, "source_validator")
	dst := findAttr(ev, "destination_validator")
	delegator, err := redelegationOwner(group, id.CorrelationIndex, src)
	if err != nil {
		return err
	}
	completion := findAttr(ev, "completion_time")
	when, err := parseChainTime(completion)
	if err != nil {
		return fmt.Errorf("redelegation completion_time: %w", err)
	}

	pushLedger(buf, id, 0, src, delegator, amt, h, t, "diversion_started", "debit", denom+".infused")
	pushLedger(buf, id, 1, delegator, src, amt, h, t, "diversion_started", "debit", denom+".infused")
	// BeginRedelegation returns the zero time when the source is already
	// unbonded. No entry is queued and no complete_redelegation will follow.
	if when.IsZero() {
		pushLedger(buf, id, 2, dst, delegator, amt, h, t, "diversion_completed", "credit", denom+".infused")
		pushLedger(buf, id, 3, delegator, dst, amt, h, t, "diversion_completed", "credit", denom+".infused")
		return nil
	}
	pushLedger(buf, id, 2, dst, delegator, amt, h, t, "diversion_started", "credit", denom+".defusing")
	pushLedger(buf, id, 3, delegator, dst, amt, h, t, "diversion_started", "credit", denom+".defusing")
	pushDefusion(buf, id, h, src, dst, delegator, "r", amt, denom, when, t)
	return nil
}

// handleCompleteRedelegation ports the WHEN 'complete_redelegation' branch
// (cache-system.sql:1557-1583). 4 ledger rows: 2 'diversion_completed' debits
// on '<denom>.defusing' + 2 'diversion_completed' credits on '<denom>.infused'.
func handleCompleteRedelegation(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event) error {
	amt, denom, ok := findAmount(ev)
	if !ok {
		return nil
	}
	dst := findAttr(ev, "destination_validator")
	delegator := findAttr(ev, "delegator")
	pushLedger(buf, id, 0, dst, delegator, amt, h, t, "diversion_completed", "debit", denom+".defusing")
	pushLedger(buf, id, 1, delegator, dst, amt, h, t, "diversion_completed", "debit", denom+".defusing")
	pushLedger(buf, id, 2, dst, delegator, amt, h, t, "diversion_completed", "credit", denom+".infused")
	pushLedger(buf, id, 3, delegator, dst, amt, h, t, "diversion_completed", "credit", denom+".infused")
	return nil
}

// handleUnbond ports the WHEN 'unbond' branch (cache-system.sql:1585-1620).
// 4 ledger 'defusion_started' rows + 1 defusion row (type 'u').
//
//		sender    = delegator (user)
//		recipient = validator
//
//	 1. (val, deleg, debit, <denom>.infused)
//	 2. (deleg, val, debit, <denom>.infused)
//	 3. (val, deleg, credit, <denom>.defusing)
//	 4. (deleg, val, credit, <denom>.defusing)
func handleUnbond(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event) error {
	amt, denom, ok := findAmount(ev)
	if !ok {
		return nil
	}
	val := findAttr(ev, "validator")
	deleg := findAttr(ev, "delegator")
	completion := findAttr(ev, "completion_time")

	pushLedger(buf, id, 0, val, deleg, amt, h, t, "defusion_started", "debit", denom+".infused")
	pushLedger(buf, id, 1, deleg, val, amt, h, t, "defusion_started", "debit", denom+".infused")
	pushLedger(buf, id, 2, val, deleg, amt, h, t, "defusion_started", "credit", denom+".defusing")
	pushLedger(buf, id, 3, deleg, val, amt, h, t, "defusion_started", "credit", denom+".defusing")
	when, err := parseChainTime(completion)
	if err != nil {
		return fmt.Errorf("defusion completed_at %q: %w", completion, err)
	}
	pushDefusion(buf, id, h, "", val, deleg, "u", amt, denom, when, t)
	return nil
}

// handleCancelUnbond ports the WHEN 'cancel_unbond' branch
// (cache-system.sql:1621-1645). 4 ledger 'defusion_cancelled' rows that
// reverse handleUnbond's first four.
func handleCancelUnbond(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event) error {
	amt, denom, ok := findAmount(ev)
	if !ok {
		return nil
	}
	val := findAttr(ev, "validator")
	deleg := findAttr(ev, "delegator")
	pushLedger(buf, id, 0, val, deleg, amt, h, t, "defusion_cancelled", "debit", denom+".defusing")
	pushLedger(buf, id, 1, deleg, val, amt, h, t, "defusion_cancelled", "debit", denom+".defusing")
	pushLedger(buf, id, 2, val, deleg, amt, h, t, "defusion_cancelled", "credit", denom+".infused")
	pushLedger(buf, id, 3, deleg, val, amt, h, t, "defusion_cancelled", "credit", denom+".infused")
	return nil
}

func handleCompleteUnbonding(buf *buffers.Buffer, h int64, t time.Time, id eventIdent, ev rpc.Event, before []rpc.Event, amount coin) error {
	val := findAttr(ev, "validator")
	deleg := findAttr(ev, "delegator")
	if err := verifyUnbonding(before, deleg, amount); err != nil {
		return err
	}
	amt, denom := amount.amount, amount.denom
	pushLedger(buf, id, 0, val, deleg, amt, h, t, "defusion_completed", "debit", denom+".defusing")
	pushLedger(buf, id, 1, deleg, val, amt, h, t, "defusion_completed", "debit", denom+".defusing")
	pushLedger(buf, id, 2, deleg, val, amt, h, t, "defusion_completed", "credit", denom)
	pushLedger(buf, id, 3, notBondedPool, deleg, amt, h, t, "defusion_completed", "debit", denom)
	return nil
}
