package sync

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/backfill"
	"sync-state/internal/bank"
	"sync-state/internal/buffers"
	"sync-state/internal/db"
	"sync-state/internal/events"
	"sync-state/internal/influence"
	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
	"sync-state/internal/rpc"
	"sync-state/internal/staking"
	"sync-state/internal/timing"
)

// BlockBundle is everything we need to ingest one block: the /block and
// /block_results results plus convenience fields the writer reuses.
type BlockBundle struct {
	Height              int64
	ChainID             string
	BlockTime           time.Time
	BlockHashHex        string
	ProposerHex         string
	RawTxs              []string // base64 from /block.block.data.txs
	TxResults           []rpc.TxResult
	FinalizeBlockEvents []rpc.Event
	FetchDuration       time.Duration // Fetch, JSON decode and bundle validation; overlaps other fetches.
	FetchedAt           time.Time
	legacy              *backfill.V024Legacy
}

// applyBlock writes everything for one block in a single PG transaction:
//
//  1. dispatch events in execution order; required failures abort the block
//  2. bank ledger derivation (bank/staking events -> structs.ledger,
//     structs.defusion) — Go port of cache.PROCESS_BLOCK_LEDGER
//  3. flush buffered authoritative rows, then recompute dirty api_*
//     projections and stamp api_refresh_state
//  4. mirror raw rows to sync_state.raw_* if -mirror-raw is set
//  5. UPSERT structs.current_block with the new status/lag/tip
//  6. emit pg_notify('grass', ...) directly so the webapp gets a heartbeat
//     regardless of whether structs.current_block actually changed (the
//     GRASS trigger guards against no-op UPDATEs)
//  7. write sync_state.block_log
//  8. bump sync_state.sync_cursor
//  9. commit
//
// After commit or rollback, pending handler-error rows are written to
// sync_state.handler_error_log (outside the per-block tx so they survive
// even when the block tx itself rolled back).
func (s *Syncer) applyBlock(ctx context.Context, bundle *BlockBundle, tipHeight int64) error {
	ctx, finish := s.startIngestTiming(ctx, []*BlockBundle{bundle}, false)
	outcome := "failed"
	defer func() { finish(outcome) }()
	next := timing.Phases(ctx)
	defer next("")
	// Both tip ingest and catch-up stream H as a single block. Fetch the
	// final, height-pinned native state before taking projection locks.
	if bundle.ChainID == protocol.TestnetChainID && bundle.Height == protocol.V024TestnetHeight {
		next("legacy_snapshot")
		legacy, err := backfill.PrepareV024Legacy(ctx, backfill.PlanetAttributeInputs{
			Pool: s.pool.Pool, ChainID: bundle.ChainID, LCDBase: s.cfg.LCDURL, PageLimit: s.cfg.LCDPageLimit,
		})
		if err != nil {
			return fmt.Errorf("legacy snapshot h=%d: %w", bundle.Height, err)
		}
		bundle.legacy = legacy
	}
	next("begin")
	tx, err := s.pool.Writer().BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin tx h=%d: %w", bundle.Height, err)
	}
	committed := false
	var pending []pendingHandlerError
	defer func() {
		if !committed {
			next("rollback")
			_ = tx.Rollback(ctx)
		}
		next("handler_error_log")
		s.writePendingHandlerErrors(ctx, bundle.ChainID, pending)
	}()
	next("")

	buf := buffers.New()
	res, err := s.applyBlockInTx(ctx, tx, bundle, tipHeight, buf, applyOpts{})
	for _, he := range res.PendingErrors {
		pending = append(pending, pendingHandlerError{height: bundle.Height, he: he})
	}
	if err != nil {
		return err
	}
	// The H transaction can take minutes. Don't advertise transaction
	// readiness with its pre-fetch tip. Run samples /status again immediately
	// after commit, including in one-shot mode.
	if bundle.ChainID == protocol.TestnetChainID && bundle.Height == protocol.V024TestnetHeight && db.ComputeStatus(bundle.Height, tipHeight) == db.StatusCurrent {
		if err := db.SetStatusOnly(ctx, tx, bundle.ChainID, db.StatusSyncing, tipHeight-bundle.Height, tipHeight); err != nil {
			return fmt.Errorf("hold activation readiness: %w", err)
		}
	}
	next("commit")
	outcome = "commit_unconfirmed"
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit h=%d: %w", bundle.Height, err)
	}
	committed = true
	outcome = "committed"
	next("")

	return nil
}

// applyBlockInTx writes everything for one block inside an existing tx.
// See applyBlock for the full step list. Handler errors are returned for
// the caller to persist after commit or rollback.
//
// buf is the per-block (streaming) or per-window (bulk) append-only row
// buffer. Event handlers and bank.ProcessBlock push rows into buf;
// applyBlockInTx flushes it after bank so api_* recomputation can see
// this block's authoritative ledger/stat rows.
func (s *Syncer) applyBlockInTx(ctx context.Context, tx pgx.Tx, bundle *BlockBundle, tipHeight int64, buf *buffers.Buffer, opts applyOpts) (result *blockApplyResult, resultErr error) {
	next := timing.Phases(ctx)
	defer next("")
	next("setup")
	pendingErrs := make([]events.HandlerError, 0)
	defer func() {
		if result == nil {
			result = &blockApplyResult{}
		}
		result.PendingErrors = pendingErrs
	}()
	if timeout := s.cfg.blockStatementTimeout(bundle.ChainID, bundle.Height); !opts.SkipStatementTimeout && timeout > 0 {
		ms := timeout.Milliseconds()
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", ms)); err != nil {
			return nil, fmt.Errorf("set statement_timeout h=%d: %w", bundle.Height, err)
		}
	}

	if opts.workQueue == nil {
		next("projection_lock")
		if err := readmodel.Lock(ctx, tx); err != nil {
			return nil, err
		}
	}
	numEvents := 0
	dirty := readmodel.NewDirty()
	v024 := protocol.V024Active(bundle.ChainID, bundle.Height)
	activation := v024 && bundle.Height == protocol.V024TestnetHeight
	if v024 && opts.ReconcileCurrentBlock {
		return nil, fmt.Errorf("v0.24 events require ordered replay from the preceding checkpoint")
	}
	if activation {
		if opts.DeferProjections {
			return nil, fmt.Errorf("v0.24 activation requires a standalone block")
		}
		// The activation census joins the entire attribute history twice.
		// A parallel hash can exhaust Docker's shared memory before it
		// spills. Keep these one-time checks local to the writer backend.
		if _, err := tx.Exec(ctx, "SET LOCAL max_parallel_workers_per_gather = 0"); err != nil {
			return nil, fmt.Errorf("configure activation checks: %w", err)
		}
		if err := events.StartDepotBlock(ctx, tx, events.BlockContext{
			ChainID: bundle.ChainID, Height: bundle.Height, BlockTime: bundle.BlockTime, Dirty: dirty, Buf: buf,
		}); err != nil {
			return nil, fmt.Errorf("prepare depot migration: %w", err)
		}
	}
	if opts.ReconcileCurrentBlock {
		next("reconcile_boundary")
		if err := s.reconcileCurrentBoundary(ctx, tx, bundle, dirty); err != nil {
			return nil, err
		}
	}
	next("influence_begin")
	tracker, err := influence.Begin(ctx, tx, bundle.ChainID, bundle.Height, bundle.BlockHashHex, bundle.BlockTime, opts.ReconcileCurrentBlock)
	if err != nil {
		return nil, err
	}
	next("dispatch")
	matched, err := bank.MatchBlock(bundle.ChainID, bundle.Height, bundle.FinalizeBlockEvents, bundle.TxResults)
	if err != nil {
		pendingErrs = append(pendingErrs, events.HandlerError{CompositeKey: "bank.match_block", Error: err.Error(), Severity: events.SeverityError})
		return nil, fmt.Errorf("bank matching h=%d: %w", bundle.Height, err)
	}
	if v024 && !activation && !opts.DeferProjections {
		next("guild_load_before")
		if err := dirty.CaptureGuildLoads(ctx, tx, guildLoadCandidates(bundle, matched.Ordered), bundle.Height); err != nil {
			return nil, fmt.Errorf("capture guild loads h=%d: %w", bundle.Height, err)
		}
		next("dispatch")
	}
	if err := s.dispatchEvents(ctx, tx, bundle, matched, buf, dirty, &pendingErrs, &numEvents, opts.workQueue, tracker); err != nil {
		return nil, fmt.Errorf("dispatch h=%d: %w", bundle.Height, err)
	}
	if activation && bundle.legacy != nil {
		next("legacy_reconciliation")
		if err := bundle.legacy.Apply(ctx, tx); err != nil {
			return nil, fmt.Errorf("legacy reconciliation h=%d: %w", bundle.Height, err)
		}
	}
	if v024 {
		if err := events.FinalizeWork(ctx, tx, bundle.ChainID, bundle.Height, bundle.BlockTime, dirty); err != nil {
			return nil, fmt.Errorf("finalize work h=%d: %w", bundle.Height, err)
		}
		if activation {
			if err := db.ConfirmDepotSkips(ctx, tx, s.client); err != nil {
				return nil, fmt.Errorf("depot migration h=%d: %w", bundle.Height, err)
			}
		}
		if err := events.FinishDepotBlock(ctx, tx, events.BlockContext{
			ChainID: bundle.ChainID, Height: bundle.Height, BlockTime: bundle.BlockTime, Dirty: dirty, Buf: buf,
		}); err != nil {
			return nil, fmt.Errorf("finalize depots h=%d: %w", bundle.Height, err)
		}
		if err := events.ProjectV024Settlements(ctx, tx, events.BlockContext{
			ChainID: bundle.ChainID, Height: bundle.Height, BlockTime: bundle.BlockTime,
		}, bundle.RawTxs, bundle.TxResults, matched.Packets); err != nil {
			return nil, fmt.Errorf("settlements h=%d: %w", bundle.Height, err)
		}
	}

	next("influence_finish")
	if err := tracker.Finish(ctx, tx); err != nil {
		pendingErrs = append(pendingErrs, events.HandlerError{CompositeKey: "influence.finish", Error: err.Error(), Severity: events.SeverityError})
		return nil, fmt.Errorf("influence h=%d: %w", bundle.Height, err)
	}

	// Bank processing only appends to buf. A bank error aborts the outer
	// transaction, and restoring the snapshot discards any partial legs.
	bankBufSnap := buf.Snapshot()
	next("bank")
	if err := matched.Process(buf, bundle.BlockTime); err != nil {
		buf.Restore(bankBufSnap)
		pendingErrs = append(pendingErrs, events.HandlerError{
			CompositeKey: "bank.process_block",
			Error:        err.Error(),
			Severity:     events.SeverityError,
		})
		return nil, fmt.Errorf("bank h=%d: %w", bundle.Height, err)
	}

	// The buffer still flushes per block: the planet_activity COPY trigger
	// attributes rows using object ownership at flush time.
	next("native_invalidation")
	dirty.Ledger(buf.Ledger)
	nativeChanges, err := bank.NativeChanges(bundle.FinalizeBlockEvents, bundle.TxResults)
	if err == nil {
		err = staking.Invalidate(ctx, tx, bundle.ChainID, bundle.Height, dirty, nativeChanges)
	}
	if err != nil {
		pendingErrs = append(pendingErrs, events.HandlerError{
			CompositeKey: "bank.native_claims", Error: err.Error(), Severity: events.SeverityError,
		})
		return nil, fmt.Errorf("native claims h=%d: %w", bundle.Height, err)
	}
	if opts.ReconcileCurrentBlock {
		next("validate_ledger")
		if err := buf.ValidateExistingLedger(ctx, tx); err != nil {
			return nil, fmt.Errorf("reconcile ledger h=%d: %w", bundle.Height, err)
		}
	}
	flush := buf.Flush
	if opts.DeferStats {
		flush = buf.FlushBlock
	}
	next("buffer_flush")
	deltas, err := flush(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("flush authoritative buffer h=%d: %w", bundle.Height, err)
	}
	next("coverage")
	if err := db.RecordEconomyCoverage(ctx, tx, bundle.ChainID, bundle.Height, bundle.BlockHashHex); err != nil {
		return nil, fmt.Errorf("economy source coverage h=%d: %w", bundle.Height, err)
	}
	if v024 {
		if err := db.RecordV024Coverage(ctx, tx, bundle.ChainID, bundle.Height, bundle.BlockHashHex); err != nil {
			return nil, err
		}
	}
	res := &blockApplyResult{}
	next("projections")
	if opts.ReconcileCurrentBlock {
		if _, err := readmodel.BackfillInTx(ctx, tx, bundle.Height, &bundle.BlockTime); err != nil {
			return nil, fmt.Errorf("reconcile projections h=%d: %w", bundle.Height, err)
		}
	} else if opts.DeferProjections {
		res.Dirty = dirty
		res.LedgerDeltas = deltas
	} else if activation {
		if err := readmodel.RefreshActivation(ctx, tx, dirty, bundle.Height, bundle.BlockTime, deltas); err != nil {
			return nil, fmt.Errorf("activation projections: %w", err)
		}
	} else if err := readmodel.Recompute(ctx, tx, dirty, bundle.Height, bundle.BlockTime, readmodel.InventoryFromDeltas(deltas)); err != nil {
		return nil, fmt.Errorf("api projections h=%d: %w", bundle.Height, err)
	}

	next("raw_mirror")
	if s.cfg.MirrorRaw {
		if err := s.writeRawMirror(ctx, tx, bundle, opts.RawEvents); err != nil {
			return nil, fmt.Errorf("raw mirror h=%d: %w", bundle.Height, err)
		}
	}

	next("cursor_heartbeat_audit")
	status := db.ComputeStatus(bundle.Height, tipHeight)
	lag := tipHeight - bundle.Height
	if lag < 0 {
		lag = 0
	}

	if !opts.SkipCurrentBlockHeartbeat || !opts.SkipCursorUpsert {
		if err := db.UpsertCurrentBlock(ctx, tx, db.CurrentBlockUpsert{
			Chain:     bundle.ChainID,
			Height:    bundle.Height,
			UpdatedAt: bundle.BlockTime,
			Status:    status,
			LagBlocks: lag,
			TipHeight: tipHeight,
		}); err != nil {
			return nil, fmt.Errorf("upsert current_block h=%d: %w", bundle.Height, err)
		}
	}

	if !opts.SkipCurrentBlockHeartbeat {
		if err := db.EmitCurrentBlockHeartbeat(ctx, tx, bundle.Height, bundle.BlockTime); err != nil {
			return nil, fmt.Errorf("notify grass h=%d: %w", bundle.Height, err)
		}
	}

	if err := db.WriteBlockLog(ctx, tx, db.BlockLogEntry{
		ChainID:          bundle.ChainID,
		Height:           bundle.Height,
		BlockHash:        bundle.BlockHashHex,
		BlockTime:        bundle.BlockTime,
		NumTxs:           len(bundle.TxResults),
		NumEvents:        numEvents,
		NumHandlerErrors: len(pendingErrs),
	}); err != nil {
		return nil, fmt.Errorf("block_log h=%d: %w", bundle.Height, err)
	}

	if !opts.SkipCursorUpsert {
		if err := db.UpsertCursor(ctx, tx, db.Cursor{
			ChainID:       bundle.ChainID,
			LastHeight:    bundle.Height,
			LastBlockHash: bundle.BlockHashHex,
			LastBlockTime: bundle.BlockTime,
			Status:        status,
			LagBlocks:     lag,
			TipHeight:     tipHeight,
		}); err != nil {
			return nil, fmt.Errorf("sync_cursor h=%d: %w", bundle.Height, err)
		}
	}

	res.PendingErrors = pendingErrs
	return res, nil
}

// dispatchEvents walks finalize_block + per-tx events in deterministic order
// and calls Router.DispatchAtomic on each one. Any hard failure aborts the
// caller's transaction and discards its buffers and dirty sets. Composite keys are
// "<event.Type>.<attribute.Key>" per cache.attributes' historical encoding.
//
// Within an event we walk attributes in attribute order, dedup'd by key
// (keep first occurrence) to match cache.attributes's UNIQUE constraint.
func (s *Syncer) dispatchEvents(ctx context.Context, tx pgx.Tx, b *BlockBundle, matched *bank.MatchedBlock, buf *buffers.Buffer, dirty *readmodel.Dirty, errs *[]events.HandlerError, numEvents *int, queue *events.WorkQueue, trackers ...*influence.Tracker) error {
	bctx := events.BlockContext{
		ChainID:   b.ChainID,
		Height:    b.Height,
		BlockHash: b.BlockHashHex,
		BlockTime: b.BlockTime,
		TipHeight: b.Height, // applyBlock tracks tipHeight separately; handlers don't currently need it
		Buf:       buf,
		Dirty:     dirty,
	}

	if bctx.V024Active() {
		bctx.Work = events.NewWorkCoverage()
		if queue == nil {
			queue = &events.WorkQueue{FullRefresh: b.Height == protocol.V024TestnetHeight}
		}
		bctx.Work.Queue = queue
		if err := archiveV024(ctx, tx, b, matched.Ordered); err != nil {
			return err
		}
	}
	bctx.Fleets = &events.FleetActivity{}
	for i, positioned := range matched.Ordered {
		// Failed transactions cannot change canonical game ownership/membership.
		// Fee/ante events still go through the existing financial processing.
		if positioned.TxIndex >= 0 && b.TxResults[positioned.TxIndex].Code != 0 && strings.HasPrefix(positioned.Event.Type, "structs.structs.") {
			*numEvents++
			continue
		}
		if len(trackers) > 0 && (positioned.TxIndex < 0 || b.TxResults[positioned.TxIndex].Code == 0) {
			if err := trackers[0].Observe(ctx, tx, positioned); err != nil {
				source, _ := json.Marshal(positioned.Event)
				*errs = append(*errs, events.HandlerError{CompositeKey: "influence.observe", Payload: source, Error: err.Error(), Severity: events.SeverityError,
					TxIndex: coordinatePtr(positioned.TxIndex), MsgIndex: coordinatePtr(positioned.MsgIndex), EventIndex: coordinatePtr(positioned.EventIndex)})
				return err
			}
		}
		bctx.Phase = positioned.Phase
		bctx.TxIndex = positioned.TxIndex
		bctx.MsgIndex = positioned.MsgIndex
		bctx.EventIndex = positioned.EventIndex
		bctx.DepotPaymentIndex = matched.DepotPaymentIndex(i)
		if err := s.dispatchOneEvent(ctx, tx, bctx, positioned.Event, errs); err != nil {
			return err
		}
		*numEvents++
		if i+1 < len(matched.Ordered) {
			next := matched.Ordered[i+1]
			if next.Phase == bctx.Phase && next.TxIndex == bctx.TxIndex && next.MsgIndex == bctx.MsgIndex {
				continue
			}
		}
		if err := bctx.Fleets.Finish(ctx, tx, buf); err != nil {
			*errs = append(*errs, events.HandlerError{CompositeKey: "fleet.activity", Error: err.Error(), Severity: events.SeverityError,
				TxIndex: coordinatePtr(bctx.TxIndex), MsgIndex: coordinatePtr(bctx.MsgIndex), EventIndex: coordinatePtr(bctx.EventIndex)})
			return err
		}
	}
	if bctx.Work != nil {
		if err := bctx.Work.Check(ctx, tx, b.Height); err != nil {
			*errs = append(*errs, events.HandlerError{CompositeKey: "work.coverage", Error: err.Error(), Severity: events.SeverityError})
			return err
		}
	}
	return nil
}

func (s *Syncer) dispatchOneEvent(ctx context.Context, tx pgx.Tx, bctx events.BlockContext, ev rpc.Event, errs *[]events.HandlerError) error {
	if key, err := s.router.ValidateNestedEvent(ev); err != nil {
		source, _ := json.Marshal(ev)
		*errs = append(*errs, events.HandlerError{CompositeKey: key, Payload: source,
			Error: err.Error(), Severity: events.SeverityError,
			TxIndex: coordinatePtr(bctx.TxIndex), MsgIndex: coordinatePtr(bctx.MsgIndex), EventIndex: coordinatePtr(bctx.EventIndex)})
		return err
	}
	if s.router.Lookup(ev.Type) != nil {
		raw, err := events.Envelope(ev)
		if err != nil {
			source, _ := json.Marshal(ev)
			*errs = append(*errs, events.HandlerError{CompositeKey: ev.Type, Payload: source,
				Error: err.Error(), Severity: events.SeverityError,
				TxIndex: coordinatePtr(bctx.TxIndex), MsgIndex: coordinatePtr(bctx.MsgIndex), EventIndex: coordinatePtr(bctx.EventIndex)})
			return err
		}
		he, fatal := s.router.DispatchAtomic(ctx, tx, bctx, ev.Type, raw)
		if he != nil {
			*errs = append(*errs, *he)
			if he.Severity != events.SeverityWarn {
				return fmt.Errorf("required event %s: %s", he.CompositeKey, he.Error)
			}
		}
		return fatal
	}
	seen := make(map[string]struct{}, len(ev.Attributes))
	for _, a := range ev.Attributes {
		if a.Key == "mode" || a.Key == "msg_index" || a.Key == "authz_msg_index" {
			continue
		}
		if _, dup := seen[a.Key]; dup {
			continue
		}
		seen[a.Key] = struct{}{}
		compositeKey := ev.Type + "." + a.Key
		raw := encodeAttributeValue(a.Value)

		he, fatal := s.router.DispatchAtomic(ctx, tx, bctx, compositeKey, raw)
		if he != nil {
			*errs = append(*errs, *he)
			if he.Severity != events.SeverityWarn {
				return fmt.Errorf("required event %s: %s", he.CompositeKey, he.Error)
			}
		}
		if fatal != nil {
			return fatal
		}
	}
	return nil
}

func coordinatePtr(index int) *int {
	if index < 0 {
		return nil
	}
	return &index
}

// encodeAttributeValue turns an attribute Value (always a string in the
// CometBFT wire format) into a json.RawMessage. If the string already looks
// like JSON (object, array, or string — v0.21 scalar attributes arrive
// JSON-string-encoded), we pass it through; otherwise we wrap it as a
// JSON string literal.
func encodeAttributeValue(v string) json.RawMessage {
	t := stripWhitespace(v)
	if len(t) > 0 && (t[0] == '{' || t[0] == '[' || t[0] == '"') && json.Valid([]byte(v)) {
		return json.RawMessage(v)
	}
	enc, _ := json.Marshal(v)
	return enc
}

func stripWhitespace(s string) string {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			return s[i:]
		}
	}
	return ""
}

func (s *Syncer) writeRawMirror(ctx context.Context, tx pgx.Tx, b *BlockBundle, window *rawEventBatch) error {
	if len(b.RawTxs) != len(b.TxResults) {
		return fmt.Errorf("raw transaction/result count mismatch")
	}
	if err := db.WriteRawBlock(ctx, tx, db.RawMirrorBlock{
		ChainID:   b.ChainID,
		Height:    b.Height,
		BlockHash: b.BlockHashHex,
		BlockTime: b.BlockTime,
		Proposer:  b.ProposerHex,
		NumTxs:    len(b.RawTxs),
	}); err != nil {
		return err
	}

	// tx_results
	trRows := make([]db.RawMirrorTxResult, 0, len(b.TxResults))
	for i, tr := range b.TxResults {
		rawTxBytes, err := base64.StdEncoding.Strict().DecodeString(b.RawTxs[i])
		if err != nil || len(rawTxBytes) == 0 {
			return fmt.Errorf("invalid raw transaction %d: %v", i, err)
		}
		// raw_attributes stores the first occurrence per key. The ordered
		// event array here retains the complete nested authz path.
		trJSON, err := json.Marshal(tr)
		if err != nil {
			return fmt.Errorf("marshal raw transaction result %d: %w", i, err)
		}
		gas, _ := strconv.ParseInt(tr.GasUsed, 10, 64)
		var gasPtr *int64
		if gas > 0 {
			gasPtr = &gas
		}
		trRows = append(trRows, db.RawMirrorTxResult{
			ChainID: b.ChainID,
			Height:  b.Height,
			TxIndex: i,
			TxHash:  TxHash(rawTxBytes),
			Code:    tr.Code,
			GasUsed: gasPtr,
			Log:     tr.Log,
			RawJSON: trJSON,
		})
	}
	// events + attributes
	batch := window
	if batch == nil {
		batch = &rawEventBatch{}
	}
	if batch.chainID != "" && batch.chainID != b.ChainID {
		return fmt.Errorf("raw batch contains multiple chains")
	}
	batch.chainID = b.ChainID
	batch.heights = append(batch.heights, b.Height)
	batch.transactions = append(batch.transactions, trRows...)
	for _, row := range trRows {
		batch.bytes += len(row.RawJSON) + len(row.Log) + len(row.TxHash) + 64
	}
	addEv := func(txIdx *int, evIdx int, ev rpc.Event) {
		batch.bytes += len(ev.Type) + 64
		batch.events = append(batch.events, db.RawMirrorEvent{
			ChainID:    b.ChainID,
			Height:     b.Height,
			TxIndex:    txIdx,
			EventIndex: evIdx,
			EventType:  ev.Type,
		})
		seen := make(map[string]struct{}, len(ev.Attributes))
		for _, a := range ev.Attributes {
			if _, dup := seen[a.Key]; dup {
				continue
			}
			seen[a.Key] = struct{}{}
			batch.bytes += len(ev.Type) + 2*len(a.Key) + len(a.Value) + 64
			batch.attributes = append(batch.attributes, db.RawMirrorAttribute{
				ChainID:      b.ChainID,
				Height:       b.Height,
				TxIndex:      txIdx,
				EventIndex:   evIdx,
				Key:          a.Key,
				Value:        a.Value,
				CompositeKey: ev.Type + "." + a.Key,
			})
		}
	}
	for evIdx, ev := range b.FinalizeBlockEvents {
		addEv(nil, evIdx, ev)
	}
	for i, tr := range b.TxResults {
		idx := i
		for evIdx, ev := range tr.Events {
			addEv(&idx, evIdx, ev)
		}
	}
	// Flush only at block boundaries: each writer replaces the entire set
	// of rows for its heights. Splitting one height would delete its prefix.
	if window == nil || len(batch.events)+len(batch.attributes)+len(batch.transactions) >= rawEventBatchLimit || batch.bytes >= rawMirrorByteLimit {
		return batch.flush(ctx, tx)
	}
	return nil
}

const rawEventBatchLimit = 32768
const rawMirrorByteLimit = 8 << 20

type rawEventBatch struct {
	chainID      string
	heights      []int64
	transactions []db.RawMirrorTxResult
	bytes        int
	events       []db.RawMirrorEvent
	attributes   []db.RawMirrorAttribute
}

func (b *rawEventBatch) flush(ctx context.Context, tx pgx.Tx) error {
	if err := db.WriteRawTxResultsAtHeights(ctx, tx, b.chainID, b.heights, b.transactions); err != nil {
		return err
	}
	if err := db.WriteRawEvents(ctx, tx, b.events); err != nil {
		return err
	}
	if err := db.WriteRawAttributes(ctx, tx, b.attributes); err != nil {
		return err
	}
	*b = rawEventBatch{}
	return nil
}

// validateBundle catches obvious shape problems before we try to write.
func validateBundle(b *rpc.BlockResult, br *rpc.BlockResultsResult, chainID string, height int64) error {
	return rpc.ValidateBundle(b, br, chainID, height)
}
