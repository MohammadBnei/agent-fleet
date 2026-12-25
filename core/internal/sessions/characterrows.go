package sessions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// CharacterRow is a characters row (docs/adr/0091 step 6b-2): a character that is a name on a role and a repo, not a
// definition file. Persona is protojson of CharacterPersona, "{}" when none.
type CharacterRow struct {
	Name, Role, Repo, Prompt string
	Model                    string // "" is the role's default
	Persona                  []byte
	CreatedBy                string
	CreatedAt                time.Time
}

// ErrCharacterExists: CreateCharacterRow on a taken name.
var ErrCharacterExists = errors.New("a character by that name exists")

const characterCols = `name, role, repo, prompt, model, persona, created_by, created_at`

func scanCharacterRow(r pgx.Row) (c CharacterRow, err error) {
	err = r.Scan(&c.Name, &c.Role, &c.Repo, &c.Prompt, &c.Model, &c.Persona, &c.CreatedBy, &c.CreatedAt)
	return
}

// CreateCharacterRow inserts c; ErrCharacterExists when the name is taken.
func (s *Store) CreateCharacterRow(ctx context.Context, c CharacterRow) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO characters (name, role, repo, prompt, model, persona, created_by) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		c.Name, c.Role, c.Repo, c.Prompt, c.Model, c.Persona, c.CreatedBy)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return ErrCharacterExists
	}
	if err != nil {
		return fmt.Errorf("create character: %w", err)
	}
	return nil
}

// DeleteCharacterRow removes the row; ErrNotFound when there is none. The caller has stopped and archived its session.
func (s *Store) DeleteCharacterRow(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM characters WHERE name = $1`, name)
	if err != nil {
		return fmt.Errorf("delete character: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateCharacterRow replaces the row's role, repo, prompt, model and persona; ErrNotFound when there is no such row.
func (s *Store) UpdateCharacterRow(ctx context.Context, c CharacterRow) error {
	tag, err := s.pool.Exec(ctx, `UPDATE characters SET role = $2, repo = $3, prompt = $4, model = $5, persona = $6 WHERE name = $1`,
		c.Name, c.Role, c.Repo, c.Prompt, c.Model, c.Persona)
	if err != nil {
		return fmt.Errorf("update character: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CharacterRowByName is the named row, ErrNotFound when none.
func (s *Store) CharacterRowByName(ctx context.Context, name string) (CharacterRow, error) {
	c, err := scanCharacterRow(s.pool.QueryRow(ctx, `SELECT `+characterCols+` FROM characters WHERE name = $1`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	if err != nil {
		return c, fmt.Errorf("character row: %w", err)
	}
	return c, nil
}

// CharacterRows is every row, by name.
func (s *Store) CharacterRows(ctx context.Context) ([]CharacterRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+characterCols+` FROM characters ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("character rows: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CharacterRow, error) { return scanCharacterRow(r) })
}
