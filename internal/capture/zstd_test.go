package capture

import (
	"bytes"
	"crypto/rand"
	"sync"
	"testing"
)

func TestZstdCodecThresholds(t *testing.T) {
	// Empty / nil stays raw and non-nil.
	data, codec := compressBytes(nil)
	if codec != CodecRaw || data == nil || len(data) != 0 {
		t.Fatalf("nil input: got codec=%d len=%d isNil=%v", codec, len(data), data == nil)
	}

	// Below 256 bytes stays raw.
	small := bytes.Repeat([]byte("a"), 255)
	data, codec = compressBytes(small)
	if codec != CodecRaw {
		t.Fatalf("small input: got codec=%d, want %d", codec, CodecRaw)
	}
	dec, err := decompressBytes(data, codec)
	if err != nil || !bytes.Equal(dec, small) {
		t.Fatalf("small round-trip failed: err=%v", err)
	}

	// >= 256 compressible bytes uses zstd and shrinks.
	large := bytes.Repeat([]byte("<system-reminder>hello world</system-reminder>\n"), 100)
	data, codec = compressBytes(large)
	if codec != CodecZstd {
		t.Fatalf("compressible input: got codec=%d, want %d", codec, CodecZstd)
	}
	if len(data) >= len(large) {
		t.Fatalf("expected compressed size < raw (%d >= %d)", len(data), len(large))
	}
	dec, err = decompressBytes(data, codec)
	if err != nil || !bytes.Equal(dec, large) {
		t.Fatalf("compressible round-trip failed: err=%v", err)
	}

	// Incompressible random data falls back to raw.
	incomp := make([]byte, 4096)
	if _, err := rand.Read(incomp); err != nil {
		t.Fatal(err)
	}
	data, codec = compressBytes(incomp)
	if codec != CodecRaw {
		t.Fatalf("incompressible input: got codec=%d, want %d", codec, CodecRaw)
	}
	if !bytes.Equal(data, incomp) {
		t.Fatal("incompressible data mismatch")
	}

	// Unknown codec returns error.
	if _, err := decompressBytes([]byte("abc"), 99); err == nil {
		t.Fatal("expected error for unknown codec")
	}
}

func TestZstdConcurrentSafety(t *testing.T) {
	payload := bytes.Repeat([]byte(`{"role":"user","content":"<system-reminder>test</system-reminder>"}`), 64)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 25 {
				enc, codec := compressBytes(payload)
				if codec != CodecZstd {
					t.Errorf("expected zstd codec, got %d", codec)
					return
				}
				dec, err := decompressBytes(enc, codec)
				if err != nil {
					t.Errorf("decompress: %v", err)
					return
				}
				if !bytes.Equal(dec, payload) {
					t.Errorf("round-trip mismatch")
					return
				}
			}
		}()
	}
	wg.Wait()
}
