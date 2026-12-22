package backfill

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"sync-state/internal/lcd"
)

func TestV024PlanetQueues(t *testing.T) {
	ctx := context.Background()
	const body = `{"Planet":[{"id":"2-882401","locationListStart":"9-77","locationListLast":"9-78","locationListCount":"2","locationListExtra":"18446744073709551615"},{"id":"2-882402","locationListStart":"","locationListLast":"9-79","locationListCount":"0","locationListExtra":"0"},
 {"id":"2-882403","locationListStart":"","locationListLast":"","locationListCount":"0","locationListExtra":"0"},
 {"id":"2-882404","locationListStart":"","locationListLast":"","locationListCount":"0","locationListExtra":"0"}],"pagination":{}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/structs/planet" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("X-Cosmos-Block-Height", "4795999")
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	gateway := lcd.Client{BaseURL: server.URL, HTTP: server.Client()}
	if _, err := planetQueues(ctx, gateway, 4796000, 10); err == nil {
		t.Fatal("accepted response from a different block")
	}
	rows, err := planetQueues(ctx, gateway, 4795999, 10)
	if err != nil || len(rows) != 4 || rows[1][2] != "9-79" || rows[1][3] != uint64(0) {
		t.Fatalf("expected both queues including preserved v0.23 tail: %v %v", rows, err)
	}
	t.Run("fill missing only", func(t *testing.T) {
		url := os.Getenv("INTEGRATION_DATABASE_URL")
		if url == "" {
			t.Skip("INTEGRATION_DATABASE_URL not set")
		}
		conn, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `INSERT INTO structs.planet(id,location_list_start,location_list_count,location_list_extra)
        VALUES('2-882401','9-77',null,null),('2-882402',null,null,null),
               ('2-882403','',null,null),('2-882404',null,0,1)`); err != nil {
			t.Fatal(err)
		}
		sp, err := tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := applyPlanetQueues(ctx, sp, rows[1:]); err == nil {
			t.Fatal("accepted incomplete snapshot")
		}
		if err := sp.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		// Mismatched nonempty heads still abort the entire reconciliation.
		sp, err = tx.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = sp.Exec(ctx, `UPDATE structs.planet SET location_list_start='9-99' WHERE id='2-882403'`); err != nil {
			t.Fatal(err)
		}
		if _, err = applyPlanetQueues(ctx, sp, rows); err == nil {
			t.Fatal("replaced a conflicting queue head")
		}
		if err = sp.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if n, err := applyPlanetQueues(ctx, tx, rows); err != nil || n != 3 {
			t.Fatalf("updated %d: %v", n, err)
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT
    (SELECT location_list_count=0 AND location_list_extra=0 AND location_list_end='9-79' FROM structs.planet WHERE id='2-882402')
    AND (SELECT location_list_count=0 AND location_list_extra=0 AND location_list_end='' FROM structs.planet WHERE id='2-882403')
    AND (SELECT location_list_count=0 AND location_list_extra=1 FROM structs.planet WHERE id='2-882404')
    AND location_list_end='9-78' AND location_list_count=2 AND location_list_extra=18446744073709551615 FROM structs.planet WHERE id='2-882401'`).Scan(&ok); err != nil || !ok {
			t.Errorf("queue mismatch: %v", err)
		}
	})
}
