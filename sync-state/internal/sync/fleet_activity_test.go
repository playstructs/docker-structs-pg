package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/bank"
	"sync-state/internal/buffers"
	"sync-state/internal/events"
	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
	"sync-state/internal/rpc"
)

// Fleet cache keys are sorted independently of visitor order. Each movement
// must see the links after its own message, even when the queue changes again
// later in this transaction or block.
func TestV024FleetActivityMessageBoundary(t *testing.T) {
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
	const (
		planet = "2-991080"
		first  = "9-991083"
		second = "9-991081"
		third  = "9-991084"
	)
	event := func(msg int, kind, key string, fields map[string]string) rpc.Event {
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return rpc.Event{Type: "structs.structs.Event" + kind, Attributes: []rpc.Attribute{
			{Key: key, Value: string(data)}, {Key: "msg_index", Value: strconv.Itoa(msg)},
		}}
	}
	fleet := func(msg int, id, loc, forward, backward string) rpc.Event {
		status := "onStation"
		if loc == planet {
			status = "away"
		}
		return event(msg, "Fleet", "fleet", map[string]string{
			"id": id, "owner": "1-" + id[2:], "locationType": "planet", "locationId": loc, "status": status,
			"locationListForward": forward, "locationListBackward": backward,
		})
	}
	raid := func(msg int, id, status, ore string) rpc.Event {
		return event(msg, "Raid", "eventRaidDetail", map[string]string{
			"planetId": planet, "fleetId": id, "status": status, "seized_ore": ore,
		})
	}
	for _, height := range []int64{protocol.V024TestnetHeight - 1, protocol.V024TestnetHeight + 1} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			tx, err := conn.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err = tx.Exec(ctx, `INSERT INTO structs.fleet(id,owner,location_id,location_type,status,location_list_forward,location_list_backward)
			VALUES ('9-991083','1-991083','2-991080','planet','away','',''),
			       ('9-991081','1-991081','2-991081','planet','onStation','',''),
			       ('9-991084','1-991084','2-991084','planet','onStation','','')`); err != nil {
				t.Fatal(err)
			}
			b := &BlockBundle{ChainID: protocol.TestnetChainID, Height: height, BlockTime: time.Now().UTC(), TxResults: []rpc.TxResult{
				{Events: []rpc.Event{
					// Lower key arrives before the old tail is linked.
					fleet(0, second, planet, first, ""), fleet(0, first, planet, "", second),
					// Higher key arrives after the tail is linked.
					fleet(1, second, planet, first, third), fleet(1, third, planet, second, ""),
					raid(2, second, "initiated", "0"), raid(2, second, "shieldsVulnerable", "0"), raid(2, first, "raidSuccessful", "17"),
					fleet(2, second, planet, "", third), fleet(2, first, "2-991083", "", ""),
				}},
				{Events: []rpc.Event{
					// Lower key leaves before the successor becomes head.
					raid(0, third, "initiated", "0"), raid(0, third, "shieldsVulnerable", "0"), raid(0, second, "raidSuccessful", "8"),
					fleet(0, second, "2-991081", "", ""), fleet(0, third, planet, "", ""),
				}},
			}}
			matched, err := bank.MatchBlock(b.ChainID, height, nil, b.TxResults)
			if err != nil {
				t.Fatal(err)
			}
			s := &Syncer{router: events.NewRouter(false)}
			buf := buffers.New()
			var errs []events.HandlerError
			var count int
			if err := s.dispatchEvents(ctx, tx, b, matched, buf, readmodel.NewDirty(), &errs, &count, nil); err != nil {
				t.Fatal(err)
			}
			var snapshot bool
			if err := tx.QueryRow(ctx, `SELECT fleet_id=$2 AND status='shieldsVulnerable' AND seized_ore=0
				FROM structs.planet_raid WHERE planet_id=$1`, planet, third).Scan(&snapshot); err != nil || !snapshot {
				t.Fatalf("prior winner displaced promoted visitor: %v", err)
			}
			if _, err := buf.FlushBlock(ctx, tx); err != nil {
				t.Fatal(err)
			}
			var queues [][]string
			var winners []string
			rows, err := tx.Query(ctx, `SELECT detail->'fleet_list',detail->>'fleet_id',detail->>'seized_ore'
				FROM structs.planet_activity WHERE planet_id=$1 AND block_height=$2
				AND (category IN ('fleet_arrive','fleet_depart') OR detail->>'status'='raidSuccessful') ORDER BY seq`, planet, height)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var ids []string
				var id string
				var ore *string
				if err := rows.Scan(&ids, &id, &ore); err != nil {
					t.Fatal(err)
				}
				if ore != nil {
					winners = append(winners, id+"="+*ore)
				} else {
					queues = append(queues, ids)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			want := [][]string{{first, second}, {first, second, third}, {second, third}, {third}}
			if !slices.EqualFunc(queues, want, slices.Equal[[]string]) || !slices.Equal(winners, []string{first + "=17", second + "=8"}) {
				t.Fatalf("queues=%v winners=%v", queues, winners)
			}
		})
	}
}
