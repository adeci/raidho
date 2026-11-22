package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type StaticUpstream struct {
	Name          string
	BaseURL       string
	Auth          string
	APIKey        string
	Formats       []string
	PriceProvider string
}

func (s *Store) StaticUpstreams(ctx context.Context) ([]StaticUpstream, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, base_url, auth, api_key, formats, price_provider
		FROM static_upstreams ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list static upstreams: %w", err)
	}
	defer rows.Close()
	var out []StaticUpstream
	for rows.Next() {
		var u StaticUpstream
		var formats string
		if err := rows.Scan(&u.Name, &u.BaseURL, &u.Auth, &u.APIKey, &formats, &u.PriceProvider); err != nil {
			return nil, fmt.Errorf("list static upstreams: %w", err)
		}
		u.Formats = strings.Split(formats, ",")
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) InsertStaticUpstream(ctx context.Context, u StaticUpstream, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO static_upstreams (name, base_url, auth, api_key, formats, price_provider, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		u.Name, u.BaseURL, u.Auth, u.APIKey, strings.Join(u.Formats, ","), u.PriceProvider, ms(now))
	if isUnique(err) {
		return fmt.Errorf("upstream %q: %w", u.Name, ErrExists)
	}
	if err != nil {
		return fmt.Errorf("insert upstream %q: %w", u.Name, err)
	}
	return nil
}

func (s *Store) UpdateStaticUpstream(ctx context.Context, u StaticUpstream) error {
	return s.update(ctx, "update upstream", `
		UPDATE static_upstreams SET base_url = ?, auth = ?, api_key = ?, formats = ?, price_provider = ?
		WHERE name = ?`,
		u.BaseURL, u.Auth, u.APIKey, strings.Join(u.Formats, ","), u.PriceProvider, u.Name)
}

func (s *Store) DeleteStaticUpstream(ctx context.Context, name string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete upstream %q: %w", name, err)
	}
	defer tx.Rollback()
	if err := affected(tx.ExecContext(ctx, `DELETE FROM static_upstreams WHERE name = ?`, name)); err != nil {
		return fmt.Errorf("delete upstream %q: %w", name, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM models WHERE upstream = ?`, name); err != nil {
		return fmt.Errorf("delete models of %q: %w", name, err)
	}
	return tx.Commit()
}
