// Package switches stores the owner's fleet switches (docs/adr/0091 §2, migration 000049): one row per name, the
// default when there is none.
package switches

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// InfraWrite: ON (the default) lets a write-trust session push and merge on infra-bootstrap; OFF makes that repo
// PR-only, every pod on it getting the read vault.
const InfraWrite = "infra_write"

// Store is fleet_switches.
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Get is def when the switch has no row.
func (s *Store) Get(ctx context.Context, name string, def bool) (bool, error) {
	var on bool
	err := s.pool.QueryRow(ctx, `SELECT on_ FROM fleet_switches WHERE name = $1`, name).Scan(&on)
	if errors.Is(err, pgx.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return false, fmt.Errorf("get switch %s: %w", name, err)
	}
	return on, nil
}

// Set stores the switch and says whether it changed (def is its value before the first row).
func (s *Store) Set(ctx context.Context, name string, on, def bool, by string) (changed bool, err error) {
	var old bool
	err = s.pool.QueryRow(ctx, `
		WITH prev AS (SELECT on_ FROM fleet_switches WHERE name = $1),
		up AS (
		  INSERT INTO fleet_switches (name, on_, set_by) VALUES ($1, $2, $3)
		  ON CONFLICT (name) DO UPDATE SET on_ = $2, set_by = $3, set_at = now())
		SELECT COALESCE((SELECT on_ FROM prev), $4)`, name, on, by, def).Scan(&old)
	if err != nil {
		return false, fmt.Errorf("set switch %s: %w", name, err)
	}
	return old != on, nil
}
