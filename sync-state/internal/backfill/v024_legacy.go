package backfill

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"sync-state/internal/lcd"
	"sync-state/internal/payload"
	"sync-state/internal/protocol"
)

// V024Legacy repairs state that earlier writers omitted. Both snapshots
// describe the end of H. Fetch outside PostgreSQL and publish after the
// block's events, in the transaction which advances the cursor.
type V024Legacy struct {
	queues, defenses [][]any
}

func PrepareV024Legacy(ctx context.Context, in PlanetAttributeInputs) (*V024Legacy, error) {
	if in.ChainID != protocol.TestnetChainID {
		return nil, fmt.Errorf("no v0.24 legacy snapshot for %s", in.ChainID)
	}
	var queues, defenses bool
	// Verify and repair live assignments even if the local table is empty.
	if err := in.Pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT FROM structs.planet
			WHERE location_list_count IS NULL OR location_list_extra IS NULL),
		       EXISTS(SELECT FROM structs.struct)`).Scan(&queues, &defenses); err != nil {
		return nil, err
	}
	if !queues && !defenses {
		return nil, nil
	}
	gateway, limit, err := legacyGateway(ctx, in)
	if err != nil {
		return nil, err
	}
	s := new(V024Legacy)
	if queues {
		s.queues, err = planetQueues(ctx, gateway, protocol.V024TestnetHeight, limit)
		if err != nil {
			return nil, err
		}
	}
	if defenses {
		s.defenses, err = defenseRows(ctx, gateway, limit)
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

// StructAttributeAll pages the ordered attribute store. Seek directly to
// protectedStructIndex (5) on struct objects (5-*). The keeper's native
// defense invariant pairs each nonzero value with exactly one assignment,
// even if the protected hull no longer exists. The status projection leaves
// this prefix untouched.
func defenseRows(ctx context.Context, gateway lcd.Client, limit int) ([][]any, error) {
	const prefix = "5-5-"
	key := prefix
	rows := make([][]any, 0)
	for page := 0; page < 10000; page++ {
		query := url.Values{
			"pagination.key":   {base64.StdEncoding.EncodeToString([]byte(key))},
			"pagination.limit": {strconv.Itoa(limit)},
		}
		var response struct {
			Records []struct {
				ID    string          `json:"attributeId"`
				Value *payload.Uint64 `json:"value"`
			} `json:"structAttributeRecords"`
			Pagination *struct {
				Next []byte `json:"next_key"`
			} `json:"pagination"`
		}
		if err := gateway.Get(ctx, "/structs/struct_attribute?"+query.Encode(), protocol.V024TestnetHeight, &response); err != nil {
			return nil, err
		}
		if response.Pagination == nil || response.Records == nil || len(response.Records) > limit {
			return nil, fmt.Errorf("incomplete defense attribute page")
		}
		last := ""
		for i, rec := range response.Records {
			// Cosmos next_key is the first omitted record, inclusive.
			if rec.ID < key || rec.ID <= last || (page > 0 && i == 0 && rec.ID != key) {
				return nil, fmt.Errorf("invalid defense page order at %q", rec.ID)
			}
			last = rec.ID
			if !strings.HasPrefix(rec.ID, prefix) {
				continue
			}
			defender := strings.TrimPrefix(rec.ID, "5-")
			if !validObjectID(defender, "5") || rec.Value == nil {
				return nil, fmt.Errorf("invalid defense attribute %q", rec.ID)
			}
			if *rec.Value != 0 {
				rows = append(rows, []any{defender, "5-" + rec.Value.String(), uint64(*rec.Value)})
			}
		}
		next := string(response.Pagination.Next)
		if (page > 0 && last == "") || (next != "" && (next <= key || next <= last || last == "")) {
			return nil, fmt.Errorf("invalid defense pagination key at %q", key)
		}
		if !strings.HasPrefix(next, prefix) {
			return rows, nil
		}
		key = next
	}
	return nil, fmt.Errorf("defense snapshot exceeds 10000 pages")
}

func (s *V024Legacy) Apply(ctx context.Context, tx pgx.Tx) error {
	if s.queues != nil {
		if _, err := applyPlanetQueues(ctx, tx, s.queues); err != nil {
			return fmt.Errorf("planet queues: %w", err)
		}
	}
	if s.defenses == nil {
		return nil
	}
	if _, err := tx.Exec(ctx, `CREATE TEMP TABLE chain_defense(
		defender varchar PRIMARY KEY, target varchar NOT NULL, target_index numeric NOT NULL
	) ON COMMIT DROP`); err != nil {
		return err
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"chain_defense"}, []string{"defender", "target", "target_index"}, pgx.CopyFromRows(s.defenses)); err != nil {
		return err
	}
	// Never silently remove existing assignments on a truncated snapshot.
	// A missing target is valid. A missing defender is not.
	var bad string
	if err := tx.QueryRow(ctx, `SELECT coalesce((
		SELECT c.defender FROM chain_defense c
		WHERE NOT EXISTS (SELECT FROM structs.struct d WHERE d.id=c.defender)
		UNION ALL
		SELECT a.defending_struct_id FROM structs.struct_defender a
		WHERE NOT EXISTS (SELECT FROM chain_defense c WHERE c.defender=a.defending_struct_id)
		LIMIT 1), '')`).Scan(&bad); err != nil {
		return err
	}
	if bad != "" {
		return fmt.Errorf("incomplete native defense coverage for %s", bad)
	}
	// The keeper can retain a pair after the target dies or is swept.
	// Never reintroduce such a link or its protectedStructIndex at H.
	// Stage only actual differences. Avoid touching updated_at on every
	// registration or replaying historical activity into today's timeline.
	_, err := tx.Exec(ctx, `
		DELETE FROM chain_defense c
		WHERE NOT EXISTS (SELECT FROM structs.struct t WHERE t.id=c.target AND NOT t.is_destroyed)
		   OR NOT EXISTS (SELECT FROM structs.struct d WHERE d.id=c.defender AND NOT d.is_destroyed);

		INSERT INTO structs.struct_defender (defending_struct_id, protected_struct_id, is_planetary)
		SELECT c.defender,c.target,coalesce(t.location_type='planet',false)
		FROM chain_defense c LEFT JOIN structs.struct t ON t.id=c.target
		LEFT JOIN structs.struct_defender a ON a.defending_struct_id=c.defender
		WHERE a.protected_struct_id IS DISTINCT FROM c.target
		   OR a.is_planetary IS DISTINCT FROM coalesce(t.location_type='planet',false)
		ON CONFLICT (defending_struct_id) DO UPDATE SET protected_struct_id=excluded.protected_struct_id,
			is_planetary=excluded.is_planetary,updated_at=now();

		INSERT INTO structs.struct_attribute (id,object_id,object_type,sub_index,attribute_type,val)
		SELECT '5-'||c.defender,c.defender,'struct',0,'protectedStructIndex',c.target_index
		FROM chain_defense c LEFT JOIN structs.struct_attribute a ON a.id='5-'||c.defender
		WHERE a.val IS DISTINCT FROM c.target_index OR a.object_id IS DISTINCT FROM c.defender
		   OR a.attribute_type IS DISTINCT FROM 'protectedStructIndex' OR a.object_type IS DISTINCT FROM 'struct'
		ON CONFLICT (id) DO UPDATE SET val=excluded.val,object_id=excluded.object_id,
			object_type=excluded.object_type,attribute_type=excluded.attribute_type,sub_index=0,updated_at=now()`)
	return err
}
