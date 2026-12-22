# Handoff: v0.21.0 planet ore clocks on grass

For **structs-webapp** (`TaskManager` / `TaskWorker` / any `grass` listener that starts mine or refine PoW).

structsd v0.21.0 (`MigrateOreClocksToPlanet`) moved shared mine/refine clocks from per-struct attributes onto the **planet**. sync-state still emits the same grass category names. The **detail shape and how many events you get** changed.

Build, raid, and shield grass are unchanged.

## What stayed the same

- Category names: `struct_block_ore_mine_start` and `struct_block_ore_refine_start`. No new `structs.grass_category` values.
- Envelope: `PLANET_ACTIVITY_NOTIFY` on `structs.planet_activity` insert (`planet_id`, `category`, `detail`, `block_height`).
- `struct_block_build_start` is still per-struct (struct attr `2-`), detail `{struct_id, block}`.
- `shield_change` and `block_raid_start` are unchanged.
- PoW complete messages and hash input still key on **struct id**:

```
{structId}MINE{blockStart}NONCE{nonce}
{structId}REFINE{blockStart}NONCE{nonce}
```

Only the source of `blockStart` moved. Every eligible struct on a planet shares that planet's clock.

## Breaking change

| | Before (struct attrs 3 / 4) | After (planet attrs 12 / 13) |
|---|---|---|
| Emitter | One grass row per struct clock write | One grass row per **planet** clock change |
| `detail` | `{ "struct_id": "5-N", "block": 100 }` | `{ "planet_id": "2-P", "block": 100 }` |
| Who owns the clock | That struct | The planet; all online rigs / refineries on it share `block` |
| Leftover struct `3-` / `4-` | Emitted grass | Indexed (val=0 on clear) — **no grass** |

`planet_id` is also the activity row column. `detail.struct_id` will be **absent**.

`block: 0` still emits when the planet clock clears. The attribute row is kept at `val = 0` (not deleted) so `updated_since` and by-id reads can see the clear. Treat `block: 0` as cancel/reset; do not start a new task.

```json
{
  "planet_id": "2-7",
  "category": "struct_block_ore_mine_start",
  "detail": { "planet_id": "2-7", "block": 1283900 },
  "block_height": 1283900
}
```

Clear:

```json
{
  "planet_id": "2-7",
  "category": "struct_block_ore_mine_start",
  "detail": { "planet_id": "2-7", "block": 0 }
}
```

## How to spawn work

1. On `struct_block_ore_mine_start` / `struct_block_ore_refine_start`, **do not** read `detail.struct_id`.
2. Take `planet_id` + `detail.block`.
3. Resolve eligible structs from `view.work` (`category` `MINE` or `REFINE`) for structs on that planet. Eligibility is unchanged: online status bit, `oreMiningRig` / `oreRefinery`, buried-ore / player-ore checks. There is still no `block_start > 0` filter.
4. Hash each struct with the **shared** planet `block_start`.

`view.work` lookups after structs-pg `view-work-20260824-planet-ore-clocks`:

- MINE `block_start` = planet attr `'12-' || struct.location_id`
- REFINE `block_start` = planet attr `'13-' || struct.location_id`
- RAID `block_start` = still `'10-' || planet.id`

`view.struct.block_start_ore_mine` / `block_start_ore_refine` now read those same planet ids via `struct.location_id`. `block_start_build` is still `'2-' || struct.id`.

## New planet attributes with **no** grass

Indexed on `structs.planet_attribute` and exposed on `view.planet`. Do not wait for a grass category.

| Attr prefix | Stored `attribute_type` | `view.planet` column | Meaning |
|---|---|---|---|
| `11-` | `blockRaiderArrived` | `block_raider_arrived` | Raid-pause clock |
| `14-` | `oreMiningActiveQuantity` | `ore_mining_active_quantity` | Online rig count |
| `15-` | `oreRefiningActiveQuantity` | `ore_refining_active_quantity` | Online refinery count |

If the webapp later needs grass for these, that is a follow-up (new enum values + sync-state emit). They are not required for `view.work`.

## Required webapp changes

- [ ] Stop using `detail.struct_id` on mine/refine start events.
- [ ] Start or refresh tasks from `planet_id` + `view.work` (all eligible structs on that planet).
- [ ] Treat `detail.block === 0` as clock cleared (cancel/reset).
- [ ] Ignore leftover struct-attr 3/4 events if any still appear in old replays; tip sync-state will not emit them.
- [ ] Read shared clocks from `view.work` / `view.struct` / `view.planet` (attrs 12/13), not struct attrs `3-` / `4-`.
- [ ] Optional: show `view.planet.block_raider_arrived` and active-quantity columns; no grass for those yet.
