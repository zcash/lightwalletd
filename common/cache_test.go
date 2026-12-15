// Copyright (c) 2019-2020 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package common

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/protobuf/proto"
)

var compacts []*walletrpc.CompactBlock
var cache *BlockCache

const (
	unitTestPath  = "unittestcache"
	unitTestChain = "unittestnet"
)

func TestCache(t *testing.T) {
	type compactTest struct {
		BlockHeight int    `json:"block"`
		BlockHash   string `json:"hash"`
		PrevHash    string `json:"prev"`
		Full        string `json:"full"`
		Compact     string `json:"compact"`
	}
	var compactTests []compactTest

	blockJSON, err := os.ReadFile("../testdata/compact_blocks.json")
	if err != nil {
		t.Fatal(err)
	}

	err = json.Unmarshal(blockJSON, &compactTests)
	if err != nil {
		t.Fatal(err)
	}

	// Derive compact blocks from file data (setup, not part of the test).
	for _, test := range compactTests {
		blockData, _ := hex.DecodeString(test.Full)
		block := parser.NewBlock()
		blockData, err = block.ParseFromSlice(blockData)
		if err != nil {
			t.Fatal(err)
		}
		if len(blockData) > 0 {
			t.Error("Extra data remaining")
		}
		compacts = append(compacts, block.ToCompact())
	}

	// Pretend Sapling starts at 289460.
	os.RemoveAll(unitTestPath)
	cache = NewBlockCache(unitTestPath, unitTestChain, 289460, 0)

	// Initially cache is empty.
	if cache.GetLatestHeight() != -1 {
		t.Fatal("unexpected GetLatestHeight")
	}
	if cache.firstBlock != 289460 {
		t.Fatal("unexpected initial firstBlock")
	}
	if cache.nextBlock != 289460 {
		t.Fatal("unexpected initial nextBlock")
	}
	fillCache(t)
	reorgCache(t)
	fillCache(t)

	// Simulate a restart to ensure the db files are read correctly.
	cache = NewBlockCache(unitTestPath, unitTestChain, 289460, -1)

	// Should still be 6 blocks.
	if cache.nextBlock != 289466 {
		t.Fatal("unexpected nextBlock height")
	}
	// The hash of the top block must be restored from disk so that a reorg
	// that occurred while the server was down can be detected (the first
	// block ingested after a restart must connect to the cache tip).
	if cache.latestHash == hash32.Nil {
		t.Fatal("latestHash not initialized after restart")
	}
	if cache.latestHash != hash32.FromSlice(compacts[5].Hash) {
		t.Fatal("unexpected latestHash after restart")
	}
	if cache.HashMatch(hash32.FromSlice(compacts[4].Hash)) {
		t.Fatal("HashMatch should reject a non-connecting block after restart")
	}
	if !cache.HashMatch(hash32.FromSlice(compacts[5].Hash)) {
		t.Fatal("HashMatch should accept a block connecting to the cache tip")
	}
	reorgCache(t)

	// Reorg to before the first block moves back to only the first block
	cache.Reorg(289459)
	if cache.latestHash != hash32.Nil {
		t.Fatal("unexpected latestHash, should be nil")
	}
	if cache.nextBlock != 289460 {
		t.Fatal("unexpected nextBlock: ", cache.nextBlock)
	}

	// Clean up the test files.
	cache.Close()
	os.RemoveAll(unitTestPath)
}

func reorgCache(t *testing.T) {
	// Simulate a reorg by adding a block whose height is lower than the latest;
	// we're replacing the second block, so there should be only two blocks.
	cache.Reorg(289461)
	err := cache.Add(289461, compacts[1])
	if err != nil {
		t.Fatal(err)
	}
	if cache.firstBlock != 289460 {
		t.Fatal("unexpected firstBlock height")
	}
	if cache.nextBlock != 289462 {
		t.Fatal("unexpected nextBlock height")
	}
	if len(cache.starts) != 3 {
		t.Fatal("unexpected len(cache.starts)")
	}

	// some "black-box" tests (using exported interfaces)
	if cache.GetLatestHeight() != 289461 {
		t.Fatal("unexpected GetLatestHeight")
	}
	if int(cache.Get(289461).Height) != 289461 {
		t.Fatal("unexpected block contents")
	}

	// Make sure we can go forward from here
	err = cache.Add(289462, compacts[2])
	if err != nil {
		t.Fatal(err)
	}
	if cache.firstBlock != 289460 {
		t.Fatal("unexpected firstBlock height")
	}
	if cache.nextBlock != 289463 {
		t.Fatal("unexpected nextBlock height")
	}
	if len(cache.starts) != 4 {
		t.Fatal("unexpected len(cache.starts)")
	}

	if cache.GetLatestHeight() != 289462 {
		t.Fatal("unexpected GetLatestHeight")
	}
	if int(cache.Get(289462).Height) != 289462 {
		t.Fatal("unexpected block contents")
	}
}

// Whatever the state of the cache, add 6 blocks starting at the
// pretend Sapling height, 289460 (this could cause a reorg).
func fillCache(t *testing.T) {
	next := 289460
	cache.Reorg(next)
	for i, compact := range compacts {
		err := cache.Add(next, compact)
		if err != nil {
			t.Fatal(err)
		}
		next++

		// some "white-box" checks
		if cache.firstBlock != 289460 {
			t.Fatal("unexpected firstBlock height")
		}
		if cache.nextBlock != 289460+i+1 {
			t.Fatal("unexpected nextBlock height")
		}
		if len(cache.starts) != i+2 {
			t.Fatal("unexpected len(cache.starts)")
		}

		// some "black-box" tests (using exported interfaces)
		if cache.GetLatestHeight() != 289460+i {
			t.Fatal("unexpected GetLatestHeight")
		}
		b := cache.Get(289460 + i)
		if b == nil {
			t.Fatal("unexpected Get failure")
		}
		if int(b.Height) != 289460+i {
			t.Fatal("unexpected block contents")
		}
	}
}

// pqCoinbaseBlock encodes a block with a 141-byte header (version 4, an
// empty Equihash solution) and one v7 coinbase at height that pays
// pqOutputs PQ outputs of value 400 + j.
func pqCoinbaseBlock(height uint32, pqOutputs int) []byte {
	transparent := []byte{0x00, 0x00, 0x00, byte(pqOutputs)} // no inputs or legacy outputs
	for j := 0; j < pqOutputs; j++ {
		transparent = binary.LittleEndian.AppendUint64(transparent, uint64(400+j))
		transparent = append(transparent, 0x00, 0x01) // format 0, scheme 1
		transparent = append(transparent, bytes.Repeat([]byte{byte(0x11 + j)}, 32)...)
	}
	coinbase := binary.LittleEndian.AppendUint32(nil, height)
	coinbase = binary.LittleEndian.AppendUint64(coinbase, 156_250_000)
	coinbase = append(coinbase, 0x00, 0x00, 0x00) // lockbox deposits, coinbaseData, miner signals
	tx := []byte{
		0x07, 0x00, 0x00, 0x80, // fOverwintered | version 7
		0x20, 0xa3, 0x87, 0x87, // nVersionGroupId 0x8787A320
		0xfe, 0xff, 0xff, 0xff, // nConsensusBranchId
		0x64, 0x00, 0x00, 0x00, // nExpiryHeight
		0x00, // mValuePoolDeltas
	}
	if pqOutputs == 0 {
		// ZIP 248 omits an empty transparent bundle.
		tx = append(tx, 0x01)
	} else {
		tx = append(tx, 0x02)
		tx = append(append(tx, 0x00, 0x00, byte(len(transparent))), transparent...)
	}
	tx = append(append(tx, 0x01, 0x00, byte(len(coinbase))), coinbase...)
	tx = append(tx, 0x00) // mAuthBundles
	header := make([]byte, 141)
	header[0] = 0x04
	return append(append(header, 0x01), tx...)
}

// The cache is transparent, so Get(h) must equal the running build's
// projection of the node's block h. A cache that an older build wrote holds
// compact blocks without PqVout (the build of zcash/lightwalletd#648 used the
// same file layout and no PQ fields); the current build must derive the PQ
// outputs again or refetch, never serve the stale entry.
func TestCacheDoesNotServeAnOlderProjection(t *testing.T) {
	defer resetGlobals()
	const chain = "regtest"
	raw := map[int][]byte{0: pqCoinbaseBlock(0, 0), 1: pqCoinbaseBlock(1, 2)}
	RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getblock" || len(params) != 2 {
			return nil, fmt.Errorf("unexpected request %s %s", method, params)
		}
		var id string
		if err := json.Unmarshal(params[0], &id); err != nil {
			return nil, err
		}
		if string(params[1]) == "1" {
			var height int
			if _, err := fmt.Sscan(id, &height); err != nil || raw[height] == nil {
				return nil, fmt.Errorf("-8: no block %q", id)
			}
			return json.Marshal(map[string]any{
				"hash": fmt.Sprintf("%064x", height+1),
				"tx":   []string{fmt.Sprintf("%064x", 0xab00+height)},
			})
		}
		var height int
		if _, err := fmt.Sscanf(id, "%x", &height); err != nil || raw[height-1] == nil {
			return nil, fmt.Errorf("no block hash %q", id)
		}
		return json.Marshal(hex.EncodeToString(raw[height-1]))
	}
	fresh := map[int]*walletrpc.CompactBlock{}
	for height := range raw {
		b, err := getBlockFromRPC(context.Background(), height)
		if err != nil || b == nil {
			t.Fatalf("height %d: %v", height, err)
		}
		fresh[height] = b
	}
	if n := len(fresh[1].Vtx[0].PqVout); n != 2 {
		t.Fatalf("the running build projects %d PQ outputs at height 1, want 2", n)
	}

	// Write the cache files as the older build did: the same layout, and
	// compact blocks without PQ fields.
	writeCache := func(dir string, blocks map[int]*walletrpc.CompactBlock) {
		t.Helper()
		lengthsName, blocksName := DbFileNames(dir, chain)
		if err := os.MkdirAll(filepath.Dir(lengthsName), 0o755); err != nil {
			t.Fatal(err)
		}
		var lengths, data []byte
		for height := 0; height < len(blocks); height++ {
			b, err := proto.Marshal(blocks[height])
			if err != nil {
				t.Fatal(err)
			}
			lengths = binary.LittleEndian.AppendUint32(lengths, uint32(len(b)))
			data = append(append(data, checksum(height, b)...), b...)
		}
		if err := os.WriteFile(lengthsName, lengths, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blocksName, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stale := map[int]*walletrpc.CompactBlock{}
	for height, b := range fresh {
		old := proto.Clone(b).(*walletrpc.CompactBlock)
		for _, tx := range old.Vtx {
			tx.PqVin, tx.PqVout = nil, nil
		}
		stale[height] = old
	}

	for _, tc := range []struct {
		name   string
		blocks map[int]*walletrpc.CompactBlock
	}{
		// Paired control: a cache in the current projection is served as is.
		{"current cache", fresh},
		{"older build's cache", stale},
	} {
		dir := t.TempDir()
		writeCache(dir, tc.blocks)
		c := NewBlockCache(dir, chain, 0, -1)
		for height, want := range fresh {
			got, err := GetBlock(context.Background(), c, height)
			if err != nil {
				t.Errorf("%s, height %d: %v", tc.name, height, err)
				continue
			}
			if !proto.Equal(got, want) {
				t.Errorf("%s, height %d: served %d PQ outputs, the node's block projects to %d",
					tc.name, height, len(got.Vtx[0].PqVout), len(want.Vtx[0].PqVout))
			}
		}
		c.Close()
	}
}

func TestCachePreservesCurrentVersionAcrossRestart(t *testing.T) {
	defer resetGlobals()
	const chain = "regtest"
	blocks := make([]*walletrpc.CompactBlock, 2)
	for height := 0; height < len(blocks); height++ {
		raw := pqCoinbaseBlock(uint32(height), height*2)
		blk := parser.NewBlock()
		if _, err := blk.ParseFromSlice(raw); err != nil {
			t.Fatalf("parse block %d: %v", height, err)
		}
		blocks[height] = blk.ToCompact()
	}

	dir := t.TempDir()
	c := NewBlockCache(dir, chain, 0, -1)
	for height, blk := range blocks {
		if err := c.Add(height, blk); err != nil {
			c.Close()
			t.Fatalf("Add(%d): %v", height, err)
		}
	}
	c.Close()

	// A cache stamped with the current format version must serve blocks from
	// disk on restart without rebuilding or querying the node.
	RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		t.Fatal("unexpected node RPC on current-version cache restart")
		return nil, nil
	}
	reopened := NewBlockCache(dir, chain, 0, -1)
	defer reopened.Close()
	for height, want := range blocks {
		got, err := GetBlock(context.Background(), reopened, height)
		if err != nil {
			t.Fatalf("GetBlock(%d): %v", height, err)
		}
		if !proto.Equal(got, want) {
			t.Fatalf("restarted block %d mismatch: got %v, want %v", height, got, want)
		}
	}
}

// writeLegacyCache writes count blocks starting at first in the on-disk
// layout, without a version file, as a build before cache format 2 did.
func writeLegacyCache(t *testing.T, dir, chain string, first, count int) {
	t.Helper()
	lengthsName, blocksName := DbFileNames(dir, chain)
	if err := os.MkdirAll(filepath.Dir(lengthsName), 0o755); err != nil {
		t.Fatal(err)
	}
	var lengths, data []byte
	for height := first; height < first+count; height++ {
		blk := &walletrpc.CompactBlock{
			Height:   uint64(height),
			Hash:     bytes.Repeat([]byte{byte(height)}, 32),
			PrevHash: bytes.Repeat([]byte{byte(height - 1)}, 32),
			Header:   make([]byte, 80),
		}
		b, err := proto.Marshal(blk)
		if err != nil {
			t.Fatal(err)
		}
		lengths = binary.LittleEndian.AppendUint32(lengths, uint32(len(b)))
		data = append(append(data, checksum(height, b)...), b...)
	}
	if err := os.WriteFile(lengthsName, lengths, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blocksName, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyCacheKeepsBlocksBelowNU8(t *testing.T) {
	defer resetGlobals()
	for _, tc := range []struct {
		name, chain    string
		first, count   int
		version        string // "" means no version file
		wantNext       int
		wantFirstBlock bool
	}{
		// Mainnet below NU8: nothing can be stale, keep every block.
		{"mainnet below NU8", "main", 3684990, 10, "", 3685000, true},
		// Testnet across NU8: keep the prefix, drop NU8 blocks onward.
		{"testnet across NU8", "test", 4725990, 20, "", 4726000, true},
		// Entirely at or above NU8: nothing to keep.
		{"testnet above NU8", "test", 4726000, 5, "", 4726000, false},
		// An unknown format is not a legacy cache: rebuild it.
		{"unknown version", "main", 3684990, 10, "9", 0, false},
		// No legacy height for this chain: rebuild it.
		{"regtest", "regtest", 0, 10, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeLegacyCache(t, dir, tc.chain, tc.first, tc.count)
			if tc.version != "" {
				if err := os.WriteFile(DbVersionFileName(dir, tc.chain), []byte(tc.version+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			c := NewBlockCache(dir, tc.chain, tc.first, -1)
			next := c.GetNextHeight()
			kept := c.Get(tc.first) != nil
			c.Close()
			if tc.wantNext != 0 && next != tc.wantNext {
				t.Fatalf("next height %d, want %d", next, tc.wantNext)
			}
			if kept != tc.wantFirstBlock {
				t.Fatalf("first block kept = %v, want %v", kept, tc.wantFirstBlock)
			}
			v, err := os.ReadFile(DbVersionFileName(dir, tc.chain))
			if err != nil || string(bytes.TrimSpace(v)) != cacheFormatVersion {
				t.Fatalf("version file %q, %v", v, err)
			}
			// The files must be truncated on disk, not just in memory, so a
			// restart neither rewinds again nor serves a dropped block.
			lengthsName, _ := DbFileNames(dir, tc.chain)
			fi, err := os.Stat(lengthsName)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantNext != 0 {
				if want := int64(4 * (tc.wantNext - tc.first)); fi.Size() != want {
					t.Fatalf("lengths file %d bytes, want %d", fi.Size(), want)
				}
			}
			re := NewBlockCache(dir, tc.chain, tc.first, -1)
			defer re.Close()
			if tc.wantNext != 0 && re.GetNextHeight() != tc.wantNext {
				t.Fatalf("after restart next height %d, want %d", re.GetNextHeight(), tc.wantNext)
			}
			// Atomic version write must not leave stray temp files in the cache directory.
			entries, err := os.ReadDir(filepath.Join(dir, tc.chain))
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), ".version-") {
					t.Fatalf("stray temp version file left behind: %s", e.Name())
				}
			}
		})
	}
}
