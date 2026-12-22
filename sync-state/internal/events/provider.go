package events

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// providerHandler ports cache.handle_event_provider
// (cache-trigger-add-queue-20260121-bigly-refactor.sql:606-700).
//
// rate is the chain's Coin-shaped {amount, denom} object; the SQL handler
// destructures it into rate_amount / rate_denom and we do the same.
type providerHandler struct{}

func (providerHandler) CompositeKey() string {
	return "structs.structs.EventProvider.provider"
}

const providerUpsertSQL = `
INSERT INTO structs.provider (
    id, index, substation_id,
    rate_amount, rate_denom,
    access_policy,
    capacity_minimum, capacity_maximum,
    duration_minimum, duration_maximum,
    provider_cancellation_penalty, consumer_cancellation_penalty,
    creator, owner,
    rate_capacity, closing, collateral_reserve, pending_earnings, reserve_set_aside,
    created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, NOW(), NOW())
ON CONFLICT (id) DO UPDATE
   SET substation_id                 = EXCLUDED.substation_id,
       rate_amount                   = EXCLUDED.rate_amount,
       rate_denom                    = EXCLUDED.rate_denom,
       access_policy                 = EXCLUDED.access_policy,
       capacity_minimum              = EXCLUDED.capacity_minimum,
       capacity_maximum              = EXCLUDED.capacity_maximum,
       duration_minimum              = EXCLUDED.duration_minimum,
       duration_maximum              = EXCLUDED.duration_maximum,
       provider_cancellation_penalty = EXCLUDED.provider_cancellation_penalty,
       consumer_cancellation_penalty = EXCLUDED.consumer_cancellation_penalty,
       owner                         = EXCLUDED.owner,
       rate_capacity                 = EXCLUDED.rate_capacity,
       closing                       = EXCLUDED.closing,
       collateral_reserve            = EXCLUDED.collateral_reserve,
       pending_earnings              = EXCLUDED.pending_earnings,
       reserve_set_aside             = EXCLUDED.reserve_set_aside,
       updated_at                    = NOW()
 WHERE structs.provider.substation_id    IS DISTINCT FROM EXCLUDED.substation_id
    OR structs.provider.rate_amount      IS DISTINCT FROM EXCLUDED.rate_amount
    OR structs.provider.rate_denom       IS DISTINCT FROM EXCLUDED.rate_denom
    OR structs.provider.access_policy    IS DISTINCT FROM EXCLUDED.access_policy
    OR structs.provider.capacity_minimum IS DISTINCT FROM EXCLUDED.capacity_minimum
    OR structs.provider.capacity_maximum IS DISTINCT FROM EXCLUDED.capacity_maximum
    OR structs.provider.duration_minimum IS DISTINCT FROM EXCLUDED.duration_minimum
    OR structs.provider.duration_maximum IS DISTINCT FROM EXCLUDED.duration_maximum
    OR structs.provider.provider_cancellation_penalty IS DISTINCT FROM EXCLUDED.provider_cancellation_penalty
    OR structs.provider.consumer_cancellation_penalty IS DISTINCT FROM EXCLUDED.consumer_cancellation_penalty
    OR structs.provider.rate_capacity IS DISTINCT FROM EXCLUDED.rate_capacity
    OR structs.provider.closing IS DISTINCT FROM EXCLUDED.closing
    OR structs.provider.collateral_reserve IS DISTINCT FROM EXCLUDED.collateral_reserve
    OR structs.provider.pending_earnings IS DISTINCT FROM EXCLUDED.pending_earnings
    OR structs.provider.reserve_set_aside IS DISTINCT FROM EXCLUDED.reserve_set_aside
    OR structs.provider.owner IS DISTINCT FROM EXCLUDED.owner
 RETURNING (OLD.id, OLD.owner, OLD.rate_amount, OLD.rate_denom, OLD.rate_capacity, OLD.closing, OLD.reserve_set_aside)
     IS DISTINCT FROM
     (NEW.id, NEW.owner, NEW.rate_amount, NEW.rate_denom, NEW.rate_capacity, NEW.closing, NEW.reserve_set_aside)`

func (providerHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.DecodeVersioned[payload.Provider](raw, bctx.V024Active(),
		"rateCapacity", "closing", "collateralReserve", "pendingEarnings", "reserveSetAside")
	if err != nil {
		return err
	}
	if p.ID == "" {
		return fmt.Errorf("provider: empty id")
	}
	var reserve, pending any
	if bctx.V024Active() {
		reserve, pending, err = providerAccounting(p.CollateralReserve, p.PendingEarnings)
		if err != nil {
			return err
		}
		if applied, err := economyEventApplied(ctx, tx, bctx, "provider", p.ID); err != nil || applied {
			return err
		}
	} else {
		p.RateCapacity, p.Closing, p.ReserveSetAside = 1, false, false
	}
	if p.RateCapacity == 0 {
		p.RateCapacity = 1
	}
	var rankingChanged bool
	err = tx.QueryRow(ctx, providerUpsertSQL,
		p.ID,
		p.Index.Int64(),
		payload.NullableText(p.SubstationID),
		p.Rate.Amount.PgValue(),
		payload.NullableText(p.Rate.Denom),
		payload.NullableText(p.AccessPolicy),
		p.CapacityMinimum.PgValue(),
		p.CapacityMaximum.PgValue(),
		p.DurationMinimum.PgValue(),
		p.DurationMaximum.PgValue(),
		p.ProviderCancellationPenalty.PgValue(),
		p.ConsumerCancellationPenalty.PgValue(),
		payload.NullableText(p.Creator),
		payload.NullableText(p.Owner),
		p.RateCapacity.PgValue(), p.Closing, reserve, pending, p.ReserveSetAside,
	).Scan(&rankingChanged)
	if err != nil && err != pgx.ErrNoRows {
		return fmt.Errorf("provider upsert id=%s: %w", p.ID, err)
	}
	if err := upsertPlayerObject(ctx, tx, p.ID, p.Owner); err != nil {
		return err
	}
	if rankingChanged {
		bctx.Dirty.Provider(p.ID)
	}
	if bctx.V024Active() {
		return recordEconomyPosition(ctx, tx, bctx, "provider", p.ID)
	}
	return nil
}
