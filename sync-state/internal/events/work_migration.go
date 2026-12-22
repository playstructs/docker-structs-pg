package events

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The pre-block clock is emitted after auditProductionLoad has repaired the
// raw status bits and grid. Check that exact boundary, before a transaction in
// the same block can book another job. Reading view.grid or view.struct_status
// here could mask an omitted receipt. Mirror the keeper's 25,000 base draw,
// pending builds, and live non-production draw in a single grouped scan.
func checkMigrationLoads(ctx context.Context, tx pgx.Tx) error {
	const query = `
	WITH live AS (
		SELECT u.owner, t.build_draw_p, t.passive_draw_p,
			mod(div(coalesce(a.val,0),2),2)=0 AS building,
			mod(div(coalesce(a.val,0),4),2)=1 AS online,
			t.planetary_mining='oreMiningRig' OR t.planetary_refinery='oreRefinery' AS producer,
			t.id IS NULL AS missing_type
		FROM structs.struct u
		LEFT JOIN structs.struct_type t ON t.id=u.type
		LEFT JOIN structs.struct_attribute a ON a.id='1-'||u.id
		WHERE u.is_destroyed IS NOT TRUE AND mod(div(coalesce(a.val,0),32),2)=0
	), draw AS (
		SELECT owner,
			sum(CASE WHEN building THEN build_draw_p ELSE 0 END
				+ CASE WHEN online THEN passive_draw_p ELSE 0 END) AS total,
			bool_or(missing_type OR (building AND build_draw_p IS NULL)
				OR (online AND (producer OR passive_draw_p IS NULL))) AS invalid
		FROM live GROUP BY owner
	)
	SELECT p.id FROM structs.player p
	LEFT JOIN draw d ON d.owner=p.id
	LEFT JOIN structs.grid g ON g.id='4-'||p.id
	WHERE d.invalid OR g.val IS DISTINCT FROM 25000+coalesce(d.total,0)
	LIMIT 1`
	var player string
	err := tx.QueryRow(ctx, query).Scan(&player)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check production migration: %w", err)
	}
	return fmt.Errorf("invalid production migration status or structs load for %s", player)
}
