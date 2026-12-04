package keys

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adeci/raidho/internal/scrub"
	"github.com/adeci/raidho/internal/store"
)

const (
	prefix     = "raidho_"
	defaultCap = 16
)

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

type Key struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedAt time.Time `json:"created_at"`
	RevokedAt time.Time `json:"revoked_at,omitzero"`
	Cap       int       `json:"inflight_cap"`
	// Allow lists the models the key may use; see ParseAllow.
	Allow    []string `json:"allow"`
	Color    string   `json:"color,omitempty"`
	InFlight int      `json:"in_flight"`
	// Capture and Scrub are admin-only and never serialized in public key responses.
	Capture bool   `json:"-"`
	Scrub   string `json:"-"`
}

type Keys struct {
	store *store.Store
	now   func() time.Time

	// Lock order: writeMu, then mu. writeMu serializes store mutations and the
	// matching in-memory cache updates so concurrent mutations cannot reorder
	// and resurrect revoked keys.
	writeMu  sync.Mutex
	mu       sync.Mutex
	byHash   map[[sha256.Size]byte]store.Key // active keys
	inflight map[int64]int
}

func New(ctx context.Context, st *store.Store, now func() time.Time) (*Keys, error) {
	k := &Keys{
		store:    st,
		now:      now,
		byHash:   map[[sha256.Size]byte]store.Key{},
		inflight: map[int64]int{},
	}
	if err := k.load(ctx); err != nil {
		return nil, err
	}
	return k, nil
}

func (k *Keys) load(ctx context.Context) error {
	all, err := k.store.Keys(ctx)
	if err != nil {
		return err
	}
	byHash := map[[sha256.Size]byte]store.Key{}
	for _, row := range all {
		if row.RevokedAt.IsZero() && len(row.Hash) == sha256.Size {
			byHash[[sha256.Size]byte(row.Hash)] = row
		}
	}
	k.mu.Lock()
	k.byHash = byHash
	k.mu.Unlock()
	return nil
}

func CheckName(name string) error {
	if !validName.MatchString(name) {
		return fmt.Errorf("key name %q: use 1-64 letters, digits, '.', '_' or '-'", name)
	}
	return nil
}

// Create returns the key's secret. Only its SHA-256 is stored, so the secret
// cannot be shown again. A zero capacity means defaultCap; empty scrubMode defaults to "off".
func (k *Keys) Create(ctx context.Context, name string, capacity int, allow []string, capture bool, scrubMode string, color ...string) (string, Key, error) {
	if err := CheckName(name); err != nil {
		return "", Key{}, err
	}
	if capacity == 0 {
		capacity = defaultCap
	}
	if capacity < 1 {
		return "", Key{}, errors.New("in-flight cap must be at least 1")
	}
	allow, err := ParseAllow(allow)
	if err != nil {
		return "", Key{}, err
	}
	mode := scrub.Off
	if strings.TrimSpace(scrubMode) != "" {
		mode, err = scrub.ParseMode(scrubMode)
		if err != nil {
			return "", Key{}, err
		}
	}
	var normColor string
	if len(color) > 0 {
		normColor, err = ParseColor(color[0])
		if err != nil {
			return "", Key{}, err
		}
	}
	secret := prefix + hex.EncodeToString(randomBytes(32))
	sum := sha256.Sum256([]byte(secret))

	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	createdAt := k.now()
	row := store.Key{Name: name, Hash: sum[:], CreatedAt: createdAt, Cap: capacity, Allow: allow, Capture: capture, Scrub: string(mode), Color: normColor}
	id, err := k.store.InsertKey(ctx, row)
	if err != nil {
		return "", Key{}, err
	}
	row.ID = id
	k.mu.Lock()
	k.byHash[sum] = row
	k.mu.Unlock()
	return secret, Key{ID: id, Name: name, CreatedAt: createdAt, Cap: capacity, Allow: slices.Clone(allow), Color: normColor, Capture: capture, Scrub: string(mode)}, nil
}

func (k *Keys) Revoke(ctx context.Context, name string) error {
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if err := k.store.RevokeKey(ctx, name, k.now()); err != nil {
		return err
	}
	k.mu.Lock()
	for sum, r := range k.byHash {
		if r.Name == name {
			delete(k.byHash, sum)
			break
		}
	}
	k.mu.Unlock()
	return nil
}

func (k *Keys) SetCap(ctx context.Context, name string, capacity int) error {
	if capacity < 1 {
		return errors.New("in-flight cap must be at least 1")
	}
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if err := k.store.SetKeyCap(ctx, name, capacity); err != nil {
		return err
	}
	k.mu.Lock()
	for sum, r := range k.byHash {
		if r.Name == name {
			r.Cap = capacity
			k.byHash[sum] = r
			break
		}
	}
	k.mu.Unlock()
	return nil
}

func (k *Keys) SetAllow(ctx context.Context, name string, allow []string) error {
	allow, err := ParseAllow(allow)
	if err != nil {
		return err
	}
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if err := k.store.SetKeyAllow(ctx, name, allow); err != nil {
		return err
	}
	k.mu.Lock()
	for sum, r := range k.byHash {
		if r.Name == name {
			r.Allow = allow
			k.byHash[sum] = r
			break
		}
	}
	k.mu.Unlock()
	return nil
}

// SetCapture toggles payload capture for the active key called name. The update
// applies immediately to new requests; requests already in flight keep their
// request-start snapshot.
func (k *Keys) SetCapture(ctx context.Context, name string, capture bool) error {
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if err := k.store.SetKeyCapture(ctx, name, capture); err != nil {
		return err
	}
	k.mu.Lock()
	for sum, r := range k.byHash {
		if r.Name == name {
			r.Capture = capture
			k.byHash[sum] = r
			break
		}
	}
	k.mu.Unlock()
	return nil
}

func (k *Keys) SetScrub(ctx context.Context, name, mode string) error {
	m, err := scrub.ParseMode(mode)
	if err != nil {
		return err
	}
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if err := k.store.SetKeyScrub(ctx, name, string(m)); err != nil {
		return err
	}
	k.mu.Lock()
	for sum, r := range k.byHash {
		if r.Name == name {
			r.Scrub = string(m)
			k.byHash[sum] = r
			break
		}
	}
	k.mu.Unlock()
	return nil
}

func (k *Keys) SetColor(ctx context.Context, name, color string) error {
	c, err := ParseColor(color)
	if err != nil {
		return err
	}
	k.writeMu.Lock()
	defer k.writeMu.Unlock()
	if err := k.store.SetKeyColor(ctx, name, c); err != nil {
		return err
	}
	k.mu.Lock()
	for sum, r := range k.byHash {
		if r.Name == name {
			r.Color = c
			k.byHash[sum] = r
			break
		}
	}
	k.mu.Unlock()
	return nil
}

// List includes revoked keys.
func (k *Keys) List(ctx context.Context) ([]Key, error) {
	rows, err := k.store.Keys(ctx)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]Key, 0, len(rows))
	for _, r := range rows {
		out = append(out, Key{
			ID: r.ID, Name: r.Name, CreatedAt: r.CreatedAt, RevokedAt: r.RevokedAt,
			Cap: r.Cap, Allow: r.Allow, Color: r.Color, InFlight: k.inflight[r.ID], Capture: r.Capture,
			Scrub: cmp.Or(r.Scrub, string(scrub.Off)),
		})
	}
	return out, nil
}

func (k *Keys) lookup(secret string) (Key, bool) {
	sum := sha256.Sum256([]byte(secret))
	k.mu.Lock()
	defer k.mu.Unlock()
	r, ok := k.byHash[sum]
	if !ok {
		return Key{}, false
	}
	return Key{
		ID: r.ID, Name: r.Name, CreatedAt: r.CreatedAt, Cap: r.Cap, Allow: r.Allow, Color: r.Color,
		InFlight: k.inflight[r.ID], Capture: r.Capture, Scrub: cmp.Or(r.Scrub, string(scrub.Off)),
	}, true
}

// Call release when the request ends.
func (k *Keys) Acquire(key Key) (release func(), ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.inflight[key.ID] >= key.Cap {
		return nil, false
	}
	k.inflight[key.ID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			k.mu.Lock()
			defer k.mu.Unlock()
			if k.inflight[key.ID]--; k.inflight[key.ID] <= 0 {
				delete(k.inflight, key.ID)
			}
		})
	}, true
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b) // crypto/rand.Read never fails
	return b
}
