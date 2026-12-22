# Handoff: Structs.app needs from structs-pg (2026-09-04)

For the **structs-pg** / Guild API teams. Compiled from Structs.app’s move off the public LCD onto a local Guild API snapshot.

**sync-state at `eb30ede` (2026-08-24) already names planet attrs 11–15 and emits ore-start grass.** Local stacks on that tip work. Production does not — it is running an older writer (or retired `cache.*` triggers). Most remaining asks are sqitch / docs in this repo’s sibling `playstructs/structs-pg`.

sync-state keep-zero (empty/`0` → upsert `val=0` instead of DELETE) is owned by docker-structs-pg, not structs-pg.

---

## P0 — Deploy + repair unnamed 11–15 rows

### 1. Deploy sync-state at `eb30ede` or later

Until production runs that image:

- `/api/planet-attribute/type/blockStartOreMine` stays `[]` even for new planets
- ore-start grass (`struct_block_ore_mine_start` / `_refine_start`) stays silent

No new `planet_attribute` notify trigger is required for ore clocks. Once the writer is current, `PLANET_ACTIVITY_NOTIFY` already streams those categories (including `block: 0` on clear).

### 2. One-time repair (ship as sqitch)

`ON CONFLICT` on the writer only rewrites `val`, so unnamed rows never self-heal. Idempotent:

```sql
-- Preflight (optional)
SELECT split_part(id, '-', 1) AS prefix, count(*)
  FROM structs.planet_attribute
 WHERE attribute_type IS NULL
   AND split_part(id, '-', 1) IN ('11', '12', '13', '14', '15')
 GROUP BY 1
 ORDER BY 1;

UPDATE structs.planet_attribute
SET attribute_type = CASE split_part(id, '-', 1)
        WHEN '11' THEN 'blockRaiderArrived'
        WHEN '12' THEN 'blockStartOreMine'
        WHEN '13' THEN 'blockStartOreRefine'
        WHEN '14' THEN 'oreMiningActiveQuantity'
        WHEN '15' THEN 'oreRefiningActiveQuantity'
    END
WHERE attribute_type IS NULL
  AND split_part(id, '-', 1) IN ('11', '12', '13', '14', '15');

-- Postflight: expect 0 remaining for those prefixes
SELECT count(*) FROM structs.planet_attribute
 WHERE attribute_type IS NULL
   AND split_part(id, '-', 1) IN ('11', '12', '13', '14', '15');
```

Stored string keys (what the API / GRASS / views use) — not proto enum names `planetBlockStartOreMine` / `planetBlockStartOreRefine`.

### 3. Guard against the next hole

After repair **and** after production is on `eb30ede+`, add `attribute_type NOT NULL` or a `CHECK` deriving the label from `split_part(id,'-',1)` on `planet_attribute`, `struct_attribute`, and `grid`. Applying `NOT NULL` while the old writer still inserts types 11–15 as NULL will fail inserts.

Suggested order: deploy new writer → run repair → add constraint.

---

## P0 — Re-seed stale `planet_attribute` (ore clocks / view.work)

**Symptom:** `view.work.block_start` for MINE/REFINE lags the chain when the
planet’s attr 12/13 last changed before the new sync-state cutover. Example
planet `2-27693`: chain `2470534` vs DB `2463969`. Clients solving against
the stale value are rejected by the keeper.

**Cause:** `ON CONFLICT … WHERE val IS DISTINCT FROM` never revisits a row
until the chain emits a new value. Missed events in a gap stay forever.

### Preferred: restart sync-state (startup sweep)

`SweepPlanetAttributes` pages `/structs/planet_attribute` (same path as
update-cache — **not** `/structs/structs/…`, which is HTTP 501 /
gRPC Unimplemented on this chain), upserts every planet row (forces
`attribute_type`), zeros pruned ids, and prints `upserted` / `zeroed` /
`fetched`. Default on (`SYNC_STATE_PLANET_ATTRIBUTE_SWEEP=true`). No
`planet_activity` emits.

### Manual one-shot (no restart)

Export TSV from the LCD then run
[`sync-state/sql/repair-planet-attribute-from-lcd.sql`](../sql/repair-planet-attribute-from-lcd.sql).

### After re-seed: `attribute_type NOT NULL`

Same as §3 above — only after the writer is current and unnamed rows are gone.

### Verify

```sql
SELECT val FROM structs.planet_attribute WHERE id = '12-2-27693';
SELECT block_start FROM view.work WHERE object_id = '5-234309';
-- GET /api/planet-attribute/type/blockStartOreMine → non-empty
```

---

## P1 — Struct state on catalog rows

`view.struct` already exposes `health` and `status` from struct attributes. Catalog list / batch object reads still N+1 into `/api/struct/{id}` for hull flags.

Ask: columns on `view.struct` (or a thin `view.struct_state`) with:

- `status` (bit-flag)
- `health`
- `is_built`
- `is_online`
- `is_destroyed` (`structs.struct.is_destroyed` already exists)
- `protected_struct_id` (from attr `5-`)

Indexed by struct id so `/api/struct/list/*` and `/api/objects?ids=` can project once.

---

## P2 — Make `view.work` self-describing

Today: `object_id, player_id, target_id, category, block_start, difficulty_target`.

For MINE / REFINE the clock belongs to the rig’s planet (`'12-' || location_id` / `'13-' || location_id`), but the row does not name the planet. Add `location_type`, `location_id` (and optional `planet_id` if fleet-located rigs ever apply). Verified: MINE `block_start` already equals the planet’s `12-` attribute.

---

## P2 — Keep-zero (not structs-pg)

Attribute writers historically DELETE on empty/numeric 0. That blocks `updated_since` and conflates “never indexed” with “cleared”.

**Owned by sync-state** in docker-structs-pg: planet and struct attribute handlers now upsert `val = 0`. Do not paper over this with a `BEFORE DELETE` trigger that converts deletes to updates — it would fight the indexer.

Grid already keeps numeric 0; empty-string grid deletes are unchanged.

---

## P3 — Document attribute id grammar

Grammar (already in sync-state handler comments and the ore-clock grass handoff):

```
<attr index>-<object type index>-<object index>[-<sub index>]
```

Object type indexes follow the chain `objectType` enum (`1` player, `2` planet, `5` struct, …). Sub index appears on `typeCount` rows (`6-1-100-1`).

Please add one paragraph to `api/webapp/*-attribute.md` and `schemas/entities.md` where API clients look.

---

## Clock-clear grass

No new trigger. After the indexer is current, confirm on the production stream that a mine/refine clear arrives as `struct_block_ore_*_start` with `detail.block = 0` via `PLANET_ACTIVITY_NOTIFY`. Types 11 / 14 / 15 still have no dedicated grass unless you add a follow-up.
