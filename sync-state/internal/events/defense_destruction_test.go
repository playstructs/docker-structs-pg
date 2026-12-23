package events

import (
	"context"
	"encoding/json"
	"maps"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestV024DestructionClearsDefenseLinks(t *testing.T) {
	conn := connect(t)
	for _, first := range []string{"status", "receipt", "clear"} {
		t.Run(first+"_first", func(t *testing.T) {
			inTx(t, conn, func(tx pgx.Tx) {
				testV024DefenseDestruction(t, tx, first)
			})
		})
	}
}

func testV024DefenseDestruction(t *testing.T, tx pgx.Tx, first string) {
	const (
		wreck = testDestroyProtected
		other = testDefenseProtected
		left  = testDestroyDefenderA
		right = testDestroyDefenderB
	)
	ctx, b := context.Background(), depotContext()
	seedPlanetForActivity(t, tx, testDestroyPlanet, "structs1owner")
	seedPlanetForActivity(t, tx, testDefensePlanet, "structs1owner")
	seedStructAt(t, tx, wreck, testDestroyProtectedIndex, testDestroyPlanet)
	seedStructAt(t, tx, other, testDefenseProtectedIndex, testDefensePlanet)

	type obj = map[string]any
	apply := func(h Handler, event obj) {
		t.Helper()
		b.EventIndex++
		if err := h.Handle(ctx, tx, b, mustJSON(t, event)); err != nil {
			t.Fatalf("%s %v: %v", h.CompositeKey(), event, err)
		}
	}
	assign := func(defender, target string) {
		t.Helper()
		apply(structAttributeHandler{}, obj{"attributeId": "5-" + defender, "value": target[2:]})
		apply(structDefenderHandler{}, obj{"defendingStructId": defender, "protectedStructId": target})
	}
	clearLink := func(defender, target string) {
		t.Helper()
		apply(structDefenderClearHandler{}, obj{"defendingStructId": defender, "protectedStructId": target})
	}
	checkLink := func(defender, want string) {
		t.Helper()
		var row, attr string
		err := tx.QueryRow(ctx, `SELECT
			COALESCE((SELECT protected_struct_id FROM structs.struct_defender WHERE defending_struct_id=$1), ''),
			COALESCE((SELECT '5-' || trunc(val)::text FROM structs.struct_attribute WHERE id='5-' || $1), '')`,
			defender).Scan(&row, &attr)
		if err != nil || row != want || attr != want {
			t.Fatalf("defender %s: link=%q attribute=%q want both %q: %v", defender, row, attr, want, err)
		}
	}

	// The casualty protects another hull and has two defenders of its own.
	assign(left, wreck)
	assign(right, wreck)
	assign(wreck, other)
	assign(testSurvivingDefender, other)
	checkLink(left, wreck)
	checkLink(right, wreck)
	checkLink(wreck, other)
	start := len(b.Buf.PlanetActivity)
	type activity struct{ category, planet, defender, target string }
	want := map[activity]int{
		{"struct_defense_remove", testDestroyPlanet, left, wreck}:  1,
		{"struct_defense_remove", testDestroyPlanet, right, wreck}: 1,
		{"struct_defense_remove", testDefensePlanet, wreck, other}: 1,
	}
	checkActivity := func() {
		t.Helper()
		got := make(map[activity]int)
		for _, row := range b.Buf.PlanetActivity[start:] {
			if row.Category != "struct_defense_remove" && row.Category != "struct_defense_add" {
				continue
			}
			var detail map[string]string
			if err := json.Unmarshal(row.Detail, &detail); err != nil {
				t.Fatal(err)
			}
			got[activity{row.Category, row.PlanetID, detail["defender_struct_id"], detail["protected_struct_id"]}]++
		}
		if !maps.Equal(got, want) {
			t.Fatalf("buffered defense activity = %v, want %v", got, want)
		}
	}

	clearWreck := func() {
		clearLink(wreck, other)
		apply(structAttributeHandler{}, obj{"attributeId": "5-" + wreck, "value": "0"})
	}
	status := func() {
		apply(structAttributeHandler{}, obj{"attributeId": "1-" + wreck, "value": "35"})
	}
	receipt := func() {
		apply(depotHandler("StructDestroyed"), obj{
			"structId": wreck, "ownerId": "structs1owner", "typeId": 1, "cause": "combat",
			"locationType": "planet", "locationId": testDestroyPlanet, "operatingAmbit": "land", "slot": 1,
		})
	}
	// Each signal must suffice on its own. The second must be a no-op for defense.
	signals := []func(){status, receipt}
	switch first {
	case "receipt":
		signals = []func(){receipt, status}
	case "clear":
		// The keeper can clear the wreck's outgoing defense before its status.
		clearWreck()
	}
	for _, destroy := range signals {
		destroy()
		checkLink(left, "")
		checkLink(right, "")
		checkLink(wreck, "")
		checkLink(testSurvivingDefender, other)
		checkActivity()
	}

	clearWreck()
	checkLink(wreck, "")
	clearLink(left, wreck)
	assign(left, other)
	clearLink(left, wreck) // A delayed clear for the wreck cannot break the new assignment.
	apply(structAttributeHandler{}, obj{"attributeId": "5-" + left, "value": "0"})
	checkLink(left, other)
	want[activity{"struct_defense_add", testDefensePlanet, left, other}] = 1
	checkActivity()
	flushBuf(t, ctx, tx, b)
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM structs.planet_activity
		WHERE planet_id IN ($1,$2) AND category='struct_defense_remove'`,
		testDestroyPlanet, testDefensePlanet).Scan(&n); err != nil || n != 3 {
		t.Fatalf("persisted defense removals = %d, want 3: %v", n, err)
	}
}
