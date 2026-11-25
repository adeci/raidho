package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// modelFacts is the JSON in models.facts.
type modelFacts struct {
	Hidden    bool            `json:"hidden,omitempty"`
	Reasoning *bool           `json:"reasoning,omitempty"`
	Images    *bool           `json:"images,omitempty"`
	Rates     *upstream.Rates `json:"rates,omitempty"`
	Tiers     []upstream.Tier `json:"tiers,omitempty"`
}

func (s *Store) Models(ctx context.Context) (map[string][]upstream.Model, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT upstream, id, display_name, context_window, max_output_tokens, released, facts
		FROM models ORDER BY upstream, id`)
	if err != nil {
		return nil, fmt.Errorf("list models: %w", err)
	}
	defer rows.Close()
	out := map[string][]upstream.Model{}
	for rows.Next() {
		var name, facts string
		var released int64
		var m upstream.Model
		if err := rows.Scan(&name, &m.ID, &m.DisplayName, &m.ContextWindow, &m.MaxOutputTokens, &released, &facts); err != nil {
			return nil, fmt.Errorf("list models: %w", err)
		}
		m.Released = fromMS(released)
		if facts != "" {
			var f modelFacts
			if err := json.Unmarshal([]byte(facts), &f); err != nil {
				return nil, fmt.Errorf("list models: facts of %s %s: %w", name, m.ID, err)
			}
			m.Hidden, m.Reasoning, m.Images, m.Rates, m.Tiers = f.Hidden, f.Reasoning, f.Images, f.Rates, f.Tiers
		}
		out[name] = append(out[name], m)
	}
	return out, rows.Err()
}

func (s *Store) ReplaceModels(ctx context.Context, name string, models []upstream.Model) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("replace models of %q: %w", name, err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM models WHERE upstream = ?`, name); err != nil {
		return fmt.Errorf("replace models of %q: %w", name, err)
	}
	for _, m := range models {
		facts, err := json.Marshal(modelFacts{Hidden: m.Hidden, Reasoning: m.Reasoning, Images: m.Images, Rates: m.Rates, Tiers: m.Tiers})
		if err != nil {
			return fmt.Errorf("replace models of %q: %w", name, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT OR REPLACE INTO models (upstream, id, display_name, context_window, max_output_tokens, released, facts)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			name, m.ID, m.DisplayName, m.ContextWindow, m.MaxOutputTokens, ms(m.Released), string(facts)); err != nil {
			return fmt.Errorf("replace models of %q: %w", name, err)
		}
	}
	return tx.Commit()
}

// PriceTable holds JSON that the prices package owns.
type PriceTable struct {
	ETag      string
	FetchedAt time.Time
	Wanted    []byte
	Prices    []byte
}

func (s *Store) PriceTable(ctx context.Context) (t PriceTable, ok bool, err error) {
	var fetched int64
	err = s.db.QueryRowContext(ctx,
		`SELECT etag, fetched_at, wanted, prices FROM prices WHERE id = 1`).
		Scan(&t.ETag, &fetched, &t.Wanted, &t.Prices)
	if err == sql.ErrNoRows {
		return PriceTable{}, false, nil
	}
	if err != nil {
		return PriceTable{}, false, fmt.Errorf("read prices: %w", err)
	}
	t.FetchedAt = fromMS(fetched)
	return t, true, nil
}

func (s *Store) SavePriceTable(ctx context.Context, t PriceTable) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO prices (id, etag, fetched_at, wanted, prices) VALUES (1, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET etag = excluded.etag, fetched_at = excluded.fetched_at,
			wanted = excluded.wanted, prices = excluded.prices`,
		t.ETag, ms(t.FetchedAt), string(t.Wanted), string(t.Prices))
	if err != nil {
		return fmt.Errorf("save prices: %w", err)
	}
	return nil
}
