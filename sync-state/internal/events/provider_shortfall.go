package events

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

var (
	shortfallProviderID  = regexp.MustCompile(`^10-[1-9][0-9]*$`)
	shortfallAgreementID = regexp.MustCompile(`^11-[1-9][0-9]*$`)
	shortfallDenom       = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9/:._-]{2,127}$`)
)

type providerShortfallHandler struct{}

func (providerShortfallHandler) CompositeKey() string {
	return "structs.structs.EventProviderRevenueShortfall.eventProviderRevenueShortfallDetail"
}

// archiveV024 already persists each position. A retry may report the same
// liability again, even when no bank transfer or provider snapshot follows.
// Validate the receipt here without writing another liability or cash leg.
func (providerShortfallHandler) Handle(_ context.Context, _ pgx.Tx, b BlockContext, raw json.RawMessage) error {
	if !b.V024Active() {
		return nil
	}
	p, err := payload.DecodeRequired[payload.ProviderRevenueShortfall](raw,
		"providerId", "agreementId", "denom", "requested", "paid", "shortfall")
	if err != nil {
		return err
	}
	if !shortfallProviderID.MatchString(p.ProviderID) || (p.AgreementID != "" && !shortfallAgreementID.MatchString(p.AgreementID)) ||
		!shortfallDenom.MatchString(p.Denom) {
		return fmt.Errorf("provider shortfall: invalid provider, agreement or denomination")
	}
	var requested, paid, shortfall big.Int
	if !wholeAmount.MatchString(p.Requested) || !wholeAmount.MatchString(p.Paid) || !wholeAmount.MatchString(p.Shortfall) {
		return fmt.Errorf("provider shortfall: invalid integer amount")
	}
	requested.SetString(p.Requested, 10)
	paid.SetString(p.Paid, 10)
	shortfall.SetString(p.Shortfall, 10)
	if requested.BitLen() > 256 || shortfall.Sign() <= 0 || requested.Sub(&requested, &paid).Cmp(&shortfall) != 0 {
		return fmt.Errorf("provider shortfall: inconsistent amounts for %s", p.ProviderID)
	}
	return nil
}
