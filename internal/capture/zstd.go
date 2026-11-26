package capture

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	// CodecRaw stores payload bytes uncompressed.
	CodecRaw = 0
	// CodecZstd stores payload bytes compressed with Zstandard.
	CodecZstd = 1

	minCompressBytes = 256
)

var (
	codecOnce   sync.Once
	zstdEncoder *zstd.Encoder
	zstdDecoder *zstd.Decoder
	codecErr    error
)

func initCodecs() {
	codecOnce.Do(func() {
		zstdEncoder, codecErr = zstd.NewWriter(nil,
			zstd.WithEncoderConcurrency(1),
			zstd.WithLowerEncoderMem(true),
		)
		if codecErr != nil {
			return
		}
		zstdDecoder, codecErr = zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
		)
	})
}

func compressBytes(raw []byte) ([]byte, int) {
	if len(raw) == 0 {
		return []byte{}, CodecRaw
	}
	if len(raw) < minCompressBytes {
		return raw, CodecRaw
	}
	initCodecs()
	if codecErr != nil {
		return raw, CodecRaw
	}
	dst := make([]byte, 0, len(raw)/2)
	enc := zstdEncoder.EncodeAll(raw, dst)
	if len(enc) >= len(raw) {
		return raw, CodecRaw
	}
	return enc, CodecZstd
}

func decompressBytes(data []byte, codec int) ([]byte, error) {
	switch codec {
	case CodecRaw:
		if data == nil {
			return []byte{}, nil
		}
		return data, nil
	case CodecZstd:
		if len(data) == 0 {
			return []byte{}, nil
		}
		initCodecs()
		if codecErr != nil {
			return nil, fmt.Errorf("init zstd decoder: %w", codecErr)
		}
		out, err := zstdDecoder.DecodeAll(data, nil)
		if err != nil {
			return nil, fmt.Errorf("zstd decode: %w", err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown capture codec %d", codec)
	}
}

func nonNilBytes(b []byte) []byte {
	if b == nil {
		return []byte{}
	}
	return b
}

// marshalNoEscape encodes v as compact JSON without HTML-escaping <, >, or &.
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	return b, nil
}
