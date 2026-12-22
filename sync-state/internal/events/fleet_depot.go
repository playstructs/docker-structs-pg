package events

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
)

// The depot snapshot is a complete event. Action events each have a
// single nested detail attribute, dispatched by its full composite key.
type depotHandler string

func fleetDepotHandlers() []Handler {
	return []Handler{
		depotHandler("FleetDepot"), depotHandler("FleetDepotListing"),
		depotHandler("FleetDepotConnection"), depotHandler("FleetDepotTreasury"),
		depotHandler("FleetDepotShipIn"), depotHandler("FleetDepotShipOut"),
		depotHandler("FleetDepotImport"), depotHandler("FleetDepotSabotage"),
		depotHandler("StructDestroyed"),
	}
}

func (h depotHandler) CompositeKey() string {
	name := "structs.structs.Event" + string(h)
	if h == "FleetDepot" {
		return name
	}
	return name + ".event" + string(h) + "Detail"
}

type depotEvent struct {
	Depot          json.RawMessage `json:"depot"`
	DepotID        string          `json:"depotId"`
	GuildID        string          `json:"guildId"`
	Denom          string          `json:"denom"`
	Listing        json.RawMessage `json:"listing"`
	Reason         string          `json:"reason"`
	OldStation     string          `json:"oldSubstationId"`
	NewStation     string          `json:"newSubstationId"`
	SupplyBefore   payload.Uint64  `json:"supplyBefore"`
	SupplyAfter    payload.Uint64  `json:"supplyAfter"`
	Direction      string          `json:"direction"`
	Amount         string          `json:"amount"`
	PayerAddress   string          `json:"payerAddress"`
	PayeeAddress   string          `json:"payeeAddress"`
	PlayerID       string          `json:"playerId"`
	Caller         string          `json:"callerAddress"`
	TypeID         payload.Uint64  `json:"typeId"`
	Quantity       payload.Uint64  `json:"quantity"`
	StructID       string          `json:"structId"`
	FleetID        string          `json:"fleetId"`
	PlanetID       string          `json:"planetId"`
	Slot           payload.Uint64  `json:"slot"`
	InitialStatus  payload.Uint64  `json:"initialStatus"`
	StatusBefore   payload.Uint64  `json:"statusBefore"`
	TerminalStatus payload.Uint64  `json:"terminalStatus"`
	Supply         payload.Uint64  `json:"supply"`
	ShortageBefore payload.Uint64  `json:"shortageBefore"`
	ShortageAfter  payload.Uint64  `json:"shortageAfter"`
	Source         json.RawMessage `json:"source"`
	Receiver       json.RawMessage `json:"receiver"`
	Stock          json.RawMessage `json:"stock"`
	Payment        json.RawMessage `json:"payment"`
}

type depotSnapshot struct {
	ID       string            `json:"id"`
	Station  string            `json:"substationId"`
	Listings []json.RawMessage `json:"listings"`
}

type depotListing struct {
	TypeID  payload.Uint64 `json:"typeId"`
	Bid     payload.Uint64 `json:"bid"`
	Ask     payload.Uint64 `json:"ask"`
	Maximum payload.Uint64 `json:"maximum"`
	Stock   payload.Uint64 `json:"stock"`
}

type depotStock struct {
	ID         string         `json:"depotId"`
	GuildID    string         `json:"guildId"`
	Denom      string         `json:"denom"`
	Before     payload.Uint64 `json:"stockBefore"`
	After      payload.Uint64 `json:"stockAfter"`
	DrawBefore payload.Uint64 `json:"drawBefore"`
	DrawAfter  payload.Uint64 `json:"drawAfter"`
}

type depotPayment struct {
	Payer        string         `json:"payerId"`
	Payee        string         `json:"payeeId"`
	PayerAddress string         `json:"payerAddress"`
	PayeeAddress string         `json:"payeeAddress"`
	Denom        string         `json:"denom"`
	UnitPrice    payload.Uint64 `json:"unitPrice"`
	Total        payload.Uint64 `json:"total"`
}

func validDepot(id, guild string) bool {
	return depotIDPattern.MatchString(id) && guild == "0-"+id[3:]
}

func (h depotHandler) Handle(ctx context.Context, tx pgx.Tx, b BlockContext, raw json.RawMessage) error {
	if !b.V024Active() {
		return fmt.Errorf("%s outside v0.24", h)
	}
	if h == "StructDestroyed" {
		return handleDestroyed(ctx, tx, b, raw)
	}
	if h == "FleetDepot" {
		return handleDepotSnapshot(ctx, tx, b, raw)
	}

	fields := []string{"playerId", "callerAddress"}
	switch h {
	case "FleetDepotListing":
		fields = append(fields, "depotId", "guildId", "denom", "listing")
	case "FleetDepotConnection":
		fields = append(fields, "depotId", "guildId", "oldSubstationId", "newSubstationId", "reason", "supplyBefore", "supplyAfter")
	case "FleetDepotTreasury":
		fields = append(fields, "depotId", "guildId", "direction", "payerAddress", "payeeAddress", "amount")
	case "FleetDepotShipIn", "FleetDepotShipOut":
		fields = append(fields, "depotId", "guildId", "structId", "typeId", "fleetId", "planetId", "operatingAmbit", "slot", "quantity", "stock", "payment")
		if h == "FleetDepotShipIn" {
			fields = append(fields, "initialStatus")
		} else {
			fields = append(fields, "statusBefore", "terminalStatus")
		}
	case "FleetDepotImport":
		fields = append(fields, "typeId", "quantity", "source", "receiver", "payment")
	case "FleetDepotSabotage":
		fields = append(fields, "typeId", "quantity", "stock", "supply", "shortageBefore", "shortageAfter")
	default:
		return fmt.Errorf("unknown depot event %s", h)
	}
	p, err := payload.DecodeRequired[depotEvent](raw, fields...)
	if err != nil {
		return err
	}
	if h != "FleetDepotConnection" || p.Reason != "stationClosed" {
		if !strings.HasPrefix(p.PlayerID, "1-") || !ownerIDPattern.MatchString(p.PlayerID) || p.Caller == "" {
			return fmt.Errorf("%s: invalid player or caller", h)
		}
	}
	if h != "FleetDepotImport" && h != "FleetDepotSabotage" && !validDepot(p.DepotID, p.GuildID) {
		return fmt.Errorf("%s: invalid depot or parent", h)
	}
	switch h {
	case "FleetDepotListing":
		if p.Denom != "uguild."+p.GuildID {
			return fmt.Errorf("depot listing: wrong denomination")
		}
		fresh, err := recordDepot(ctx, tx, b, "listing", p.DepotID, "", "", raw)
		if err != nil || !fresh {
			return err
		}
		return applyListing(ctx, tx, p.DepotID, p.Listing)
	case "FleetDepotConnection":
		if p.Reason == "" || p.OldStation == p.NewStation {
			return fmt.Errorf("depot connection: invalid transition")
		}
		fresh, err := recordDepot(ctx, tx, b, "connection", p.DepotID, "", "", raw)
		if err != nil || !fresh {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE structs.fleet_depot SET substation_id=$3
          WHERE id=$1 AND substation_id IS NOT DISTINCT FROM $2`, p.DepotID, nullIfEmpty(p.OldStation), nullIfEmpty(p.NewStation))
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("depot %s: unexpected previous station", p.DepotID)
		}
		// Station metrics depend on player membership and EventGrid.
		// The link itself is read directly from fleet_depot.
		return nil
	case "FleetDepotTreasury":
		if p.Amount == "" || p.PayerAddress == "" || p.PayeeAddress == "" || (p.Direction != "fund" && p.Direction != "withdraw") {
			return fmt.Errorf("invalid depot treasury receipt")
		}
		// The bank handler alone posts money, including multi-denom withdrawals.
		_, err := recordDepot(ctx, tx, b, "treasury", p.DepotID, "", "", raw)
		return err
	default:
		return handleDepotStock(ctx, tx, b, h, p, raw)
	}
}

func handleDepotSnapshot(ctx context.Context, tx pgx.Tx, b BlockContext, raw json.RawMessage) error {
	p, err := payload.DecodeRequired[depotEvent](raw, "depot", "guildId", "denom")
	if err != nil {
		return err
	}
	d, err := payload.DecodeRequired[depotSnapshot](p.Depot, "id", "listings", "substationId")
	if err != nil {
		return err
	}
	if !validDepot(d.ID, p.GuildID) || p.Denom != "uguild."+p.GuildID || len(d.Listings) != 12 {
		return fmt.Errorf("invalid depot snapshot %q", d.ID)
	}
	for i, raw := range d.Listings {
		l, err := decodeListing(raw)
		if err != nil {
			return err
		}
		if int(l.TypeID) != i+2 {
			return fmt.Errorf("depot %s: expected listing %d, got %s", d.ID, i+2, l.TypeID)
		}
	}
	fresh, err := recordDepot(ctx, tx, b, "snapshot", d.ID, "", "", raw)
	if err != nil || !fresh {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO structs.fleet_depot(id,guild_id,denom,substation_id)
        VALUES($1,$2,$3,$4) ON CONFLICT(id) DO UPDATE SET substation_id=excluded.substation_id`, d.ID, p.GuildID, p.Denom, nullIfEmpty(d.Station))
	if err != nil {
		return err
	}
	// A provisioning snapshot carries all twelve listings. Pass the validated
	// decimal strings directly to NUMERIC without narrowing through floats.
	tag, err := tx.Exec(ctx, `INSERT INTO structs.fleet_depot_listing (depot_id,type_id,bid,ask,maximum,stock)
        SELECT $1,"typeId",bid,ask,maximum,stock
        FROM jsonb_to_recordset($2::jsonb->'listings')
            AS l("typeId" smallint,bid numeric,ask numeric,maximum numeric,stock numeric)
        ON CONFLICT(depot_id,type_id) DO UPDATE
        SET bid=excluded.bid,ask=excluded.ask,maximum=excluded.maximum,stock=excluded.stock`, d.ID, p.Depot)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 12 {
		return fmt.Errorf("depot %s: incomplete listing snapshot", d.ID)
	}
	return nil
}

func decodeListing(raw json.RawMessage) (depotListing, error) {
	return payload.DecodeRequired[depotListing](raw, "typeId", "bid", "ask", "maximum", "stock")
}

// Updating prices and intake limits never changes stock, even when the
// new maximum is below current stock.
func applyListing(ctx context.Context, tx pgx.Tx, id string, raw json.RawMessage) error {
	l, err := decodeListing(raw)
	if err != nil {
		return err
	}
	if l.TypeID < 2 || l.TypeID > 13 {
		return fmt.Errorf("depot %s: invalid listing type %s", id, l.TypeID)
	}
	const changeSQL = `UPDATE structs.fleet_depot_listing SET bid=$3,ask=$4,maximum=$5
        WHERE depot_id=$1 AND type_id=$2 AND stock=$6`
	tag, err := tx.Exec(ctx, changeSQL, id, int16(l.TypeID), l.Bid.PgValue(), l.Ask.PgValue(), l.Maximum.PgValue(), l.Stock.PgValue())
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("depot %s: missing or inconsistent listing %s", id, l.TypeID)
	}
	return nil
}

func stockChange(raw json.RawMessage, qty payload.Uint64, increase bool) (depotStock, error) {
	s, err := payload.DecodeRequired[depotStock](raw, "depotId", "guildId", "denom", "stockBefore", "stockAfter", "drawBefore", "drawAfter")
	if err != nil {
		return s, err
	}
	low, high, lowDraw, highDraw := s.After, s.Before, s.DrawAfter, s.DrawBefore
	if increase {
		low, high, lowDraw, highDraw = s.Before, s.After, s.DrawBefore, s.DrawAfter
	}
	if !validDepot(s.ID, s.GuildID) || s.Denom != "uguild."+s.GuildID || high <= low || high-low != qty || highDraw <= lowDraw {
		return s, fmt.Errorf("invalid stock transition for depot %s", s.ID)
	}
	return s, nil
}

func handleDepotStock(ctx context.Context, tx pgx.Tx, b BlockContext, h depotHandler, p depotEvent, raw json.RawMessage) error {
	if p.TypeID < 2 || p.TypeID > 13 || p.Quantity == 0 {
		return fmt.Errorf("%s: invalid type or quantity", h)
	}
	sourceRaw := p.Stock
	if h == "FleetDepotImport" {
		sourceRaw = p.Source
	}
	s, err := stockChange(sourceRaw, p.Quantity, h == "FleetDepotShipOut")
	if err != nil {
		return err
	}
	var receiver depotStock
	var action, payer, payee string
	var status payload.Uint64
	switch h {
	case "FleetDepotImport":
		receiver, err = stockChange(p.Receiver, p.Quantity, true)
		if err != nil {
			return err
		}
		if receiver.ID == s.ID {
			return fmt.Errorf("depot import: same endpoints")
		}
		action, payer, payee = "import", receiver.ID, s.ID
	case "FleetDepotSabotage":
		action = "sabotage"
		if s.DrawBefore <= p.Supply || s.DrawBefore-p.Supply != p.ShortageBefore ||
			max(p.Supply, s.DrawAfter)-p.Supply != p.ShortageAfter {
			return fmt.Errorf("invalid sabotage shortage")
		}
	case "FleetDepotShipIn", "FleetDepotShipOut":
		if p.DepotID != s.ID || p.Quantity != 1 || !hullIDPattern.MatchString(p.StructID) || p.FleetID == "" || p.PlanetID == "" {
			return fmt.Errorf("%s: inconsistent retail receipt", h)
		}
		if h == "FleetDepotShipIn" {
			action, payer, payee, status = "shipIn", p.PlayerID, s.ID, p.InitialStatus
			if status != 135 {
				return fmt.Errorf("invalid arrival mask %s", status)
			}
		} else {
			action, payer, payee, status = "shipOut", s.ID, p.PlayerID, p.TerminalStatus
			if status != 256|(p.StatusBefore&128) {
				return fmt.Errorf("invalid retirement mask %s", status)
			}
		}
	}
	var price any
	if action != "sabotage" {
		pay, err := payload.DecodeRequired[depotPayment](p.Payment, "payerId", "payeeId", "payerAddress", "payeeAddress", "denom", "unitPrice", "total")
		if err != nil {
			return err
		}
		if pay.Payer != payer || pay.Payee != payee || pay.Denom != s.Denom || pay.PayerAddress == "" || pay.PayeeAddress == "" ||
			pay.UnitPrice == 0 || pay.UnitPrice > math.MaxUint64/p.Quantity || pay.Total != p.Quantity*pay.UnitPrice {
			return fmt.Errorf("%s: invalid payment", h)
		}
		price = pay.UnitPrice.PgValue()
	}
	fresh, err := recordDepot(ctx, tx, b, action, s.ID, receiver.ID, p.StructID, raw)
	if err != nil || !fresh {
		return err
	}
	if err = applyStock(ctx, tx, s, p.TypeID, price); err != nil {
		return err
	}
	if action == "import" {
		return applyStock(ctx, tx, receiver, p.TypeID, nil)
	}
	if action == "sabotage" {
		return nil
	}
	return applyShipment(ctx, tx, b, p, action, status, raw)
}

func applyStock(ctx context.Context, tx pgx.Tx, s depotStock, kind payload.Uint64, price any) error {
	tag, err := tx.Exec(ctx, `UPDATE structs.fleet_depot_listing SET stock=$4
      WHERE depot_id=$1 AND type_id=$2 AND stock=$3 AND ($4<stock OR $4<=maximum)
        AND ($5::numeric IS NULL OR $5=CASE WHEN $4>stock THEN bid ELSE ask END)`,
		s.ID, int16(kind), s.Before.PgValue(), s.After.PgValue(), price)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("depot %s listing %s: stock or price mismatch", s.ID, kind)
	}
	return nil
}
