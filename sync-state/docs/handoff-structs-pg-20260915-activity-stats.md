# sync-state: activity attribution, game stats, operations (2026-09-15)

This is the docker-structs-pg / sync-state response to the structs-pg
handoff of the same date. **No handler or `planet_activity` write path
changed.** Attribution is a database trigger on `COPY FROM`. This repo
adds the requested tooling guardrails and image GUCs.

Companion: ingest still requires the `*-20260915-*` sqitch changes
before `ValidateSchema` will let a writer start.

## Not required of sync-state (DB-owned)

`planet_activity_player` (and the caggs, `stat_rollup*`, drift table,
pg_cron jobs) are maintained by trigger / Timescale / `pg_cron`.
`structs_indexer` already has DML on the side table and `EXECUTE` on
backfill/reconcile. `bootstrap.sql` does not create or drop them.

`buffers.flushPlanetActivity` still uses `pgx.CopyFrom`. Row triggers
fire, so `planet_activity_attribute` runs in the same block transaction
and sees ownership written earlier in that block.

## Guardrails shipped

### `readmodel.ValidateSchema`

Requires `structs.planet_activity_player` (the table only — not the
caggs or `stat_rollup`). Ingest FATALs until the 20260915 sqitch
changes are deployed.

### Rewind / height-based delete

`rewind` is still unimplemented. `db.DeletePlanetActivityAfter` deletes
`planet_activity_player` then `planet_activity` for `block_height > H`
in one transaction. The rewind stub points at it. If a repair forgets
the side delete, the nightly reconciler logs `orphan`.

### `doctor`

Two WARNs next to the cache-era `droppedTriggers` checks:

- trigger `planet_activity_attribute` on `structs.planet_activity` must
  exist and not be disabled (`tgenabled <> 'D'`)
- `max(time)` on `planet_activity_player` within 5 minutes of
  `max(time)` on `planet_activity`

## Docker / image

Already in this repo from the previous handoff:

- `docker-compose.example.yml` `shm_size: 1gb` on `structs-pg`
- `pg_stat_statements` in `shared_preload_libraries`
  (`conf.d/structs-preload.conf` at start)

New in this delivery:

- `track_functions = pl` in the image `postgresql.conf` and at start via
  `conf.d/structs-stats.conf` (reload-only; existing `pgetc` volumes
  pick it up on the next container start)

## Not in this repo

- **pgbouncer** in transaction mode in front of `structs-pg` for
  `structs_webapp` only (docker-structs-guild). Sync-state must keep a
  direct connection (advisory lock, `LISTEN`, long transactions).
- `NOSUPERUSER` for `structs_webapp` (image/ops).
- Switching per-block `api_work` maintenance to
  `SELECT structs.api_work_refresh($height, $time)` — done; see
  `handoff-structs-pg-20260914-ledger-work.md` §5.

## Operator checks after deploy

```sql
SELECT change FROM sqitch.changes WHERE change LIKE '%20260915%' ORDER BY committed_at;

SELECT tgname, tgenabled FROM pg_trigger
 WHERE tgrelid = 'structs.planet_activity'::regclass;
-- planet_activity_attribute  O   (and planet_activity_notify)

SELECT (SELECT max(time) FROM structs.planet_activity) parent,
       (SELECT max(time) FROM structs.planet_activity_player) side;

SELECT name, setting FROM pg_settings
 WHERE name IN ('shared_preload_libraries', 'track_functions');

SELECT * FROM pg_stat_user_functions
 WHERE funcname IN ('planet_activity_attribute','api_work_refresh','stat_rollup_snapshot')
 ORDER BY total_time DESC;
```
