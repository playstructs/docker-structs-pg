package readmodel

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestV024ProviderLeaderboard(t *testing.T) {
	integrationTx(t, func(ctx context.Context, tx pgx.Tx) {
		const provider = "10-990672"
		if _, err := tx.Exec(ctx, `INSERT INTO structs.provider
			(id, owner, rate_amount, rate_denom, rate_capacity, closing, collateral_reserve, pending_earnings, reserve_set_aside)
			VALUES ($1, '1-990672', 7, 'ualpha', 18446744073709551615, true, 3, 0, true)`, provider); err != nil {
			t.Fatal(err)
		}
		d := NewDirty()
		d.Provider(provider)
		if err := recomputeProviders(ctx, tx, d); err != nil {
			t.Fatal(err)
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT rate_capacity=18446744073709551615 AND rate_amount=7
			AND closing AND reserve_set_aside AND agreement_count=0
			FROM structs.api_leaderboard_provider WHERE provider_id=$1`, provider).Scan(&ok); err != nil || !ok {
			t.Fatalf("inconsistent provider terms: %v", err)
		}
	})
}
