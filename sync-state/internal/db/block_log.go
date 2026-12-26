package db

import (
	"context"
	"fmt"
	"time"
)

// A checkpoint can start after genesis. Only assert continuity from the
// first retained block through the cursor, within a single chain.
type BlockLogCoverage struct {
	First, Last, Rows, Cursor int64
	Missing, GapStart, GapEnd int64
}

// ReadBlockLogCoverage uses one snapshot even while verify races a commit.
// The primary key makes the count exact. Walk the ordered heights to locate
// the first gap only when the count proves there is an interior hole.
func ReadBlockLogCoverage(ctx context.Context, q Querier, chainID string) (BlockLogCoverage, error) {
	var c BlockLogCoverage
	var gap []int64
	err := q.QueryRow(ctx, `
		SELECT coalesce(lo,0), coalesce(hi,0), n,
		       coalesce((SELECT last_height FROM sync_state.sync_cursor WHERE chain_id=$1),0),
		       CASE WHEN n < hi-lo+1 THEN (
		         SELECT ARRAY[h+1, successor-1] FROM (
		           SELECT height AS h, lead(height) OVER (ORDER BY height) AS successor
		             FROM sync_state.block_log WHERE chain_id=$1
		         ) ordered WHERE successor-h > 1 ORDER BY h LIMIT 1
		       ) END
		  FROM (SELECT min(height) AS lo, max(height) AS hi, count(*) AS n
		          FROM sync_state.block_log WHERE chain_id=$1) bounds`,
		chainID).Scan(&c.First, &c.Last, &c.Rows, &c.Cursor, &gap)
	if err != nil {
		return c, fmt.Errorf("check block_log coverage: %w", err)
	}
	if c.Rows > 0 {
		c.Missing = max(c.Last, c.Cursor) - c.First + 1 - c.Rows
		if len(gap) == 2 {
			c.GapStart, c.GapEnd = gap[0], gap[1]
		} else if c.Cursor > c.Last {
			c.GapStart, c.GapEnd = c.Last+1, c.Cursor
		}
	}
	return c, nil
}

func (c BlockLogCoverage) Problem() string {
	switch {
	case c.Missing > 0:
		return fmt.Sprintf("%d missing block_log rows in [%d..%d], first gap [%d..%d]",
			c.Missing, c.First, max(c.Last, c.Cursor), c.GapStart, c.GapEnd)
	case c.Cursor > 0 && c.Rows == 0:
		return fmt.Sprintf("block_log empty at cursor height %d", c.Cursor)
	case c.Last > c.Cursor:
		return fmt.Sprintf("block_log reaches %d beyond cursor height %d", c.Last, c.Cursor)
	}
	return ""
}

// BlockLogEntry is one row of sync_state.block_log.
type BlockLogEntry struct {
	ChainID          string
	Height           int64
	BlockHash        string
	BlockTime        time.Time
	NumTxs           int
	NumEvents        int
	NumHandlerErrors int
}

// WriteBlockLog inserts (or updates, if re-ingesting) one row.
func WriteBlockLog(ctx context.Context, q Querier, e BlockLogEntry) error {
	_, err := q.Exec(ctx, `
		INSERT INTO sync_state.block_log
			(chain_id, height, block_hash, block_time, num_txs, num_events, num_handler_errors, ingested_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
		ON CONFLICT (chain_id, height) DO UPDATE
		   SET block_hash         = EXCLUDED.block_hash,
		       block_time         = EXCLUDED.block_time,
		       num_txs            = EXCLUDED.num_txs,
		       num_events         = EXCLUDED.num_events,
		       num_handler_errors = EXCLUDED.num_handler_errors,
		       ingested_at        = NOW()
	`, e.ChainID, e.Height, e.BlockHash, e.BlockTime, e.NumTxs, e.NumEvents, e.NumHandlerErrors)
	return err
}

// LookupBlockHash returns the block_hash for a previously-ingested height, or
// "" if not present. Used for reorg detection on startup.
func LookupBlockHash(ctx context.Context, q Querier, chainID string, height int64) (string, error) {
	var hash string
	err := q.QueryRow(ctx,
		`SELECT block_hash FROM sync_state.block_log WHERE chain_id = $1 AND height = $2`,
		chainID, height,
	).Scan(&hash)
	if err != nil {
		return "", err
	}
	return hash, nil
}
