package events

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestV024ProviderShortfall(t *testing.T) {
	ctx, b := context.Background(), workBlock()
	h := NewRouter(true).Lookup((providerShortfallHandler{}).CompositeKey())
	receipt := `{"providerId":"10-17","agreementId":"11-21","denom":"ualpha","requested":"22","paid":"0","shortfall":"22"}`
	for _, raw := range []string{
		receipt,
		`{"providerId":"10-17","agreementId":"","denom":"uguild.0-81","requested":"18446744073709551617","paid":"1","shortfall":"18446744073709551616"}`,
	} {
		if err := h.Handle(ctx, nil, b, json.RawMessage(raw)); err != nil {
			t.Fatalf("valid shortfall rejected: %v", err)
		}
	}
	if len(b.Buf.Ledger) != 0 || len(b.Dirty.ProviderIDs()) != 0 {
		t.Fatal("report of an outstanding liability fabricated a transfer or changed the provider")
	}
	for _, pair := range [][2]string{
		{`"11-21"`, `"1-21"`}, {`"10-17"`, `"11-17"`}, {`"ualpha"`, `""`},
		{`"paid":"0"`, `"paid":"1"`}, {`"shortfall":"22"`, `"shortfall":"0"`},
		{`"22"`, `"-22"`}, {`"22"`, `"2.2"`}, {`"22"`, `"` + strings.Repeat("9", 78) + `"`},
		{`"agreementId":"11-21",`, ""}, {`"paid":"0",`, ""},
	} {
		raw := strings.ReplaceAll(receipt, pair[0], pair[1])
		if err := h.Handle(ctx, nil, b, json.RawMessage(raw)); err == nil {
			t.Errorf("accepted invalid shortfall %s", raw)
		}
	}
	// The event already exists under v0.23. Newly required fields are
	// enforced only where the durable v0.24 archive is active.
	b.Height--
	if err := h.Handle(ctx, nil, b, json.RawMessage(`{}`)); err != nil {
		t.Fatal("legacy shortfall rejected")
	}
}
