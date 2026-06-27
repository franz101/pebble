// Copyright 2026 The LevelDB-Go and Pebble Authors. All rights reserved. Use
// of this source code is governed by a BSD-style license that can be found in
// the LICENSE file.

package sstable

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/internal/base"
	"github.com/cockroachdb/pebble/objstorage"
	"github.com/cockroachdb/pebble/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/sstable/block"
	"github.com/cockroachdb/pebble/sstable/blockiter"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"
)

// TestLz4Compression verifies that the LZ4 compression profile round-trips
// through a real sstable at TableFormatPebblev9, and that LZ4 is gated to v9+:
// older table formats silently fall back to Snappy.
func TestLz4Compression(t *testing.T) {
	type kv struct{ k, v string }
	var kvs []kv
	for i := 0; i < 2000; i++ {
		kvs = append(kvs, kv{
			k: fmt.Sprintf("key%06d", i),
			// A compressible value so LZ4 is actually applied to the data blocks
			// (rather than the block layer storing them uncompressed).
			v: strings.Repeat("lz4-value-", 8),
		})
	}

	testCases := []struct {
		format          TableFormat
		wantCompression string
	}{
		{TableFormatPebblev9, "LZ4"},    // LZ4 supported.
		{TableFormatPebblev6, "Snappy"}, // Gated: falls back to Snappy.
	}

	for _, tc := range testCases {
		t.Run(tc.format.String(), func(t *testing.T) {
			mem := vfs.NewMem()
			f, err := mem.Create("test.sst", vfs.WriteCategoryUnspecified)
			require.NoError(t, err)
			w := NewWriter(objstorageprovider.NewFileWritable(f), WriterOptions{
				TableFormat: tc.format,
				Compression: block.Lz4Compression,
				Comparer:    base.DefaultComparer,
				// Small blocks so the table contains several data blocks.
				BlockSize: 512,
			})
			for _, e := range kvs {
				require.NoError(t, w.Set([]byte(e.k), []byte(e.v)))
			}
			require.NoError(t, w.Close())

			f2, err := mem.Open("test.sst")
			require.NoError(t, err)
			readable, err := objstorage.NewSimpleReadable(f2)
			require.NoError(t, err)
			r, err := NewReader(context.Background(), readable, ReaderOptions{
				Comparer: base.DefaultComparer,
			})
			require.NoError(t, err)
			defer func() { require.NoError(t, r.Close()) }()

			// The compression name recorded in the sstable reflects the version
			// gate: LZ4 at v9, Snappy when LZ4 is downgraded at v6.
			props, err := r.ReadPropertiesBlock(context.Background(), nil /* buffer pool */)
			require.NoError(t, err)
			require.Equal(t, tc.wantCompression, props.CompressionName)

			// Reading back every key exercises the decompression path for the data
			// blocks (NewReader has already decompressed the index and properties
			// blocks, which also use the profile's compression).
			iter, err := r.NewIter(blockiter.NoTransforms, nil /* lower */, nil /* upper */, AssertNoBlobHandles)
			require.NoError(t, err)
			defer func() { require.NoError(t, iter.Close()) }()
			i := 0
			for kv := iter.First(); kv != nil; kv = iter.Next() {
				require.Equal(t, kvs[i].k, string(kv.K.UserKey))
				require.Equal(t, kvs[i].v, string(kv.InPlaceValue()))
				i++
			}
			require.NoError(t, iter.Error())
			require.Equal(t, len(kvs), i)
		})
	}
}
