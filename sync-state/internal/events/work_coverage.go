package events

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/payload"
	"sync-state/internal/protocol"
	"sync-state/internal/rpc"
)

// A keeper context emits operation results before committing its dirty caches.
// Several operations in one message can produce just one final snapshot.
// A snapshot in another message (or another phase) cannot fill a gap.
type workChange struct {
	phase   rpc.ExecutionPhase
	tx, msg int
	id      string
}

func (b BlockContext) workChange(id string) workChange {
	return workChange{b.PositionPhase(), b.TxIndex, b.MsgIndex, id}
}

// A player key requires a final snapshot after all operations on both slots.
// A struct/planet key requires a matching authenticated opening, or a close.
type workEvidence struct {
	start     payload.Uint64
	challenge []byte
	visitor   string
	slots     [2]*payload.ProductionResult
	repairs   [2]string
	payouts   [2]bool
}

// WorkCoverage lives only for the current block, including during bulk replay.
type WorkCoverage struct {
	Queue    *WorkQueue
	pending  map[workChange]workEvidence
	targets  map[string]struct{}
	credited map[string][2]bool
}

func NewWorkCoverage() *WorkCoverage {
	return &WorkCoverage{
		pending: make(map[workChange]workEvidence),
		targets: make(map[string]struct{}),
	}
}

// A mirror repair keeps the same booking unless an operation follows. An
// invalid challenge must be released, which emits its own operation receipt.
func (b BlockContext) expectRepair(id string, kind uint32, structID string) {
	if b.Work == nil {
		return
	}
	key := b.workChange(id)
	e := b.Work.pending[key]
	e.repairs[kind-1] = structID
	b.Work.pending[key] = e
}

// The keeper emits one unit of ore or refined Alpha before the final
// credited step. Keep the receipt pending in the same message as its owner.
// Release and repair actions cannot discharge it.
func (b BlockContext) observePayout(id string, kind uint32, amount string) error {
	if b.Work == nil || b.TxIndex < 0 || b.MsgIndex < 0 {
		return fmt.Errorf("production payout requires a complete transaction message")
	}
	if kind < 1 || kind > 2 || !strings.HasPrefix(id, "1-") || !ownerIDPattern.MatchString(id) || amount != "1" {
		return fmt.Errorf("invalid production payout for %s kind %d", id, kind)
	}
	key := b.workChange(id)
	e := b.Work.pending[key]
	i := kind - 1
	if e.payouts[i] || b.Work.credited[id][i] {
		return fmt.Errorf("duplicate or late production payout for %s kind %d", id, kind)
	}
	e.payouts[i] = true
	b.Work.pending[key] = e
	return nil
}

// Compare the last operation on each kind independently, even when both
// share a commit or a repair was followed by expiry or cancellation.
func (b BlockContext) expectOwner(result *payload.ProductionResult) error {
	if b.Work == nil {
		if result.Payout {
			return fmt.Errorf("production payout requires complete block replay")
		}
		return nil
	}
	key := b.workChange(result.Production.PlayerID)
	e := b.Work.pending[key]
	i := result.Production.Kind - 1
	if result.Payout != e.payouts[i] {
		return fmt.Errorf("production payout mismatch for %s kind %d at tx=%d msg=%d", key.id, i+1, key.tx, key.msg)
	}
	if result.Action == "credited" {
		// A player can solve each kind once per day. Preserve that evidence
		// for the block even after the owner snapshot clears this message.
		done := b.Work.credited[key.id]
		if done[i] || result.CreditedStep > result.Production.Required || result.Payout != (result.CreditedStep == result.Production.Required) {
			return fmt.Errorf("duplicate or inconsistent production credit for %s kind %d", key.id, i+1)
		}
		if b.Work.credited == nil {
			b.Work.credited = make(map[string][2]bool)
		}
		done[i] = true
		b.Work.credited[key.id] = done
	}
	e.payouts[i] = false
	e.slots[i] = result
	e.repairs[i] = ""
	b.Work.pending[key] = e
	return nil
}

func (b BlockContext) observeOwner(s payload.ProductionSnapshot) error {
	if b.Work == nil {
		return nil
	}
	key := b.workChange(s.Owner.PlayerID)
	expected, ok := b.Work.pending[key]
	if !ok {
		return fmt.Errorf("missing production action or repair for owner snapshot %s", key.id)
	}
	for i, slot := range []*payload.ProductionSlot{s.Owner.Mine, s.Owner.Refine} {
		if expected.payouts[i] {
			return fmt.Errorf("missing production credit for payout to %s kind %d", key.id, i+1)
		}
		if rig := expected.repairs[i]; rig != "" && (slot == nil || slot.StructID != rig || slot.Job == nil) {
			return fmt.Errorf("production snapshot for %s kind %d lost repaired booking on %s", key.id, i+1, rig)
		}
		r := expected.slots[i]
		if r != nil && !matchesProduction(r, slot) {
			return fmt.Errorf("production snapshot for %s kind %d disagrees with %s result", key.id, i+1, r.Action)
		}
	}
	delete(b.Work.pending, key)
	return nil
}

func matchesProduction(r *payload.ProductionResult, s *payload.ProductionSlot) bool {
	v, day := r.Production, r.Window.Day
	if s == nil || s.Attempt != v.Attempt || s.SolvedDay != v.SolvedDay || s.HasSolved != v.HasSolved ||
		s.SolvedDay > day || v.SolvedToday != (s.HasSolved && s.SolvedDay == day) {
		return false
	}
	// A stale streak remains in storage until the next activation. Receipts
	// project only the current and preceding day's progress.
	progress := uint32(0)
	if s.HasSolved && day-s.SolvedDay <= 1 {
		progress = s.Progress
	}
	if progress != v.Progress || v.Online != (r.Action == "activated") || !reflect.DeepEqual(v.Job, s.Job) {
		return false
	}
	if r.Action == "destroyed" {
		// The receipt identifies the casualty, while the slot is unbound.
		return s.StructID == "" && s.PlanetID == "" && s.Job == nil && s.Progress == 0
	}
	if s.StructID == "" || s.StructID != v.StructID || s.PlanetID == "" || s.PlanetID != v.PlanetID {
		return false
	}
	switch r.Action {
	case "activated":
		return s.Job != nil && s.Job.Day == day && s.Job.StartHeight == r.Window.Height && !v.SolvedToday && s.Job.Step == progress+1
	case "credited":
		return s.Job == nil && v.SolvedToday && r.CreditedStep > 0 && r.CreditedStep <= v.Required &&
			s.Progress == r.CreditedStep%v.Required && r.Payout == (r.CreditedStep == v.Required)
	case "cancelled", "expired":
		return s.Job == nil
	}
	return false
}

func (b BlockContext) expectOpening(id string, job payload.WorkView, action string) error {
	if b.Work == nil {
		return nil
	}
	b.Work.targets[id] = struct{}{}
	// A shield change reprices the existing raid without writing a planet.
	if action == "shield_changed" && job.Category == "raid" {
		return nil
	}
	if job.StartHeight > payload.Uint64(b.Height) || (job.StartHeight == 0) != (job.Status == "closed") {
		return fmt.Errorf("invalid %s opening on %s", action, id)
	}
	// A raid may close and promote its successor before the planet commits.
	e := workEvidence{start: job.StartHeight, challenge: job.Challenge}
	if job.Category == "raid" && job.StartHeight != 0 {
		e.visitor = job.ObjectID
	}
	// An invalid range (e.g. reduced raid shield) has no priced challenge.
	if job.StartHeight > 0 && job.Status != "invalid" && len(job.Challenge) != sha256.Size {
		return fmt.Errorf("missing opening challenge on %s", id)
	}
	b.Work.pending[b.workChange(id)] = e
	return nil
}

// The keeper binds the challenge to the build owner or the raid queue head.
// Validate in memory while the entity is available, before later operations
// on that target replace or close it. No per-receipt database lookup.
func openingChallenge(chain, first, id string, typeID int64, o payload.WorkOpening) []byte {
	domain := "structs/build/v1"
	if typeID == 0 {
		domain = "structs/raid/v1"
	}
	data := []byte(domain)
	for _, s := range []string{chain, first, id} {
		if s == "" || len(s) > math.MaxUint16 {
			return nil
		}
		data = append(binary.BigEndian.AppendUint16(data, uint16(len(s))), s...)
	}
	if typeID != 0 {
		data = binary.BigEndian.AppendUint64(data, uint64(typeID))
	}
	data = binary.BigEndian.AppendUint64(data, uint64(o.StartHeight))
	sum := sha256.Sum256(append(data, o.Header...))
	return sum[:]
}

func (b BlockContext) observeOpening(id, first string, typeID int64, o payload.WorkOpening, changed bool) error {
	if b.Work == nil {
		return nil
	}
	key := b.workChange(id)
	expected, announced := b.Work.pending[key]
	if !announced {
		if changed {
			return fmt.Errorf("missing EventWork for changed opening on %s", id)
		}
		return nil
	}
	if o.StartHeight != expected.start {
		return fmt.Errorf("opening on %s starts at %d, expected %d", id, o.StartHeight, expected.start)
	}
	if expected.visitor != "" && first != expected.visitor ||
		len(expected.challenge) > 0 && !bytes.Equal(expected.challenge, openingChallenge(b.ChainID, first, id, typeID, o)) {
		return fmt.Errorf("opening challenge mismatch on %s", id)
	}
	delete(b.Work.pending, key)
	return nil
}

// Capture the inputs before the failed block rolls back. A replacement opening
// can exist only inside this transaction when the original build was missed.
type workOpeningMismatch struct {
	height                  int64
	id                      string
	build                   bool
	expected, actual, start string
	status, destroyed, head string
}

func (m *workOpeningMismatch) Error() string {
	var detail string
	if m.build {
		detail = fmt.Sprintf("build status[1-%s]=%s is_destroyed=%s blockStartBuild[2-%s]=%s",
			m.id, m.status, m.destroyed, m.id, m.start)
	} else {
		detail = fmt.Sprintf("raid planet_status=%s queue_head=%s blockStartRaid[10-%s]=%s",
			m.status, m.head, m.id, m.start)
	}
	return fmt.Sprintf("missing or inconsistent work opening on %s at height %d (%s expected_start=%s opening_start=%s). "+
		"Check sync_state.block_log for gaps with sync-state verify -write-report=false and compare archived events.",
		m.id, m.height, detail, m.expected, m.actual)
}

// At activation the keeper replaces every pending build and live raid opening.
// Cross-check independent status/start attributes even when both the receipt and
// entity snapshot are missing. On later blocks restrict this check to the
// relevant targets. Neither a projection refresh nor an LCD read can reproduce
// a missing event in the history archive.
func (w *WorkCoverage) Check(ctx context.Context, tx pgx.Tx, height int64) error {
	for key := range w.pending {
		return fmt.Errorf("missing work snapshot for %s at height %d phase=%d tx=%d msg=%d",
			key.id, height, key.phase, key.tx, key.msg)
	}
	// Keep the incremental query indexable even after PostgreSQL promotes
	// the prepared statement to a generic plan.
	const builds = `
		WITH expected AS (
			SELECT u.id, CASE WHEN u.is_destroyed IS NOT TRUE
				AND mod(div(a.val,2),2)=0 AND mod(div(a.val,32),2)=0
				THEN COALESCE(b.val,0) END AS start_height,
				true AS build, b.val AS raw_start, a.val AS build_status, u.is_destroyed,
				NULL::varchar AS planet_status, NULL::varchar AS queue_head
			FROM structs.struct u
			LEFT JOIN structs.struct_attribute a ON a.id='1-'||u.id
			LEFT JOIN structs.struct_attribute b ON b.id='2-'||u.id
		`
	const raids = `
			UNION ALL
			SELECT p.id, CASE WHEN p.status='active' AND COALESCE(p.location_list_start,'')<>''
				THEN NULLIF(b.val,0) END,
				false, b.val, NULL, NULL, p.status, p.location_list_start
			FROM structs.planet p
			LEFT JOIN structs.planet_attribute b ON b.id='10-'||p.id
		`
	// Render the original numeric values as text only for a mismatch. A
	// missing start and an explicit zero have different diagnostic meanings.
	const compare = `
		)
		SELECT e.id, e.build, COALESCE(e.start_height::text,'none'), COALESCE(o.start_height::text,'missing'),
			COALESCE(e.raw_start::text,'missing'), COALESCE(e.build_status::text,e.planet_status,'missing'),
			COALESCE(e.is_destroyed::text,'unknown'), COALESCE(NULLIF(e.queue_head,''),'none')
		FROM expected e
		LEFT JOIN structs.work_opening o ON o.target_id=e.id
		WHERE e.start_height IS DISTINCT FROM o.start_height LIMIT 1`
	const all = builds + raids + compare
	const touched = builds + " WHERE u.id=ANY($1::varchar[])" + raids + " WHERE p.id=ANY($1::varchar[])" + compare

	var row pgx.Row
	switch {
	case height == protocol.V024TestnetHeight:
		row = tx.QueryRow(ctx, all)
	case len(w.targets) == 0:
		return nil
	default:
		row = tx.QueryRow(ctx, touched, slices.Collect(maps.Keys(w.targets)))
	}
	m := workOpeningMismatch{height: height}
	err := row.Scan(&m.id, &m.build, &m.expected, &m.actual, &m.start, &m.status, &m.destroyed, &m.head)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check work openings at %d: %w", height, err)
	}
	return &m
}
