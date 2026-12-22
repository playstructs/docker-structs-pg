package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// agreementHandler ports cache.handle_event_agreement
// (cache-trigger-add-queue-20260121-bigly-refactor.sql:92-160).
// UPSERT structs.agreement + structs.player_object(id, owner) sidecar.
type agreementHandler struct{}

func (agreementHandler) CompositeKey() string {
	return "structs.structs.EventAgreement.agreement"
}

const agreementUpsertSQL = `
INSERT INTO structs.agreement (
    id, provider_id, allocation_id, capacity, start_block, end_block,
    creator, owner, created_at, updated_at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, NOW(), NOW())
ON CONFLICT (id) DO UPDATE
   SET provider_id = EXCLUDED.provider_id,
       capacity    = EXCLUDED.capacity,
       start_block = EXCLUDED.start_block,
       end_block   = EXCLUDED.end_block,
       updated_at  = NOW()
 WHERE structs.agreement.provider_id IS DISTINCT FROM EXCLUDED.provider_id
    OR structs.agreement.capacity    IS DISTINCT FROM EXCLUDED.capacity
    OR structs.agreement.start_block IS DISTINCT FROM EXCLUDED.start_block
    OR structs.agreement.end_block   IS DISTINCT FROM EXCLUDED.end_block
 RETURNING OLD.provider_id`

func (agreementHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.Agreement](raw)
	if err != nil {
		return err
	}
	if p.ID == "" {
		return fmt.Errorf("agreement: empty id")
	}
	var previous *string
	err = tx.QueryRow(ctx, agreementUpsertSQL,
		p.ID,
		payload.NullableText(p.ProviderID),
		payload.NullableText(p.AllocationID),
		p.Capacity.PgValue(),
		p.StartBlock.PgValue(),
		p.EndBlock.PgValue(),
		payload.NullableText(p.Creator),
		payload.NullableText(p.Owner),
	).Scan(&previous)
	changed := err == nil
	if !changed && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("agreement upsert id=%s: %w", p.ID, err)
	}
	if err := upsertPlayerObject(ctx, tx, p.ID, p.Owner); err != nil {
		return err
	}
	// Duration and capacity changes preserve the provider agreement count.
	if changed && derefStr(previous) != p.ProviderID {
		bctx.Dirty.Provider(derefStr(previous))
		bctx.Dirty.Provider(p.ProviderID)
	}
	return nil
}
