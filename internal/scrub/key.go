package scrub

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// LoadOrCreateKey returns a 32-byte HMAC master key from override (32 raw bytes
// or 64 hex chars) or path. Missing files are created atomically with mode 0600.
func LoadOrCreateKey(path string, override []byte) ([32]byte, error) {
	if len(override) > 0 {
		return parseKeyBytes(override)
	}
	if path == "" {
		return [32]byte{}, errors.New("scrub key path is empty")
	}

	if info, statErr := os.Stat(path); statErr == nil {
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			return [32]byte{}, fmt.Errorf("scrub key %s has insecure permissions %04o (want 0600)", path, perm)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return [32]byte{}, fmt.Errorf("read scrub key %s: %w", path, err)
		}
		k, parseErr := parseKeyBytes(data)
		if parseErr != nil {
			return [32]byte{}, fmt.Errorf("scrub key %s: %w", path, parseErr)
		}
		return k, nil
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return [32]byte{}, fmt.Errorf("stat scrub key %s: %w", path, statErr)
	}

	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return [32]byte{}, fmt.Errorf("create scrub key dir: %w", err)
		}
	}

	var key [32]byte
	if _, err := io.ReadFull(rand.Reader, key[:]); err != nil {
		return [32]byte{}, fmt.Errorf("generate scrub key: %w", err)
	}

	var buf [65]byte
	hex.Encode(buf[:64], key[:])
	buf[64] = '\n'

	// Stage into a 0600 temp file and hardlink so concurrent readers never observe
	// a zero-byte file during creation.
	var suffix [8]byte
	if _, err := io.ReadFull(rand.Reader, suffix[:]); err != nil {
		return [32]byte{}, fmt.Errorf("generate temp suffix: %w", err)
	}
	tmpPath := filepath.Join(dir, "."+filepath.Base(path)+".tmp."+hex.EncodeToString(suffix[:]))
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return [32]byte{}, fmt.Errorf("create temp scrub key: %w", err)
	}
	if err := writeAllAndClose(f, buf[:]); err != nil {
		_ = os.Remove(tmpPath)
		return [32]byte{}, fmt.Errorf("write temp scrub key: %w", err)
	}
	defer func() { _ = os.Remove(tmpPath) }()

	if err := os.Link(tmpPath, path); err == nil {
		return key, nil
	} else if errors.Is(err, os.ErrExist) {
		return readExistingKey(path)
	}

	// Fallback for filesystems without hard links.
	df, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return readExistingKey(path)
		}
		return [32]byte{}, fmt.Errorf("create scrub key %s: %w", path, err)
	}
	if err := writeAllAndClose(df, buf[:]); err != nil {
		_ = os.Remove(path)
		return [32]byte{}, fmt.Errorf("write scrub key %s: %w", path, err)
	}
	return key, nil
}

func readExistingKey(path string) ([32]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return [32]byte{}, fmt.Errorf("stat scrub key %s: %w", path, err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return [32]byte{}, fmt.Errorf("scrub key %s has insecure permissions %04o (want 0600)", path, perm)
	}
	var data []byte
	for attempt := range 10 {
		data, err = os.ReadFile(path)
		if err != nil {
			return [32]byte{}, fmt.Errorf("read scrub key %s: %w", path, err)
		}
		if len(data) > 0 {
			break
		}
		if attempt < 9 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	k, err := parseKeyBytes(data)
	if err != nil {
		return [32]byte{}, fmt.Errorf("scrub key %s: %w", path, err)
	}
	return k, nil
}

func writeAllAndClose(f *os.File, b []byte) error {
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func parseKeyBytes(b []byte) ([32]byte, error) {
	var key [32]byte
	if len(b) == 32 {
		copy(key[:], b)
		return key, nil
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 64 {
		if _, err := hex.Decode(key[:], trimmed); err != nil {
			return [32]byte{}, fmt.Errorf("malformed hex scrub key: %w", err)
		}
		return key, nil
	}
	return [32]byte{}, fmt.Errorf("malformed scrub key: got %d bytes (want 32 raw bytes or 64 hex chars)", len(b))
}
