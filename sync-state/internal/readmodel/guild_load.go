package readmodel

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/timing"
)

// Keep both sides in PostgreSQL NUMERIC. A single invalid booking contributes
// MaxUint64, and the guild total can exceed that even with just two members.
type guildLoad struct {
	guild, member, total string
}

// The aggregate inside LATERAL keeps the effective grid lookup scoped to one
// player even with a generic plan. Use the same calculation on both sides of
// dispatch, including a zero contribution after the last grid row is deleted.
const memberLoadSQL = `
CROSS JOIN LATERAL (
    SELECT COALESCE(MAX(gr.val) FILTER (WHERE gr.attribute_type='load'), 0)
         + COALESCE(MAX(gr.val) FILTER (WHERE gr.attribute_type='structsLoad'), 0) AS val
    FROM view.grid gr
    WHERE gr.object_id=p.id AND gr.attribute_type IN ('load','structsLoad')
) load`

// CaptureGuildLoads runs once under the writer lock before any event writes.
// Candidates are a hint. Only owners subsequently marked by handlers can be
// applied, and a missing owner or a stale projection forces full recomputation.
func (d *Dirty) CaptureGuildLoads(ctx context.Context, tx pgx.Tx, ids []string, height int64) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `
SELECT p.id, p.guild_id, load.val::text, a.member_load::text
FROM structs.player p
JOIN structs.api_leaderboard_guild a ON a.guild_id=p.guild_id
`+memberLoadSQL+`
WHERE p.id=ANY($1::varchar[]) AND EXISTS (
    SELECT FROM structs.api_refresh_state r
    JOIN structs.production_clock c ON c.height=r.source_height AND c.block_time=r.source_time
    WHERE r.model='leaderboard_guild' AND r.source_height=$2
)`, pgx.QueryExecModeExec, ids, height-1)
	if err != nil {
		return err
	}
	defer rows.Close()
	d.previousLoads = make(map[string]guildLoad, len(ids))
	for rows.Next() {
		var id string
		var v guildLoad
		if err := rows.Scan(&id, &v.guild, &v.member, &v.total); err != nil {
			return err
		}
		d.previousLoads[id] = v
	}
	return rows.Err()
}

// Replace each affected member's contribution exactly once, regardless of
// how many grid and production snapshots the block contained. Recheck the
// membership and original total before updating any guild. If even one
// baseline is missing, the caller rebuilds all affected groups instead.
// Before the work queue drains, also check for changed rig or planet
// evidence belonging to another booked player in these guilds.
func applyGuildLoadChanges(ctx context.Context, tx pgx.Tx, d *Dirty) (bool, error) {
	if len(d.previousLoads) < len(d.LoadPlayers) {
		return false, nil
	}
	var players, guilds, members, totals []string
	for id := range d.LoadPlayers {
		v, ok := d.previousLoads[id]
		if !ok {
			return false, nil
		}
		players = append(players, id)
		guilds = append(guilds, v.guild)
		members = append(members, v.member)
		totals = append(totals, v.total)
	}
	var count, groups int
	err := tx.QueryRow(ctx, `
WITH changes AS (
    SELECT g.id AS guild_id, g.name AS onchain_name, COUNT(*) AS n, SUM(load.val-b.member::numeric) AS delta
    FROM unnest($1::varchar[], $2::varchar[], $3::text[], $4::text[]) b(id,guild_id,member,total)
    JOIN structs.player p ON p.id=b.id AND p.guild_id=b.guild_id
    JOIN structs.guild g ON g.id=p.guild_id
    JOIN structs.api_leaderboard_guild a ON a.guild_id=b.guild_id AND a.member_load=b.total::numeric
    `+memberLoadSQL+`
    GROUP BY g.id
    HAVING SUM(b.member::numeric) <= MAX(a.member_load)
), coverage AS (
    SELECT COALESCE(SUM(n),0)::bigint AS n, COUNT(*) AS groups FROM changes
    WHERE NOT EXISTS (
        SELECT FROM structs.production_slot s JOIN structs.player p ON p.id=s.player_id
        WHERE s.job_day IS NOT NULL AND p.guild_id=ANY($2::varchar[]) AND s.player_id<>ALL($1::varchar[])
          AND (s.struct_id IN (SELECT id FROM structs.api_work_dirty WHERE kind='struct')
            OR s.planet_id IN (SELECT id FROM structs.api_work_dirty WHERE kind='planet'))
    )
), applied AS (
    UPDATE structs.api_leaderboard_guild a
       SET member_load=a.member_load+c.delta, name=gm.name, onchain_name=c.onchain_name
    FROM changes c LEFT JOIN structs.guild_meta gm ON gm.id=c.guild_id
    CROSS JOIN coverage ok
    WHERE a.guild_id=c.guild_id AND ok.n=cardinality($1::varchar[])
      AND (c.delta<>0 OR (a.name,a.onchain_name) IS DISTINCT FROM (gm.name,c.onchain_name))
)
SELECT n, groups FROM coverage`, pgx.QueryExecModeExec, players, guilds, members, totals).Scan(&count, &groups)
	if err != nil {
		return false, fmt.Errorf("update member loads: %w", err)
	}
	if count != len(players) {
		return false, nil
	}
	timing.Count(ctx, "projection_guilds", int64(groups))
	timing.Count(ctx, "projection_load_deltas", int64(count))
	return true, nil
}
