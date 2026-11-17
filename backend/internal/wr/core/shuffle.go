package core

import (
	"encoding/binary"
	"errors"

	"golang.org/x/crypto/chacha20"
)

// uint32Stream is the ChaCha20 keystream (encrypting zeros) under a 32-byte seed with zero
// counter/nonce, read as little-endian uint32s. Matches Node's 16-byte zero IV (4B counter + 12B nonce).
type uint32Stream struct {
	c   *chacha20.Cipher
	buf []byte
	off int
}

func newStream(seed []byte) (*uint32Stream, error) {
	c, err := chacha20.NewUnauthenticatedCipher(seed, make([]byte, chacha20.NonceSize))
	if err != nil {
		return nil, err
	}
	return &uint32Stream{c: c, buf: make([]byte, 4096), off: 4096}, nil
}

func (s *uint32Stream) next() uint32 {
	if s.off >= len(s.buf) {
		clear(s.buf)
		s.c.XORKeyStream(s.buf, s.buf)
		s.off = 0
	}
	v := binary.LittleEndian.Uint32(s.buf[s.off:])
	s.off += 4
	return v
}

// uniform returns an integer in [0,n) by rejection sampling on uint32.
func (s *uint32Stream) uniform(n uint64) uint64 {
	limit := (uint64(1) << 32) / n * n
	for {
		x := uint64(s.next())
		if x < limit {
			return x % n
		}
	}
}

// SeededShuffle is a Fisher-Yates driven by a ChaCha20 keystream. It returns a new slice; seed must be 32 bytes.
func SeededShuffle[T any](items []T, seed []byte) ([]T, error) {
	if len(seed) != 32 {
		return nil, errors.New("seed must be 32 bytes")
	}
	out := append([]T(nil), items...)
	s, err := newStream(seed)
	if err != nil {
		return nil, err
	}
	for i := len(out) - 1; i > 0; i-- {
		j := int(s.uniform(uint64(i + 1)))
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}
