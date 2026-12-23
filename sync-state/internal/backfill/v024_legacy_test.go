package backfill

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/lcd"
)

func TestV024DefenseRows(t *testing.T) {
	key := func(id string) string { return base64.StdEncoding.EncodeToString([]byte(id)) }
	for _, tc := range []struct {
		name, next, second, height string
		ok                         bool
	}{
		{"native prefix", "5-5-882412", "5-5-882412", "4796000", true},
		{"repeated key", "5-5-882411", "5-5-882411", "4796000", false},
		{"missing next record", "5-5-882412", "5-5-882413", "4796000", false},
		{"malformed id", "5-5-bad", "5-5-bad", "4796000", false},
		{"wrong height", "5-5-882412", "5-5-882412", "4795999", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/structs/struct_attribute" || r.Header.Get("x-cosmos-block-height") != "4796000" {
					t.Error("unbounded query")
				}
				w.Header().Set("X-Cosmos-Block-Height", tc.height)
				switch r.URL.Query().Get("pagination.key") {
				case key("5-5-"):
					fmt.Fprintf(w, `{"structAttributeRecords":[{"attributeId":"5-5-882410","value":"0"},{"attributeId":"5-5-882411","value":"882419"}],"pagination":{"next_key":%q}}`, key(tc.next))
				case key(tc.next):
					fmt.Fprintf(w, `{"structAttributeRecords":[{"attributeId":%q,"value":"18446744073709551615"}],"pagination":{"next_key":%q}}`, tc.second, key("6-1-11-2"))
				default:
					t.Error("unexpected page outside protectedStructIndex")
				}
			}))
			defer server.Close()
			rows, err := defenseRows(context.Background(), lcd.Client{BaseURL: server.URL, HTTP: server.Client()}, 2)
			if (err == nil) != tc.ok {
				t.Fatalf("unexpected defense snapshot result: %v", err)
			}
			if tc.ok && (len(rows) != 2 || rows[0][0] != "5-882411" || rows[0][1] != "5-882419" || rows[1][2] != ^uint64(0)) {
				t.Fatalf("unexpected assignments: %v", rows)
			}
		})
	}
}

func TestV024LegacyRestore(t *testing.T) {
	dsn := os.Getenv("INTEGRATION_DATABASE_URL")
	if dsn == "" {
		t.Skip("INTEGRATION_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		INSERT INTO structs.planet(id) VALUES ('2-882411');
		INSERT INTO structs.struct(id,location_type,is_destroyed)
			VALUES ('5-882411','planet',false),('5-882412','planet',false),('5-882413','planet',false),
				('5-882414','planet',false),('5-882415','planet',true);
		INSERT INTO structs.struct_defender(defending_struct_id, protected_struct_id)
			VALUES ('5-882412','5-882413'), ('5-882411','5-882419'),
			       ('5-882414','5-882415'), ('5-882415','5-882413');
		INSERT INTO structs.struct_attribute(id,object_id,attribute_type,val) VALUES
			('5-5-882411','5-882411','protectedStructIndex',882419),
			('5-5-882414','5-882414','protectedStructIndex',882415),
			('5-5-882415','5-882415','protectedStructIndex',882413)`); err != nil {
		t.Fatal(err)
	}
	// Startup must clean up both directions without deleting the live pair.
	for pass := 1; pass <= 2; pass++ {
		var links, attrs int64
		if err := tx.QueryRow(ctx, sweepStaleDefendersSQL).Scan(&links, &attrs); err != nil {
			t.Fatal(err)
		}
		if pass == 1 && (links < 3 || attrs < 3) || pass == 2 && (links != 0 || attrs != 0) {
			t.Fatalf("sweep %d removed %d links and %d attributes", pass, links, attrs)
		}
	}
	// Native registrations can point to a swept hull or a wreck at H.
	// Neither should restore a playable assignment or its attribute.
	s := &V024Legacy{
		queues: [][]any{{"2-882411", nil, nil, uint64(0), uint64(1)}},
		defenses: [][]any{
			{"5-882411", "5-882419", uint64(882419)},
			{"5-882414", "5-882415", uint64(882415)},
			{"5-882415", "5-882413", uint64(882413)},
		},
	}
	save, err := tx.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, save); err == nil {
		t.Fatal("accepted incomplete assignment snapshot")
	}
	if err := save.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var missing bool
	if err := tx.QueryRow(ctx, `SELECT location_list_count IS NULL FROM structs.planet WHERE id='2-882411'`).Scan(&missing); err != nil || !missing {
		t.Fatalf("queue updated after rollback: %v", err)
	}
	s.defenses = append(s.defenses, []any{"5-882412", "5-882413", uint64(882413)})
	if err := s.Apply(ctx, tx); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT
		(SELECT location_list_count=0 AND location_list_extra=1 FROM structs.planet WHERE id='2-882411')
		AND NOT EXISTS (SELECT FROM structs.struct_defender WHERE defending_struct_id IN ('5-882411','5-882414','5-882415'))
		AND NOT EXISTS (SELECT FROM structs.struct_attribute WHERE id IN ('5-5-882411','5-5-882414','5-5-882415'))
		AND (SELECT is_planetary FROM structs.struct_defender WHERE defending_struct_id='5-882412')
		AND (SELECT val=882413 AND attribute_type='protectedStructIndex' AND object_id='5-882412'
			FROM structs.struct_attribute WHERE id='5-5-882412')`).Scan(&ok); err != nil || !ok {
		t.Fatalf("incorrect restoration: %v", err)
	}
}
