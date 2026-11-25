package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/adeci/raidho/internal/upstream"
)

// Cooling is not a status but a future cooling_until, which auth_error and
// disabled keep.
const (
	StatusActive    = "active"
	StatusAuthError = "auth_error"
	StatusDisabled  = "disabled"
)

type Account struct {
	ID           int64
	Kind         string
	Alias        string
	Label        string
	Plan         string
	Status       string
	CoolingUntil time.Time
	upstream.Credentials
	Quota     []byte // JSON; nil when never observed
	CreatedAt time.Time
}

// Accounts skips removed accounts.
func (s *Store) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, kind, alias, label, plan, status, cooling_until,
		       access_token, refresh_token, expires_at, upstream_account_id, quota, created_at
		FROM accounts WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var until, expires, created int64
		var quota sql.NullString
		if err := rows.Scan(&a.ID, &a.Kind, &a.Alias, &a.Label, &a.Plan, &a.Status, &until,
			&a.AccessToken, &a.RefreshToken, &expires, &a.AccountID, &quota, &created); err != nil {
			return nil, fmt.Errorf("list accounts: %w", err)
		}
		a.CoolingUntil, a.ExpiresAt, a.CreatedAt = fromMS(until), fromMS(expires), fromMS(created)
		if quota.Valid {
			a.Quota = []byte(quota.String)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) InsertAccount(ctx context.Context, a Account, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO accounts (kind, alias, label, plan, status, access_token, refresh_token,
		                      expires_at, upstream_account_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.Kind, a.Alias, a.Label, a.Plan, StatusActive, a.AccessToken, a.RefreshToken,
		ms(a.ExpiresAt), a.AccountID, ms(now))
	if isUnique(err) {
		return 0, fmt.Errorf("alias %q: %w", a.Alias, ErrExists)
	}
	if err != nil {
		return 0, fmt.Errorf("insert account: %w", err)
	}
	return res.LastInsertId()
}

// SaveCredentials returns once the rotated credentials are on disk.
func (s *Store) SaveCredentials(ctx context.Context, id int64, c upstream.Credentials) error {
	return s.update(ctx, "save credentials", `
		UPDATE accounts SET access_token = ?, refresh_token = ?, expires_at = ?, upstream_account_id = ?
		WHERE id = ? AND deleted_at IS NULL`,
		c.AccessToken, c.RefreshToken, ms(c.ExpiresAt), c.AccountID, id)
}

// SaveLogin clears auth_error but keeps disabled, the cooling deadline and,
// when label or plan is empty, the stored value.
func (s *Store) SaveLogin(ctx context.Context, id int64, c upstream.Credentials, label, plan string) error {
	return s.update(ctx, "save login", `
		UPDATE accounts SET access_token = ?, refresh_token = ?, expires_at = ?, upstream_account_id = ?,
		       label = CASE WHEN ? = '' THEN label ELSE ? END,
		       plan = CASE WHEN ? = '' THEN plan ELSE ? END,
		       status = CASE WHEN status = 'auth_error' THEN 'active' ELSE status END
		WHERE id = ? AND deleted_at IS NULL`,
		c.AccessToken, c.RefreshToken, ms(c.ExpiresAt), c.AccountID, label, label, plan, plan, id)
}

type AccountState struct {
	Status       string
	CoolingUntil time.Time
	Plan         string
	Quota        []byte // JSON; nil when never observed
}

func (s *Store) SaveAccountState(ctx context.Context, id int64, st AccountState) error {
	var quota any
	if st.Quota != nil {
		quota = string(st.Quota)
	}
	return s.update(ctx, "save account state", `
		UPDATE accounts SET status = ?, cooling_until = ?, plan = ?, quota = ?
		WHERE id = ? AND deleted_at IS NULL`,
		st.Status, ms(st.CoolingUntil), st.Plan, quota, id)
}

func (s *Store) SetAccountAlias(ctx context.Context, id int64, alias string) error {
	err := s.update(ctx, "set account alias",
		`UPDATE accounts SET alias = ? WHERE id = ? AND deleted_at IS NULL`, alias, id)
	if isUnique(err) {
		return fmt.Errorf("alias %q: %w", alias, ErrExists)
	}
	return err
}

// DeleteAccount wipes credentials and identifying details but keeps the row so
// the ledger can still name the account.
func (s *Store) DeleteAccount(ctx context.Context, id int64, now time.Time) error {
	return s.update(ctx, "delete account", `
		UPDATE accounts SET deleted_at = ?, access_token = '', refresh_token = '',
		       label = '', upstream_account_id = '', quota = NULL
		WHERE id = ? AND deleted_at IS NULL`, ms(now), id)
}
