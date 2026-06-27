// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package compression

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"testing"
)

// This benchmark answers "what would LZ4 buy the sqd-go coldcache?" at the codec
// level, comparing every algorithm the Pebble block layer can use behind one
// interface. It builds sstable-block-sized buffers of faithful coldcache
// `posLike` records (sqd-go/coldcache: a Polymarket/Uniswap position store) and
// reports, per codec:
//
//   - ratio          (uncompressed/compressed; affects I/O + cache footprint)
//   - compress  MB/s  (the codec component of a write)
//   - decompress MB/s (the codec component of a block-cache MISS read; a cache
//     HIT does not decode, so the codec is off the hot read path there)
//
// Two data profiles are measured because the gain depends entirely on
// compressibility:
//
//   - "realistic": structured production-shaped data (a handful of repeated
//     TokenIDs, 256-bit amounts/prices that only use their low word so the high
//     24 bytes are zero, small increasing block numbers). This is compressible.
//   - "random": every field uniformly random (what coldcache's randValue
//     benchmark generator currently produces). This is incompressible, and is
//     why Snappy/None/LZ4 look identical in the existing coldcache benchmarks.
//
// Run:
//
//	go test ./internal/compression -run=NONE -bench=BenchmarkColdCacheCodec -benchmem

// posLike byte layout (mirrors sqd-go/coldcache/coldcache_test.go):
//
//	User[20] TokenID[32] Amount[4]u64 AvgPrice[4]u64 RealizedPnL[4]u64
//	TotalBought[4]u64 UpdatedAtBlock,UpdatedAt,BlockNumber,TxIndex,LogIndex u64
//	Tombstone bool(+7 pad)
const coldRecordSize = 20 + 32 + 4*(4*8) + 5*8 + 8 // 228 bytes

func appendU256Low(buf []byte, low uint64) []byte {
	var w [32]byte
	binary.LittleEndian.PutUint64(w[0:8], low) // high 3 words stay zero
	return append(buf, w[:]...)
}

// genColdBlock builds a buffer of ~targetBytes of concatenated coldcache records.
func genColdBlock(targetBytes int, realistic bool, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	// A small set of repeated TokenIDs in the realistic profile (a pool/market
	// tracks a handful of tokens); fully random per-record otherwise.
	const nTokens = 8
	tokens := make([][32]byte, nTokens)
	for i := range tokens {
		for j := range tokens[i] {
			tokens[i][j] = byte(r.Uint32())
		}
	}

	buf := make([]byte, 0, targetBytes+coldRecordSize)
	block := uint64(18_000_000)
	for len(buf) < targetBytes {
		// User address: unique random 20 bytes in both profiles (incompressible).
		for i := 0; i < 20; i++ {
			buf = append(buf, byte(r.Uint32()))
		}
		// TokenID.
		if realistic {
			t := tokens[r.IntN(nTokens)]
			buf = append(buf, t[:]...)
		} else {
			for i := 0; i < 32; i++ {
				buf = append(buf, byte(r.Uint32()))
			}
		}
		// 4x 256-bit fields (Amount, AvgPrice, RealizedPnL, TotalBought).
		for f := 0; f < 4; f++ {
			if realistic {
				buf = appendU256Low(buf, r.Uint64()%1_000_000_000_000) // < 1e12
			} else {
				for w := 0; w < 4; w++ {
					buf = binary.LittleEndian.AppendUint64(buf, r.Uint64())
				}
			}
		}
		// 5 scalar u64s.
		if realistic {
			block += uint64(r.IntN(4)) // small increasing block number
			buf = binary.LittleEndian.AppendUint64(buf, block)
			buf = binary.LittleEndian.AppendUint64(buf, uint64(1_700_000_000+r.IntN(10_000_000)))
			buf = binary.LittleEndian.AppendUint64(buf, block)
			buf = binary.LittleEndian.AppendUint64(buf, uint64(r.IntN(500)))
			buf = binary.LittleEndian.AppendUint64(buf, uint64(r.IntN(500)))
		} else {
			for s := 0; s < 5; s++ {
				buf = binary.LittleEndian.AppendUint64(buf, r.Uint64())
			}
		}
		// Tombstone bool + padding.
		buf = append(buf, 0, 0, 0, 0, 0, 0, 0, 0)
	}
	return buf
}

var coldCodecs = []struct {
	name string
	s    Setting
}{
	{"None", NoCompression},
	{"Snappy", SnappySetting},
	{"LZ4", Lz4Fastest},
	{"MinLZ", MinLZFastest},
	{"Zstd1", ZstdLevel1},
	{"Zstd3", ZstdLevel3},
}

func BenchmarkColdCacheCodec(b *testing.B) {
	for _, profile := range []struct {
		name      string
		realistic bool
	}{
		{"realistic", true},
		{"random", false},
	} {
		for _, blockKB := range []int{4, 32} {
			block := genColdBlock(blockKB<<10, profile.realistic, 1)
			b.Run(fmt.Sprintf("%s/block=%dKB", profile.name, blockKB), func(b *testing.B) {
				for _, c := range coldCodecs {
					// Compress: throughput on the uncompressed input, plus the
					// achieved ratio and compressed size as custom metrics.
					b.Run(c.name+"/compress", func(b *testing.B) {
						comp := GetCompressor(c.s)
						defer comp.Close()
						out, _ := comp.Compress(nil, block)
						ratio := float64(len(block)) / float64(len(out))
						b.SetBytes(int64(len(block)))
						b.ReportAllocs()
						b.ResetTimer()
						for i := 0; i < b.N; i++ {
							out, _ = comp.Compress(out[:0], block)
						}
						b.StopTimer()
						b.ReportMetric(ratio, "ratio")
						b.ReportMetric(float64(len(out)), "comp_bytes")
					})

					// Decompress: throughput restoring the original block. This is
					// the codec cost on a block-cache miss.
					b.Run(c.name+"/decompress", func(b *testing.B) {
						comp := GetCompressor(c.s)
						compressed, setting := comp.Compress(nil, block)
						comp.Close()
						dec := GetDecompressor(setting.Algorithm)
						defer dec.Close()
						dlen, err := dec.DecompressedLen(compressed)
						if err != nil {
							b.Fatalf("decompressed len: %v", err)
						}
						dst := make([]byte, dlen)
						b.SetBytes(int64(len(block)))
						b.ResetTimer()
						for i := 0; i < b.N; i++ {
							if err := dec.DecompressInto(dst, compressed); err != nil {
								b.Fatalf("decompress: %v", err)
							}
						}
					})
				}
			})
		}
	}
}
