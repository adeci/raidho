package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

type Key struct {
	ID        int64
	Name      string
	Hash      []byte
	CreatedAt time.Time
	RevokedAt time.Time // zero while active
	Cap       int
	Allow     []string
}

func (s *Store) InsertKey(ctx context.Context, k Key) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO keys (name, hash, created_at, inflight_cap, allow) VALUES (?, ?, ?, ?, ?)`,
		k.Name, k.Hash, ms(k.CreatedAt), k.Cap, strings.Join(k.Allow, ","))
	if isUnique(err) {
		return 0, fmt.Errorf("key %q: %w", k.Name, ErrExists)
	}
	if err != nil {
		return 0, fmt.Errorf("insert key: %w", err)
	}
	return res.LastInsertId()
}

func (s *Store) RevokeKey(ctx context.Context, name string, now time.Time) error {
	return s.update(ctx, "revoke key",
		`UPDATE keys SET revoked_at = ? WHERE name = ? AND revoked_at IS NULL`, ms(now), name)
}

func (s *Store) SetKeyCap(ctx context.Context, name string, capacity int) error {
	return s.update(ctx, "set key cap",
		`UPDATE keys SET inflight_cap = ? WHERE name = ? AND revoked_at IS NULL`, capacity, name)
}

func (s *Store) SetKeyAllow(ctx context.Context, name string, allow []string) error {
	return s.update(ctx, "set key allow",
		`UPDATE keys SET allow = ? WHERE name = ? AND revoked_at IS NULL`, strings.Join(allow, ","), name)
}

func (s *Store) Keys(ctx context.Context) ([]Key, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, hash, created_at, revoked_at, inflight_cap, allow FROM keys ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list keys: %w", err)
	}
	defer rows.Close()
	var keys []Key
	for rows.Next() {
		var k Key
		var created int64
		var revoked sql.NullInt64
		var allow string
		if err := rows.Scan(&k.ID, &k.Name, &k.Hash, &created, &revoked, &k.Cap, &allow); err != nil {
			return nil, fmt.Errorf("list keys: %w", err)
		}
		k.CreatedAt, k.RevokedAt, k.Allow = fromMS(created), nullMS(revoked), strings.Split(allow, ",")
		keys = append(keys, k)
	}
	return keys, rows.Err()
}
