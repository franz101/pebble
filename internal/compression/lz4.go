// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package compression

import (
	"encoding/binary"
	"sync"

	"github.com/cockroachdb/errors"
	"github.com/cockroachdb/pebble/internal/base"
	"github.com/pierrec/lz4/v4"
)

// lz4Compressor compresses blocks using the LZ4 block format.
//
// The LZ4 *block* format (as opposed to the LZ4 frame format) does not encode
// the decompressed length anywhere in the payload. We therefore prefix the
// compressed payload with a uvarint encoding of the decompressed length, exactly
// like the Zstd codec does (see zstd_cgo.go / zstd_nocgo.go); DecompressedLen
// recovers it without having to decompress.
type lz4Compressor struct {
	// c is not safe for concurrent use, so a lz4Compressor must not be shared
	// between goroutines. Instances are pooled (see lz4CompressorPool).
	c lz4.Compressor
}

var _ Compressor = (*lz4Compressor)(nil)

var lz4CompressorPool = sync.Pool{
	New: func() any { return &lz4Compressor{} },
}

func getLz4Compressor() *lz4Compressor {
	return lz4CompressorPool.Get().(*lz4Compressor)
}

func (l *lz4Compressor) Compress(compressedBuf, b []byte) ([]byte, Setting) {
	// Reserve room for the uvarint length prefix.
	if len(compressedBuf) < binary.MaxVarintLen64 {
		compressedBuf = append(compressedBuf, make([]byte, binary.MaxVarintLen64-len(compressedBuf))...)
	}
	// Ensure there is room for the worst-case compressed size after the prefix so
	// that CompressBlock never reallocates. This also guarantees that a zero
	// return value strictly means the block was incompressible (rather than the
	// destination being too small).
	bound := lz4.CompressBlockBound(len(b))
	if cap(compressedBuf) < binary.MaxVarintLen64+bound {
		compressedBuf = make([]byte, binary.MaxVarintLen64, binary.MaxVarintLen64+bound)
	}

	varIntLen := binary.PutUvarint(compressedBuf, uint64(len(b)))
	n, err := l.c.CompressBlock(b, compressedBuf[varIntLen:varIntLen+bound])
	if err != nil {
		panic(errors.Wrap(err, "lz4 compression"))
	}
	if n == 0 {
		// A destination of at least CompressBlockBound(len(b)) guarantees that
		// CompressBlock succeeds with n > 0 for any non-trivial input (even
		// incompressible input, which it stores as literals, possibly expanding
		// it; the block layer discards such a block via MinReductionPercent). A
		// zero return is therefore an edge case (e.g. empty input). Fall back to
		// Snappy, which always produces a valid, self-describing block; the
		// returned Setting reflects that so the reader uses the Snappy
		// decompressor.
		return (snappyCompressor{}).Compress(compressedBuf[:0], b)
	}
	result := compressedBuf[:varIntLen+n]
	msanWrite(result)
	return result, Setting{Algorithm: Lz4}
}

func (l *lz4Compressor) Close() {
	lz4CompressorPool.Put(l)
}

type lz4Decompressor struct{}

var _ Decompressor = lz4Decompressor{}

func (lz4Decompressor) DecompressInto(buf, compressed []byte) error {
	// Skip the uvarint length prefix written by Compress.
	_, prefixLen := binary.Uvarint(compressed)
	if prefixLen <= 0 {
		return base.CorruptionErrorf("pebble: lz4 compression block has invalid length")
	}
	n, err := lz4.UncompressBlock(compressed[prefixLen:], buf)
	if err != nil {
		return err
	}
	if n != len(buf) {
		return base.CorruptionErrorf("pebble: lz4 decompressed %d bytes, expected %d",
			errors.Safe(n), errors.Safe(len(buf)))
	}
	msanWrite(buf)
	return nil
}

func (lz4Decompressor) DecompressedLen(b []byte) (decompressedLen int, err error) {
	decodedLenU64, varIntLen := binary.Uvarint(b)
	if varIntLen <= 0 {
		return 0, base.CorruptionErrorf("pebble: lz4 compression block has invalid length")
	}
	return int(decodedLenU64), nil
}

func (lz4Decompressor) Close() {}
