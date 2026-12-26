package doctor

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestProbeBlockLog(t *testing.T) {
	url := os.Getenv("INTEGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("INTEGRATION_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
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
	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want Severity, detail string) {
		t.Helper()
		got := probeBlockLog(ctx, tx, "doctor-history")
		if got.Severity != want || !strings.Contains(got.Detail, detail) {
			t.Fatalf("wanted severity %v containing %q, got %+v", want, detail, got)
		}
	}
	check(OK, "no blocks")
	exec(`INSERT INTO sync_state.sync_cursor(chain_id,last_height) VALUES ('doctor-history',3015091)`)
	check(WARN, "empty at cursor height 3015091")
	// The neighbouring heights are sufficient to prove this gap. Another
	// chain's rows cannot fill it. Do not infer missing pre-checkpoint blocks.
	exec(`INSERT INTO sync_state.block_log(chain_id,height,block_hash,block_time,num_txs,num_events)
		SELECT CASE WHEN h IN (3014986,3015091) THEN 'doctor-history' ELSE 'other-history' END,
		       h, 'hash', now(), 0, 0 FROM generate_series(3014986,3015091) h`)
	check(WARN, "104 missing block_log rows in [3014986..3015091], first gap [3014987..3015090]")
	exec(`INSERT INTO sync_state.block_log(chain_id,height,block_hash,block_time,num_txs,num_events)
		SELECT 'doctor-history',h,'hash',now(),0,0 FROM generate_series(3014987,3015090) h`)
	check(OK, "[3014986..3015091]")
	exec(`UPDATE sync_state.sync_cursor SET last_height=3015093 WHERE chain_id='doctor-history'`)
	check(WARN, "first gap [3015092..3015093]")
	exec(`DELETE FROM sync_state.block_log WHERE chain_id='doctor-history' AND height IN (3015000,3015010)`)
	check(WARN, "4 missing block_log rows in [3014986..3015093], first gap [3015000..3015000]")
}
