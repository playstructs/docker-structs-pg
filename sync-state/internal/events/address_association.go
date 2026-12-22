package events

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// addressAssociationHandler ports cache.handle_event_address_association
// (cache-trigger-add-queue-20260223-add-player-address.sql:5-52, the
// player-exists-guarded successor to the bigly-refactor body).
//
// Composes player_id as "1-" + playerIndex, the same way the SQL does.
// SILENTLY skips if structs.player row for that id doesn't exist — this
// matches the 20260223 guard.
//
// Both this handler and addressHandler UPSERT structs.player_address
// keyed on (address). When both events fire for the same address in a
// block, chain order determines the final state of status/player_id.
type addressAssociationHandler struct{}

func (addressAssociationHandler) CompositeKey() string {
	return "structs.structs.EventAddressAssociation.addressAssociation"
}

func (addressAssociationHandler) Handle(ctx context.Context, tx pgx.Tx, bctx BlockContext, raw json.RawMessage) error {
	p, err := payload.Decode[payload.AddressAssociation](raw)
	if err != nil {
		return err
	}
	if p.Address == "" {
		return fmt.Errorf("address_association: empty address")
	}
	playerID := "1-" + strconv.FormatInt(p.PlayerIndex.Int64(), 10)

	return upsertAddress(ctx, tx, bctx, p.Address, playerID, p.RegistrationStatus, true)
}
