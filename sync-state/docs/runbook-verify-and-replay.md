# Operator runbook: `sync-state verify` and `sync-state reprocess-errors`

> Related runbooks:
> [`runbook-ownership-flags.md`](runbook-ownership-flags.md) (what sync-state owns),
> [`runbook-rpc-failover.md`](runbook-rpc-failover.md) (primary/seed RPC pool).

Run `verify` alongside an active ingest. Stop the writer before running
`reprocess-errors`, which requires the same writer lock. It only retries
logged handler errors and cannot reconstruct missing blocks.

---

## `sync-state verify`

Runs a fixed set of data-quality checks against `sync_state.*`,
`structs.*`, and the live RPC tip, persists the results to
`sync_state.verification_report`, and prints a human-readable summary.

### Quick recipes

```shell
# Default: run every check, write to verification_report, print text.
sync-state verify

# Inspect history alongside ingest without persisting the report.
sync-state verify -write-report=false

# Only check for unresolved handler errors (cheap; suitable for cron).
sync-state verify -errors-only

# Machine-readable for hooks / monitoring.
sync-state verify -json
```

### Exit codes

| Code | Meaning |
|------|---------|
| 0    | All checks passed or returned INFO/SKIP. |
| 1    | At least one check returned FAIL (or an infrastructure error). |
| 2    | Invalid args. |

### Check catalogue

| Check | What it tests | Notes |
|-------|---------------|-------|
| `cursor_vs_tip` | `sync_state.sync_cursor.last_height` vs live RPC tip. | INFO when the upstream node is catching_up (the lag is real but expected). |
| `block_log_coverage` | Checks continuity for this chain from the first retained height through the cursor. | FAIL on gaps or a missing or inconsistent cursor on a populated index. Reports the missing count and first gap when known. |
| `handler_errors_unresolved` | Unresolved rows in `sync_state.handler_error_log`. | FAIL when any `severity='error'`; INFO when only warns remain. |
| `planet_activity_seq_corruption` | Duplicate `(planet_id, seq)` pairs + `planet_activity.seq > planet_activity_sequence.counter`. | Symptom of the historical `PLANET_ACTIVITY_FLEET_MOVE` SQL bug. New writes by sync-state are correct; the Phase B SQL repairs the historical rows. |
| `block_height_nulls` | `block_height IS NULL` count across `planet_activity` and `stat_*`. | INFO (not FAIL) when nonzero — new writes populate the column; the Phase B SQL backfills historical rows from `sync_state.block_log`. |
| `raw_mirror_coverage` | `sync_state.raw_blocks` row count == `sync_state.block_log` row count. | Default-on (powers the `cache.*` compatibility views). Skipped when explicitly disabled with `-mirror-raw=false`. |
| `current_block_status` | `structs.current_block.status='current'` and `lag_blocks <= lag-warn`. | The webapp's heartbeat row; `-lag-warn` defaults to 5 blocks. |
| `genesis_loaded` | `sync_state.genesis_log` has a row for this chain. | FAIL when the cursor advanced past height 0 but no row is present (causes the false-alarm "negative balance" rows — staking debits with no matching genesis credits). Fix: `sync-state init-genesis`. See [`runbook-init-genesis.md`](runbook-init-genesis.md). |
| `ordered_timeseries_monotonic` | `block_height` never decreases within ordered streams in `ledger`, `planet_activity`, `defusion`, and `stat_*`. | FAIL on any inversion — signals ingest reordered append-only rows. Useful after bulk catch-up. |
| `ledger_balance_sanity` | Sum signed `amount_p` by address and denomination, excluding synthetic hull movements. Check `sync_state.staking_ledger_gaps`. | FAIL on a negative balance or a missing staking pool entry. |

### If the block log has a gap

The default startup doctor warns about historical gaps and reports unknown
coverage if its 30-second query times out. Run the full verifier before
upgrading. The `-errors-only` check skips history. In JSON, look for
`missing_blocks`, `first_gap_start` and `first_gap_end`. A checkpoint can
begin above height 1, so this check makes no claim about earlier history.

Preserve the database and compare the affected range with an archive RPC.
If ingest missed blocks, restore a verified checkpoint from **before the
first gap** and index forward in order. If none exists, rebuild on separate
empty volumes from genesis. Avoid editing the log, advancing the cursor or
replaying over live tables. A matching row count alone cannot prove that
derived state is correct.

Once a cursor exists, normal resume requests the next block, even when the
primary is pruned and a fallback must serve it. An explicit start that skips
any intervening block is refused even with `SYNC_ALLOW_REPLAY=true`.

### Knobs

| Flag | Default | Notes |
|------|---------|-------|
| `-errors-only` | `false` | Only run `handler_errors_unresolved`. |
| `-write-report` | `true` | Persist results to `sync_state.verification_report`. Set false for read-only probes. |
| `-json` | `false` | Emit JSON instead of text. |
| `-lag-warn` | `5` | Lag threshold for FAILing `current_block_status`. |

### Reading the report

`sync_state.verification_report` is intentionally append-only — every run
gets its own `run_id`. To see only the latest run:

```sql
SELECT scope, status, actual, created_at
  FROM sync_state.verification_report
 WHERE run_id = (
   SELECT run_id FROM sync_state.verification_report
    ORDER BY created_at DESC LIMIT 1
 )
 ORDER BY scope;
```

---

## `sync-state reprocess-errors`

Replays unresolved `sync_state.handler_error_log` rows against the
**current** handler code. Each row's block is refetched from the RPC
pool, the specific event is dispatched through the registered router,
and on success the row is marked `resolved_at=NOW()` with
`resolved_by='reprocess-errors'`.

### When to use

- Fresh after deploying a handler bug fix (resolve the rows it would
  now handle correctly).
- For the two historical capacity warnings, use the [grid history check](#historical-grid-warnings) below.

### Quick recipes

```shell
# Replay every unresolved error.
sync-state reprocess-errors

# Replay only one event type (e.g. after fixing parseGridAttributeID).
sync-state reprocess-errors -composite-key=structs.structs.EventGrid.gridRecord

# Replay warns instead of errors.
sync-state reprocess-errors -severity=warn

# Replay both severities.
sync-state reprocess-errors -severity=

# Replay a height range only.
sync-state reprocess-errors -since=1 -until=1000

# Preview (no commits, no resolve).
sync-state reprocess-errors -dry-run

# Safety cap (default 100).
sync-state reprocess-errors -limit=10
```

### Exit codes

| Code | Meaning |
|------|---------|
| 0    | Every selected row was resolved, skipped with a known reason, or — in dry-run — would-resolve cleanly. |
| 1    | At least one row produced a hard error during replay; check `stderr` for the message and the per-row table on `stdout`. |

### Output format

```text
id   height  composite_key                                       status
42   1       structs.structs.EventGrid.gridRecord                RESOLVED
43   1       structs.structs.EventGrid.gridRecord                SKIPPED  composite_key not found in fetched block (block may have been re-executed)
44   17      structs.structs.EventPlanet.planet                  FAILED   planet upsert id=2-193: ERROR: ... still broken

Summary: 1 resolved, 1 skipped, 1 failed
```

### Knobs

| Flag | Default | Notes |
|------|---------|-------|
| `-composite-key` | `""` | Match exact event type (e.g. `structs.structs.EventGrid.gridRecord`). Empty = any. |
| `-severity` | `error` | `error`, `warn`, or empty (both). |
| `-since`, `-until` | `0` | Height bounds. `0` means "no limit on that side". |
| `-limit` | `100` | Safety cap on rows processed per run. `0` = no cap. |
| `-dry-run` | `false` | Per-block tx is rolled back; no rows are marked resolved. |

### Safety properties

- Each replayed block runs in its own per-block transaction. A handler
  that fails leaves its row in `handler_error_log` AND rolls back its
  own writes via per-handler SAVEPOINT isolation. Normal ingestion instead
  aborts its entire block/window on a required failure.
- Successful rows are marked resolved **after** the per-block commit,
  so we never end up with a "resolved" row whose writes were rolled
  back.
- Ingest and reprocessing both require the chain's writer lock. A second
  writer exits if the lock is held.
- `-dry-run` also needs the lock. It commits nothing and leaves
  `resolved_at` unchanged.

---

## Historical grid warnings

An allocation with no destination left a capacity key named `2-` on
`structstestnet-111`. Block 1 reported 840,000 and block 867,678 reported
its removal. Neither event identifies a player or grid object.

`v024-grid-history` marks only the corroborated warnings as resolved.
It preserves the log, block counts and raw events. The writer also
recognizes those two receipts during full historical ingestion.

```sql
SELECT height,event_index,severity,payload,resolved_at,resolved_by
FROM sync_state.handler_error_log
WHERE chain_id='structstestnet-111'
  AND composite_key='structs.structs.EventGrid.gridRecord'
ORDER BY height,event_index;
```

An unresolved warning needs inspection. Check the block hash, original
event and mirror coverage. Do not delete or reprocess an entire event
category to clear the report.

---

## Recipe: post-deploy verification loop

After every `sync-state` release:

```shell
# 1. Confirm the new handler set still validates cleanly.
sync-state verify

# 2. If `handler_errors_unresolved` is FAIL but the bug-fix in this
#    release would resolve them, replay:
sync-state reprocess-errors -dry-run             # preview
sync-state reprocess-errors                       # commit

# 3. Verify the queue is now drained.
sync-state verify -errors-only
```

---

## Startup banner

On every `sync-state` (ingest) startup you'll see one of:

```text
Handler error log: 0 unresolved rows
```

or

```text
WARN: 3 unresolved handler_error_log rows (1 error, 2 warn).
  Inspect with: sync-state verify -errors-only
  Replay with:  sync-state reprocess-errors -since=<height>
```

This is sourced from the same `UnresolvedErrorSummary` helper `verify`
uses, so the numbers always agree.
