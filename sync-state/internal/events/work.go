package events

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
	"sync-state/internal/protocol"
	"sync-state/internal/readmodel"
	"sync-state/internal/rpc"
)

type workHandler string

func workHandlers() []Handler {
	return []Handler{
		workHandler("EventWork"), workHandler("EventHashSuccess"),
		workHandler("EventProduction"), workHandler("EventProductionDay"),
		workHandler("EventProductionOwner"), workHandler("EventProductionRepair"),
	}
}

func (h workHandler) CompositeKey() string { return "structs.structs." + string(h) }

// Receipts are retained in execution order by the dispatcher. Only complete
// clock and owner snapshots replace production state. In particular, neither
// a successful hash nor a step credit implies an ore or alpha payout.
func (h workHandler) Handle(ctx context.Context, tx pgx.Tx, b BlockContext, raw json.RawMessage) error {
	if !b.V024Active() {
		return nil
	}
	switch h {
	case "EventProductionDay":
		ev, err := payload.DecodeRequired[struct{ Clock payload.ProductionClock }](raw, "clock")
		if err != nil {
			return err
		}
		return applyProductionClock(ctx, tx, b, ev.Clock)
	case "EventProductionOwner":
		ev, err := payload.DecodeRequired[struct{ Snapshot payload.ProductionSnapshot }](raw, "snapshot")
		if err != nil {
			return err
		}
		if err := b.observeOwner(ev.Snapshot); err != nil {
			return err
		}
		return applyProductionOwner(ctx, tx, b, ev.Snapshot)
	case "EventWork":
		ev, err := payload.DecodeRequired[struct {
			Action string
			Job    payload.WorkView
		}](raw, "action", "job")
		if err != nil {
			return err
		}
		j := ev.Job
		if ev.Action == "" || j.ObjectID == "" || j.ProofVersion != 1 || j.Height != payload.Uint64(b.Height) || (j.Category != "build" && j.Category != "raid") {
			return fmt.Errorf("invalid timed work receipt for %s", j.ObjectID)
		}
		// Entity openings are authoritative. Reprice at read time, including
		// blocks with no work events and shield changes within one opening.
		kind, id := "struct", j.ObjectID
		if j.Category == "raid" {
			kind, id = "planet", j.PlanetID
		}
		if err := b.expectOpening(id, j, ev.Action); err != nil {
			return err
		}
		return b.markWork(ctx, tx, kind, id)
	case "EventProduction":
		ev, err := payload.DecodeRequired[struct{ Production json.RawMessage }](raw, "production")
		if err != nil {
			return err
		}
		result, err := payload.DecodeRequired[payload.ProductionResult](ev.Production, "action", "production", "window", "creditedStep", "payout")
		if err != nil {
			return err
		}
		if result.Window.ChainID != b.ChainID || result.Window.Height != payload.Uint64(b.Height) ||
			result.Action == "" || result.Production.PlayerID == "" || result.Production.Kind < 1 || result.Production.Kind > 2 ||
			(result.Action == "credited") != (result.CreditedStep > 0) || (result.Payout && result.CreditedStep == 0) {
			return fmt.Errorf("invalid production result")
		}
		return b.expectOwner(&result)
	case "EventProductionRepair":
		repair, err := payload.DecodeRequired[struct {
			PlayerID, StructID, Reason string
			Kind                       uint32
		}](raw, "playerId", "structId", "kind", "reason")
		if err != nil {
			return err
		}
		if repair.PlayerID == "" || repair.Kind < 1 || repair.Kind > 2 || repair.Reason == "" || repair.StructID == "" {
			return fmt.Errorf("invalid production repair")
		}
		b.expectRepair(repair.PlayerID, repair.Kind, repair.StructID)
		return nil
	case "EventHashSuccess":
		ev, err := payload.DecodeRequired[struct{ EventHashSuccessDetail json.RawMessage }](raw, "eventHashSuccessDetail")
		if err != nil {
			return err
		}
		proof, err := payload.DecodeRequired[struct {
			Category, ObjectID         string
			ProofVersion, RequiredBits uint32
			Difficulty, Work, Limit    payload.Uint64
		}](ev.EventHashSuccessDetail, "category", "objectId", "difficulty", "proofVersion", "requiredBits", "work", "limit")
		if err != nil {
			return err
		}
		if proof.Category == "" || proof.ObjectID == "" || proof.ProofVersion != 1 || proof.Work == 0 ||
			uint64(proof.Limit) != math.MaxUint64/uint64(proof.Work) || int(proof.RequiredBits) != bits.LeadingZeros64(uint64(proof.Limit)) {
			return fmt.Errorf("invalid proof metadata for %s", proof.ObjectID)
		}
		return nil
	}
	return fmt.Errorf("unknown work receipt %q", h)
}

// WorkQueue has the lifetime of a single SQL transaction. Work evidence
// is checked per block even when the projection will be rebuilt in full.
type WorkQueue struct {
	FullRefresh bool
	marked      map[string]struct{}
}

func (b BlockContext) fullWorkRefresh() bool {
	return b.Work != nil && b.Work.Queue != nil && b.Work.Queue.FullRefresh
}

func (b BlockContext) markWork(ctx context.Context, tx pgx.Tx, kind, id string) error {
	if id == "" {
		return fmt.Errorf("missing %s work target", kind)
	}
	if b.fullWorkRefresh() {
		return nil
	}
	var queue *WorkQueue
	if b.Work != nil {
		queue = b.Work.Queue
	}
	if queue != nil {
		if _, ok := queue.marked[id]; ok {
			return nil
		}
	}
	_, err := tx.Exec(ctx, `INSERT INTO structs.api_work_dirty(kind,id) VALUES ($1,$2) ON CONFLICT DO NOTHING`, kind, id)
	if err == nil && queue != nil {
		if queue.marked == nil {
			queue.marked = make(map[string]struct{})
		}
		queue.marked[id] = struct{}{} // IDs include the player, planet or struct prefix.
	}
	return err
}

// For a missing opening, probe the previous state in the entity upsert
// round trip. A missing receipt for an actual close must still fail coverage.
// Both statements are constants. $1 is the entity ID in each upsert.
func upsertWorkTarget(ctx context.Context, tx pgx.Tx, b BlockContext, statement string, id, first string, typeID int64, raw json.RawMessage, args ...any) error {
	if b.V024Active() && (len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))) {
		var open bool
		if err := tx.QueryRow(ctx, `WITH entity AS (`+statement+`)
			SELECT EXISTS(SELECT FROM structs.work_opening WHERE target_id=$1)`, args...).Scan(&open); err != nil {
			return err
		}
		if !open {
			return b.observeOpening(id, first, typeID, payload.WorkOpening{}, false)
		}
	} else if _, err := tx.Exec(ctx, statement, args...); err != nil {
		return err
	}
	return saveWorkOpening(ctx, tx, b, id, first, typeID, raw)
}

func saveWorkOpening(ctx context.Context, tx pgx.Tx, b BlockContext, id, first string, typeID int64, raw json.RawMessage) error {
	if !b.V024Active() {
		return nil
	}
	kind := "struct"
	if strings.HasPrefix(id, "2-") {
		kind = "planet"
	}
	var opening payload.WorkOpening
	var changed bool
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		tag, err := tx.Exec(ctx, `DELETE FROM structs.work_opening WHERE target_id=$1`, id)
		if err != nil {
			return err
		}
		changed = tag.RowsAffected() > 0
	} else {
		o, err := payload.DecodeRequired[payload.WorkOpening](raw, "header", "startHeight")
		if err != nil {
			return err
		}
		if len(o.Header) != 32 || o.StartHeight == 0 || o.StartHeight > payload.Uint64(b.Height) {
			return fmt.Errorf("invalid work opening on %s", id)
		}
		tag, err := tx.Exec(ctx, `INSERT INTO structs.work_opening AS o(target_id,start_height,header) VALUES ($1,$2,$3)
			ON CONFLICT (target_id) DO UPDATE SET start_height=EXCLUDED.start_height,header=EXCLUDED.header
			WHERE (o.start_height,o.header) IS DISTINCT FROM (EXCLUDED.start_height,EXCLUDED.header)`, id, int64(o.StartHeight), o.Header)
		if err != nil {
			return err
		}
		opening = o
		changed = tag.RowsAffected() > 0
	}
	if err := b.observeOpening(id, first, typeID, opening, changed); err != nil {
		return err
	}
	if !changed {
		return nil
	}
	return b.markWork(ctx, tx, kind, id)
}

func applyProductionClock(ctx context.Context, tx pgx.Tx, b BlockContext, c payload.ProductionClock) error {
	r := c.Rules
	if c.Version != 1 || c.ChainID != b.ChainID || r.WindowSeconds == 0 || b.BlockTime.Unix() < 0 ||
		uint64(c.Day) != uint64(b.BlockTime.Unix())/uint64(r.WindowSeconds) ||
		r.Work == 0 || r.Work > 1<<44 || r.MineSteps < 1 || r.MineSteps > 255 || r.RefineSteps < 1 || r.RefineSteps > 255 {
		return fmt.Errorf("invalid production clock at %d", b.Height)
	}
	if b.Height == protocol.V024TestnetHeight && b.PositionPhase() == rpc.PreBlock {
		if err := checkMigrationLoads(ctx, tx); err != nil {
			return err
		}
	}
	// Load is per owner, work is per rig. Expire only the bookings from
	// the previous window, even across a multi-day halt.
	rows, err := tx.Query(ctx, `WITH expiring AS (
		SELECT s.player_id,s.struct_id FROM structs.production_slot s JOIN structs.production_clock c ON s.job_day=c.day
		WHERE c.day<$1
	), dirty AS (
		INSERT INTO structs.api_work_dirty(kind,id) SELECT 'struct',struct_id FROM expiring WHERE NOT $2 ON CONFLICT DO NOTHING
	) SELECT DISTINCT player_id FROM expiring`, int64(c.Day), b.fullWorkRefresh())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		b.Dirty.StructsLoad(id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	limit := math.MaxUint64 / uint64(r.Work)
	tag, err := tx.Exec(ctx, `INSERT INTO structs.production_clock AS c(singleton,chain_id,height,day,version,window_seconds,mine_steps,refine_steps,work,required_bits,block_time,submicrosecond_nanos)
		VALUES(TRUE,$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) ON CONFLICT(singleton) DO UPDATE
		SET height=EXCLUDED.height,block_time=EXCLUDED.block_time,submicrosecond_nanos=EXCLUDED.submicrosecond_nanos,
		    day=EXCLUDED.day,version=EXCLUDED.version,window_seconds=EXCLUDED.window_seconds,
		    mine_steps=EXCLUDED.mine_steps,refine_steps=EXCLUDED.refine_steps,work=EXCLUDED.work,required_bits=EXCLUDED.required_bits
		WHERE c.chain_id=EXCLUDED.chain_id AND c.day<=EXCLUDED.day`, c.ChainID, b.Height, int64(c.Day), c.Version,
		int64(r.WindowSeconds), r.MineSteps, r.RefineSteps, int64(r.Work), bits.LeadingZeros64(limit),
		b.BlockTime.Truncate(time.Microsecond), int16(b.BlockTime.Nanosecond()%1000))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("production clock regression at %d", b.Height)
	}
	return nil
}

func applyProductionOwner(ctx context.Context, tx pgx.Tx, b BlockContext, s payload.ProductionSnapshot) error {
	o := s.Owner
	if o.PlayerID == "" || s.StructsLoad == nil || o.Mine == nil || o.Refine == nil {
		return fmt.Errorf("incomplete production snapshot")
	}
	// The snapshot contains the raw baseline, even when the prior grid
	// value is absent. Later EventGrid writes in this block take precedence.
	// Do not synthesize an additional stat observation for a snapshot.
	index, err := strconv.ParseUint(strings.TrimPrefix(o.PlayerID, "1-"), 10, 31)
	if err != nil || index == 0 || o.PlayerID != "1-"+strconv.FormatUint(index, 10) {
		return fmt.Errorf("invalid production player %q", o.PlayerID)
	}
	if _, err := tx.Exec(ctx, gridUpsertSQL, "4-"+o.PlayerID, "structsLoad", "player", int(index), o.PlayerID, s.StructsLoad.PgValue()); err != nil {
		return err
	}
	for i, p := range []*payload.ProductionSlot{o.Mine, o.Refine} {
		var day, draw, start, step, work, startSeconds, startNanos, version any
		var header, challenge []byte
		if j := p.Job; j != nil {
			if p.StructID == "" || p.PlanetID == "" || p.Attempt == 0 || j.Day > math.MaxInt64 || j.StartHeight == 0 ||
				j.StartHeight > payload.Uint64(b.Height) || j.StartSeconds > math.MaxInt64 || j.StartNanos >= 1e9 ||
				j.Step == 0 || j.Step > 255 || j.Work == 0 || j.Work > 1<<44 || len(j.Header) != 32 || len(j.Challenge) != 32 || j.Version != 1 {
				return fmt.Errorf("invalid production booking on %s", o.PlayerID)
			}
			day, draw, start, step, work = int64(j.Day), j.Draw.PgValue(), int64(j.StartHeight), j.Step, int64(j.Work)
			startSeconds, startNanos, version = int64(j.StartSeconds), j.StartNanos, j.Version
			header, challenge = j.Header, j.Challenge
		}
		// A release or rebind must also evict the previous rig. Capture both
		// ends in the upsert so an owner with years of hull history still
		// invalidates at most two targets per slot. A load-only change has
		// no effect on the cached work list.
		_, err := tx.Exec(ctx, `WITH changed AS (
			INSERT INTO structs.production_slot AS s
			(player_id,kind,struct_id,planet_id,attempt,solved_day,has_solved,progress,snapshot_load,source_height,
			 job_day,draw,start_height,step,work,start_seconds,start_nanos,version,header,challenge)
			VALUES ($1,$2,NULLIF($3,''),NULLIF($4,''),$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
			ON CONFLICT (player_id,kind) DO UPDATE SET
			 (struct_id,planet_id,attempt,solved_day,has_solved,progress,snapshot_load,source_height,
			  job_day,draw,start_height,step,work,start_seconds,start_nanos,version,header,challenge)=
			 (EXCLUDED.struct_id,EXCLUDED.planet_id,EXCLUDED.attempt,EXCLUDED.solved_day,EXCLUDED.has_solved,
			  EXCLUDED.progress,EXCLUDED.snapshot_load,EXCLUDED.source_height,EXCLUDED.job_day,EXCLUDED.draw,
			  EXCLUDED.start_height,EXCLUDED.step,EXCLUDED.work,EXCLUDED.start_seconds,EXCLUDED.start_nanos,
			  EXCLUDED.version,EXCLUDED.header,EXCLUDED.challenge)
			WHERE (s.struct_id,s.planet_id,s.attempt,s.solved_day,s.has_solved,
			   s.progress,s.snapshot_load,s.job_day,s.draw,s.start_height,
			   s.step,s.work,s.start_seconds,s.start_nanos,s.version,
			   s.header,s.challenge) IS DISTINCT FROM
			  (EXCLUDED.struct_id,EXCLUDED.planet_id,EXCLUDED.attempt,EXCLUDED.solved_day,EXCLUDED.has_solved,
			   EXCLUDED.progress,EXCLUDED.snapshot_load,EXCLUDED.job_day,EXCLUDED.draw,EXCLUDED.start_height,
			   EXCLUDED.step,EXCLUDED.work,EXCLUDED.start_seconds,EXCLUDED.start_nanos,EXCLUDED.version,
			   EXCLUDED.header,EXCLUDED.challenge)
			RETURNING ARRAY[CASE WHEN OLD.job_day IS NOT NULL THEN OLD.struct_id END,
			                CASE WHEN NEW.job_day IS NOT NULL THEN NEW.struct_id END] AS targets,
				(OLD.struct_id,OLD.planet_id,OLD.job_day,OLD.start_height,OLD.solved_day,OLD.has_solved)
				   IS DISTINCT FROM
				(NEW.struct_id,NEW.planet_id,NEW.job_day,NEW.start_height,NEW.solved_day,NEW.has_solved) AS refresh
		)
		INSERT INTO structs.api_work_dirty(kind,id)
		SELECT DISTINCT 'struct',id FROM changed CROSS JOIN LATERAL unnest(targets) AS t(id)
		WHERE NOT $21 AND refresh AND id IS NOT NULL ON CONFLICT DO NOTHING`, o.PlayerID, i+1, p.StructID, p.PlanetID,
			p.Attempt.PgValue(), p.SolvedDay.PgValue(), p.HasSolved, p.Progress, s.StructsLoad.PgValue(), b.Height,
			day, draw, start, step, work, startSeconds, startNanos, version, header, challenge, b.fullWorkRefresh())
		if err != nil {
			return err
		}
	}
	b.Dirty.StructsLoad(o.PlayerID)
	return nil
}

// FinalizeWork validates the clock against the indexed block, never wall time
// or the RPC tip. A missing upgrade or rollover event must not publish stale jobs.
func FinalizeWork(ctx context.Context, tx pgx.Tx, chainID string, height int64, blockTime time.Time, _ *readmodel.Dirty) error {
	if !protocol.V024Active(chainID, height) {
		return nil
	}
	// EventProductionDay already wrote the clock on activation and rollover.
	// Accept that exact stamp without rewriting it. A missing or mismatched
	// same-height clock never counts as a successful advance.
	var valid bool
	err := tx.QueryRow(ctx, `WITH advanced AS (
		UPDATE structs.production_clock SET height=$1,block_time=$4,submicrosecond_nanos=$5
		WHERE chain_id=$2 AND height<$1 AND day=$3::bigint/window_seconds RETURNING 1
	)
	SELECT EXISTS(SELECT FROM advanced) OR EXISTS(
		SELECT FROM structs.production_clock WHERE chain_id=$2 AND height=$1
		AND day=$3::bigint/window_seconds AND block_time=$4 AND submicrosecond_nanos=$5)`,
		height, chainID, blockTime.Unix(), blockTime.Truncate(time.Microsecond), int16(blockTime.Nanosecond()%1000)).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return fmt.Errorf("missing or stale production clock at %d", height)
	}
	return nil
}
