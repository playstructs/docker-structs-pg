package backfill

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/lcd"
	"sync-state/internal/payload"
	"sync-state/internal/readmodel"
)

// Old writers expected locationListEnd and did not persist count or extra.
// Fetch only when rows still lack those fields. Never fill a blank queue
// from the number of known fleets or from the tip of a different block.
func FillPlanetQueues(ctx context.Context, in PlanetAttributeInputs) (int64, error) {
	boundary, err := readBoundary(ctx, in.Pool, in.ChainID)
	if err != nil || boundary.height == 0 {
		return 0, err
	}
	var needed bool
	if err := in.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM structs.planet
      WHERE location_list_count IS NULL OR location_list_extra IS NULL)`).Scan(&needed); err != nil || !needed {
		return 0, err
	}
	gateway, limit, err := legacyGateway(ctx, in)
	if err != nil {
		return 0, err
	}
	rows, err := planetQueues(ctx, gateway, boundary.height, limit)
	if err != nil {
		return 0, err
	}
	tx, err := in.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if err = readmodel.Lock(ctx, tx); err != nil {
		return 0, err
	}
	if err = boundary.check(ctx, tx); err != nil {
		return 0, err
	}
	n, err := applyPlanetQueues(ctx, tx, rows)
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return n, nil
}

func legacyGateway(ctx context.Context, in PlanetAttributeInputs) (lcd.Client, int, error) {
	if in.LCDBase == "" {
		return lcd.Client{}, 0, fmt.Errorf("missing LCD URL")
	}
	if in.HTTPClient == nil {
		in.HTTPClient = &http.Client{Timeout: 60 * time.Second}
	}
	if in.PageLimit <= 0 || in.PageLimit > 1000 {
		in.PageLimit = 1000
	}
	gateway := lcd.Client{BaseURL: in.LCDBase, HTTP: in.HTTPClient}
	return gateway, in.PageLimit, gateway.ValidateChain(ctx, in.ChainID)
}

func applyPlanetQueues(ctx context.Context, tx pgx.Tx, rows [][]any) (int64, error) {
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE chain_queue(id text PRIMARY KEY, first_id text, last_id text, visitors numeric, extra numeric) ON COMMIT DROP`); err != nil {
		return 0, err
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"chain_queue"}, []string{"id", "first_id", "last_id", "visitors", "extra"}, pgx.CopyFromRows(rows)); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `UPDATE structs.planet p SET location_list_end=q.last_id,location_list_count=q.visitors,location_list_extra=q.extra
        FROM chain_queue q WHERE p.id=q.id AND nullif(p.location_list_start,'') IS NOT DISTINCT FROM nullif(q.first_id,'')
        AND (p.location_list_count IS NULL OR p.location_list_extra IS NULL)`)
	if err != nil {
		return 0, err
	}
	var missing int64
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM structs.planet WHERE location_list_count IS NULL OR location_list_extra IS NULL`).Scan(&missing); err != nil {
		return 0, err
	}
	if missing > 0 {
		return 0, fmt.Errorf("snapshot missing or mismatched queue heads for %d planets", missing)
	}
	return tag.RowsAffected(), nil
}

func planetQueues(ctx context.Context, gateway lcd.Client, height int64, limit int) ([][]any, error) {
	// A fetched but empty response still needs the missing-row check.
	rows := make([][]any, 0)
	err := gateway.Pages(ctx, "/structs/planet", "Planet", height, limit, func(raw json.RawMessage) error {
		p, err := payload.DecodeRequired[payload.Planet](raw, "id", "locationListStart", "locationListLast", "locationListCount", "locationListExtra")
		if err != nil {
			return err
		}
		if !validObjectID(p.ID, "2") || p.LocationListCount == nil || p.LocationListLast == nil || p.LocationListExtra == nil {
			return fmt.Errorf("incomplete visitor queue for %q", p.ID)
		}
		// A sole visitor could leave a dangling tail in v0.23. Preserve the
		// exact native tail (which still blocks trades) until the keeper
		// clears it. Only the keeper can establish that nobody is present.
		empty := *p.LocationListCount == 0
		validTail := validObjectID(*p.LocationListLast, "9")
		if (empty && (p.LocationListStart != "" || (*p.LocationListLast != "" && !validTail))) ||
			(!empty && (!validObjectID(p.LocationListStart, "9") || !validTail)) {
			return fmt.Errorf("invalid queue endpoints for %s", p.ID)
		}
		rows = append(rows, []any{p.ID, payload.NullableText(p.LocationListStart), payload.NullableText(*p.LocationListLast), uint64(*p.LocationListCount), uint64(*p.LocationListExtra)})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}
