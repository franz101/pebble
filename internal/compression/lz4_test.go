// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package compression

import (
	"bytes"
	cryptorand "crypto/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLz4Roundtrip(t *testing.T) {
	// roundtrip compresses b, then decompresses it with the decompressor selected
	// by the returned Setting, and verifies the result matches b.
	roundtrip := func(t *testing.T, b []byte) Algorithm {
		t.Helper()
		c := GetCompressor(Lz4Fastest)
		defer c.Close()
		compressed, st := c.Compress(nil, b)

		d := GetDecompressor(st.Algorithm)
		defer d.Close()
		decodedLen, err := d.DecompressedLen(compressed)
		require.NoError(t, err)
		require.Equal(t, len(b), decodedLen)
		decompressed := make([]byte, len(b))
		require.NoError(t, d.DecompressInto(decompressed, compressed))
		require.True(t, bytes.Equal(b, decompressed))
		return st.Algorithm
	}

	t.Run("compressible", func(t *testing.T) {
		// Highly compressible input produces a genuine LZ4 block.
		for _, n := range []int{1, 100, 1 << 10, 1 << 16, 4 << 20} {
			b := make([]byte, n)
			for i := range b {
				b[i] = byte(i / 64)
			}
			require.Equal(t, Lz4, roundtrip(t, b))
		}
	})

	t.Run("high-entropy", func(t *testing.T) {
		// High-entropy input is "incompressible": LZ4 stores it as literals and
		// the block ends up larger than the input. The block layer (not this
		// codec) is responsible for discarding such a block; here we only verify
		// the codec round-trips it correctly.
		b := make([]byte, 4<<10)
		_, err := cryptorand.Read(b)
		require.NoError(t, err)
		require.Equal(t, Lz4, roundtrip(t, b))
	})

	t.Run("empty", func(t *testing.T) {
		roundtrip(t, nil)
		roundtrip(t, []byte{})
	})
}
