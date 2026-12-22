package verify

import "testing"

func TestLedgerBalanceBaseUnitsAndStakingGaps(t *testing.T) {
	pool := connectPool(t)
	ctx := t.Context()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	in := Inputs{Pool: tx, ChainID: uniqueChainID(t)}
	check := func(negative, gaps int64) {
		t.Helper()
		r := checkLedgerBalanceSanity(ctx, in)
		want := StatusPass
		if negative+gaps != 0 {
			want = StatusFail
		}
		if r.Status != want || r.Counts["negative_balances"] != negative || r.Counts["missing_staking_legs"] != gaps {
			t.Fatalf("want %d negative and %d missing, got %+v", negative, gaps, r)
		}
	}
	insert := func(index int, account, other, action, direction, denom string, units int64) {
		t.Helper()
		_, err := tx.Exec(ctx, `INSERT INTO structs.ledger
			(time, chain_id, block_height, tx_index, msg_index, event_index, address, counterparty, action, direction, denom, amount_p)
			VALUES (now(), $1, 1, 0, -1, $2, $3, $4, $5, $6, $7, $8)`,
			in.ChainID, index, account, other, action, direction, denom, units)
		if err != nil {
			t.Fatal(err)
		}
	}
	// The displayed credits both floor to zero. The exact balance is zero.
	insert(0, "exact", "other", "received", "credit", "uguild.0-5", 600000)
	insert(8, "exact", "other", "received", "credit", "uguild.0-5", 400000)
	insert(16, "exact", "other", "sent", "debit", "uguild.0-5", 1000000)
	check(0, 0)
	// A single base unit short is a real deficit even when it displays as zero.
	insert(24, "short", "other", "sent", "debit", "uguild.0-5", 1)
	check(1, 0)
	insert(32, "short", "other", "received", "credit", "uguild.0-5", 1)
	insert(40, "owner", "other", "received", "credit", "ualpha", 20)
	insert(48, "owner", "structsvaloper1test", "infused", "debit", "ualpha", 10)
	check(0, 1)
	insert(51, "structs1fl48vsnmsdzcv85q5d2q4z5ajdha8yu336xgfl", "owner", "infused", "credit", "ualpha", 10)
	check(0, 0)
}
