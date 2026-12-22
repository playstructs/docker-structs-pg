# sync-state: ledger identity, running balances, work list (2026-09-14)

This is the sync-state response to the structs-pg handoff of the same date.
Code in this repo now writes the additive schema; operators still need the
replays and a webapp confirmation called out below.

## Shipped in sync-state

### §1.1 EventDelete.objectId

v0.21 JSON-string-encodes the scalar (`"5-262312"`). `encodeAttributeValue`
passes JSON strings through instead of wrapping them again, and
`decodeDeleteObjectID` peels leftover quotes so `reprocess-errors` can
resolve rows already stored as `"\"5-262312\""`.

**Ops:** replay from height 2,275,051 (v0.21 upgrade) so struct EventDelete
events apply. They now tombstone (`is_destroyed = true`) rather than
`DELETE` the `structs.struct` row, matching `/api/struct/player/{id}`
keeping corpses for `STRUCT_SWEEP_DELAY`. Then:

```sql
UPDATE sync_state.handler_error_log
   SET resolved_at = now(), resolved_by = 'sync-state/event-delete-json-string'
 WHERE composite_key = 'structs.structs.EventDelete.objectId'
   AND resolved_at IS NULL;
```

The 88 `EventPlanetAttribute` errors (heights 2,470,392–2,470,599)
and 22 `EventStructType` errors remain operator replay/confirm items;
the handlers themselves already match current schema.

### §1.4 unknown_event_log

`unknown_event_log_count_idx` is `DROP INDEX IF EXISTS` in `bootstrap.sql`
and `internal/db/bootstrap.go` so this writer cannot recreate it.

`commission.*`, `rewards.*`, `cosmos.*`, and `ibc.*` never reach
`unknown_event_log`.

### §2 Ledger source-event identity

Every new `structs.ledger` row sets `(chain_id, tx_index, msg_index,
event_index)` and inserts with `ON CONFLICT DO NOTHING RETURNING`.
Multiple rows from one chain event use the agreed sub-sequence
`event_index * 8 + leg` (`buffers.LedgerLegStride`). Genesis rows use
`tx_index = -1`, `msg_index = -1`, sequential `event_index`.

**Do not full-replay from genesis onto a ledger that still has
`chain_id IS NULL` rows** — balances would double. Either start from an
empty ledger or `DELETE FROM structs.ledger WHERE chain_id IS NULL`
first. We are **not** backfilling synthetic identities on legacy rows;
tell structs-pg when a genesis replay has cleared NULLs so they can
`SET NOT NULL`.

### §3 Running `api_inventory`

The per-block path upserts address balances from the ledger `RETURNING`
deltas, then rebuilds dirty player rows from address inventory. Cost is
proportional to rows in the block. Ingest backfill uses the one-shot
ledger aggregate before switching over.

### §4 Drift

`ConsumeDrift` applies the latest `structs.api_inventory_drift` batch
(addresses first, then players) and deletes that batch. It runs inside
API backfill and, when backfill is a no-op, at ingest start. Alert if a
batch is non-empty two nights running.

### §5 `structs.api_work`

Per block, after dirty-tracked projections, sync-state calls
`structs.api_work_refresh($height, $time)` once. That function diffs
`view.work_live`, applies insert/update/delete, and writes
`api_refresh_state` for `model = 'work'`. Sync-state does not INSERT
from `view.work` and does not upsert the `work` refresh row.

This is the prerequisite for structs-pg to re-point `view.work` at
`structs.api_work`. Order: this binary first, then
`view-work-20260914-read-api-current-state`.

## Not in this repo

- Replay heights 2,275,051+ (struct EventDelete tombstones) and 2,470,392–2,470,599 (planet)
  mine clocks), and confirm `struct_type` vs chain for the 22 ids at
  height 1,173,255.
- Sample the 23,510 byte-identical ledger groups against chain before
  any one-off cleanup.
- `pg_stat_statements` is in `shared_preload_libraries`
  (`conf.d/structs-preload.conf`). `track_functions = pl` is in
  `conf.d/structs-stats.conf`. Rebuild/redeploy the image.
- `NOSUPERUSER` for `structs_webapp` is an image/ops migration.
- Webapp: stop `SELECT count(*) FROM view.work` on request paths; add a
  time predicate on `planet_activity` jsonb `@>` queries.
- `docker-compose.example.yml` sets `shm_size: 1gb` on `structs-pg`.
  The guild stack compose still needs the same setting if it does not
  inherit the example.

## Verification (after replay + one night of ingest)

```sql
SELECT count(*) FILTER (WHERE chain_id IS NULL)     AS legacy_rows,
       count(*) FILTER (WHERE chain_id IS NOT NULL) AS identified_rows
  FROM structs.ledger;

SELECT * FROM structs.api_inventory_reconcile(false);

SELECT count(*) FROM (
    SELECT * FROM view.work_live
    EXCEPT
    SELECT object_id, player_id, target_id, category, block_start,
           difficulty_target, location_type, location_id, planet_id
      FROM structs.api_work
) d;

SELECT count(*) FROM sync_state.handler_error_log
 WHERE composite_key = 'structs.structs.EventDelete.objectId'
   AND created_at > now() - interval '1 day';
```
