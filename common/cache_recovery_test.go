// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package common

import (
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/protobuf/proto"
)

func TestCacheRecoveryAfterReorgPreservesRemainingBlocks(t *testing.T) {
	cacheRecoveryTestLogger(t)
	cache, dir, blocks := cacheRecoveryTestCache(t, 0)

	cacheRecoveryCorruptTip(t, cache)
	cacheRecoveryAssertTipCorrupt(t, cache)
	cache.Reorg(5)
	cache.recoverIfStillCorrupt(5)

	if got := cache.GetNextHeight(); got != 5 {
		t.Fatalf("recovery after Reorg lost valid blocks: next height %d, want 5", got)
	}
	for height, want := range blocks[:5] {
		if got := cache.Get(height); got == nil || !proto.Equal(got, want) {
			t.Fatalf("block %d is missing after recovery", height)
		}
	}

	cache.Close()
	cache = NewBlockCache(dir, "unittestnet", 0, -1)
	defer cache.Close()
	if got := cache.GetNextHeight(); got != 5 {
		t.Fatalf("reorged cache was not preserved after restart: next height %d, want 5", got)
	}
	for height, want := range blocks[:5] {
		if got := cache.Get(height); got == nil || !proto.Equal(got, want) {
			t.Fatalf("block %d is missing after restart", height)
		}
	}
}

func TestCacheRecoveryStillClearsUnrepairedCorruption(t *testing.T) {
	cacheRecoveryTestLogger(t)
	cache, dir, _ := cacheRecoveryTestCache(t, 0)

	cacheRecoveryCorruptTip(t, cache)
	cacheRecoveryAssertTipCorrupt(t, cache)
	cache.recoverIfStillCorrupt(5)

	if got := cache.GetNextHeight(); got != 0 {
		t.Fatalf("unrepaired corruption did not reset the cache: next height %d", got)
	}
	lengthsPath, blocksPath := DbFileNames(dir, "unittestnet")
	for _, path := range []string{lengthsPath, blocksPath} {
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if len(contents) != 0 {
			t.Fatalf("unrepaired corruption left %d bytes in %s", len(contents), path)
		}
	}

	cache.Close()
	cache = NewBlockCache(dir, "unittestnet", 0, -1)
	defer cache.Close()
	if got := cache.GetNextHeight(); got != 0 {
		t.Fatalf("reset cache was not empty after restart: next height %d", got)
	}
}

func TestCacheRecoveryAfterReorgAndReAddPreservesAllBlocks(t *testing.T) {
	cacheRecoveryTestLogger(t)
	cache, dir, blocks := cacheRecoveryTestCache(t, 0)

	cacheRecoveryCorruptTip(t, cache)
	cacheRecoveryAssertTipCorrupt(t, cache)
	cache.Reorg(5)
	if err := cache.Add(5, blocks[5]); err != nil {
		t.Fatalf("re-add block 5 after reorg: %v", err)
	}
	cache.recoverIfStillCorrupt(5)

	if got := cache.GetNextHeight(); got != 6 {
		t.Fatalf("recovery cleared the re-added tip: next height %d, want 6", got)
	}
	for height, want := range blocks {
		if got := cache.Get(height); got == nil || !proto.Equal(got, want) {
			t.Fatalf("block %d is missing after recovery", height)
		}
	}

	cache.Close()
	cache = NewBlockCache(dir, "unittestnet", 0, -1)
	defer cache.Close()
	if got := cache.GetNextHeight(); got != 6 {
		t.Fatalf("re-added cache was not preserved after restart: next height %d, want 6", got)
	}
	for height, want := range blocks {
		if got := cache.Get(height); got == nil || !proto.Equal(got, want) {
			t.Fatalf("block %d is missing after restart", height)
		}
	}
}

// A block whose hash isn't 32 bytes must not reach the db files.
func TestCacheAddRejectsBadHashLength(t *testing.T) {
	cacheRecoveryTestLogger(t)
	cache, _, blocks := cacheRecoveryTestCache(t, 0)

	bad := proto.Clone(blocks[5]).(*walletrpc.CompactBlock)
	bad.Height = 6
	bad.Hash = bad.Hash[:31]
	if err := cache.Add(6, bad); err == nil {
		t.Fatal("Add accepted a 31-byte block hash")
	}
	if got := cache.GetNextHeight(); got != 6 {
		t.Fatalf("rejected block changed the next height to %d, want 6", got)
	}
}

func cacheRecoveryTestLogger(t *testing.T) {
	t.Helper()
	old := Log
	logger := logrus.New()
	logger.SetOutput(io.Discard)
	Log = logrus.NewEntry(logger)
	t.Cleanup(func() { Log = old })
}

func cacheRecoveryTestCache(t *testing.T, firstHeight int) (*BlockCache, string, []*walletrpc.CompactBlock) {
	t.Helper()
	var fixtures []struct {
		Full string `json:"full"`
	}
	data, err := os.ReadFile("../testdata/compact_blocks.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	if len(fixtures) < 6 {
		t.Fatal("need six consecutive compact-block fixtures")
	}

	dir := t.TempDir()
	cache := NewBlockCache(dir, "unittestnet", firstHeight, -1)
	t.Cleanup(cache.Close)
	blocks := make([]*walletrpc.CompactBlock, 0, 6)
	for i, fixture := range fixtures[:6] {
		raw, err := hex.DecodeString(fixture.Full)
		if err != nil {
			t.Fatal(err)
		}
		blockParser := parser.NewBlock()
		rest, err := blockParser.ParseFromSlice(raw)
		if err != nil || len(rest) != 0 {
			t.Fatalf("fixture parse failed: %v; trailing bytes %d", err, len(rest))
		}
		block := blockParser.ToCompact()
		block.Height = uint64(firstHeight + i)
		if err := cache.Add(firstHeight+i, block); err != nil {
			t.Fatal(err)
		}
		blocks = append(blocks, block)
	}
	cache.Sync()
	return cache, dir, blocks
}

func cacheRecoveryCorruptTip(t *testing.T, cache *BlockCache) {
	t.Helper()
	contents, err := os.ReadFile(cache.blocksName)
	if err != nil {
		t.Fatal(err)
	}
	offset := cache.starts[5]
	file, err := os.OpenFile(cache.blocksName, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteAt([]byte{contents[offset] ^ 1}, offset); err != nil {
		t.Fatal(err)
	}
}

func cacheRecoveryAssertTipCorrupt(t *testing.T, cache *BlockCache) {
	t.Helper()
	cache.mutex.RLock()
	block := cache.readBlock(5)
	cache.mutex.RUnlock()
	if block != nil {
		t.Fatal("corrupted tip passed its checksum check")
	}
}

// --sync-from-height must remove the discarded blocks from disk, so the
// re-fetched blocks replace them instead of being appended after them.
func TestCacheSyncFromHeightReplacesDiscardedBlocks(t *testing.T) {
	cacheRecoveryTestLogger(t)
	cache, dir, blocks := cacheRecoveryTestCache(t, 0)
	t.Cleanup(func() { cache.Close() })
	cache.Close()

	cache = NewBlockCache(dir, "unittestnet", 0, 3)
	if got := cache.GetNextHeight(); got != 3 {
		t.Fatalf("next height %d after --sync-from-height 3, want 3", got)
	}
	refetched := proto.Clone(blocks[3]).(*walletrpc.CompactBlock)
	refetched.Time++
	want := append(append([]*walletrpc.CompactBlock{}, blocks[:3]...), refetched, blocks[4], blocks[5])
	for height := 3; height < 6; height++ {
		if err := cache.Add(height, want[height]); err != nil {
			t.Fatal(err)
		}
	}
	if got := cache.Get(3); got == nil || !proto.Equal(got, refetched) {
		t.Fatal("block 3 is not the re-fetched block")
	}

	cache.Close()
	cache = NewBlockCache(dir, "unittestnet", 0, -1)
	if got := cache.GetNextHeight(); got != 6 {
		t.Fatalf("next height %d after restart, want 6", got)
	}
	for height, w := range want {
		if got := cache.Get(height); got == nil || !proto.Equal(got, w) {
			t.Fatalf("block %d is wrong after restart", height)
		}
	}
}

// A crash can leave either file ahead of the other. Check the files before
// appending: reading back an identical block can hide a stale tail.
func TestCacheRecoversAfterUncleanShutdown(t *testing.T) {
	cacheRecoveryTestLogger(t)
	const first = 100
	for _, tc := range []struct {
		name          string
		lengthsSize   int64
		blocks        int   // number of complete blocks on disk
		trailingBytes int64 // bytes of the next block
		keep          int
	}{
		{"unindexed block", 5 * 4, 6, 0, 5},
		{"one length byte", 5*4 + 1, 6, 0, 5},
		{"two length bytes", 5*4 + 2, 6, 0, 5},
		{"three length bytes", 5*4 + 3, 6, 0, 5},
		{"partial last block", 6 * 4, 5, 10, 5},
		{"missing blocks", 6 * 4, 3, 0, 3},
		{"partial first block", 6 * 4, 0, 10, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache, dir, blocks := cacheRecoveryTestCache(t, first)
			wantBlocksSize := cache.starts[tc.keep]
			cache.Close()
			if err := os.Truncate(cache.lengthsName, tc.lengthsSize); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(cache.blocksName, cache.starts[tc.blocks]+tc.trailingBytes); err != nil {
				t.Fatal(err)
			}

			cache = NewBlockCache(dir, unitTestChain, first, -1)
			defer cache.Close()
			for path, want := range map[string]int64{
				cache.lengthsName: int64(tc.keep * 4),
				cache.blocksName:  wantBlocksSize,
			} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := info.Size(); got != want {
					t.Errorf("%s has %d bytes after recovery, want %d", path, got, want)
				}
			}
			next := first + tc.keep
			if got := cache.GetNextHeight(); got != next {
				t.Fatalf("next height %d, want %d", got, next)
			}
			for i, want := range blocks[:tc.keep] {
				if !proto.Equal(cache.Get(first+i), want) {
					t.Fatalf("lost block %d during recovery", first+i)
				}
			}
			refetched := proto.Clone(blocks[tc.keep]).(*walletrpc.CompactBlock)
			refetched.Time++
			if err := cache.Add(next, refetched); err != nil {
				t.Fatal(err)
			}
			cache.Close()

			reopened := NewBlockCache(dir, unitTestChain, first, -1)
			defer reopened.Close()
			if !proto.Equal(reopened.Get(next), refetched) {
				t.Fatalf("block %d is not the re-fetched block after restart", next)
			}
		})
	}
}
