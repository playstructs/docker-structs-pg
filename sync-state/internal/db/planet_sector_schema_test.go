package db

import (
	"context"
	"strings"
	"testing"
)

func TestEconomySchema_PlanetSectorRequired(t *testing.T) {
	pool, ctx := connectPool(t), context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// Simulate a missing base column without dropping dependent views such as
	// the legacy planet view retained for pre-activation rollback.
	if _, err := tx.Exec(ctx, `ALTER TABLE structs.planet RENAME COLUMN sector TO missing_sector`); err != nil {
		t.Fatal(err)
	}
	if err := CheckEconomySchema(ctx, tx); err == nil || !strings.Contains(err.Error(), "structs.planet.sector") {
		t.Fatalf("missing sector migration accepted: %v", err)
	}
}
