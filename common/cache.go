// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

// Package common contains utilities that are shared by other packages.
package common

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/protobuf/proto"
)

// cacheFormatVersion identifies the compact block projection stored in the
// on-disk block cache so upgrades with new compact fields rebuild stale caches.
const cacheFormatVersion = "2"

// legacyCacheValidBelow maps a chain to the NU8 activation height, the first
// height whose compact block can differ between cache format 1 and format 2
// (format 2 adds the PQ transparent fields, which are empty before v7
// transactions). Chains not listed are rebuilt from scratch.
var legacyCacheValidBelow = map[string]int{
	"main": 3685000,
	"test": 4726000,
}

// BlockCache contains a consecutive set of recent compact blocks in marshalled form.
type BlockCache struct {
	lengthsName, blocksName string // pathnames
	lengthsFile, blocksFile *os.File
	starts                  []int64  // Starting offset of each block within blocksFile
	firstBlock              int      // height of the first block in the cache (usually Sapling activation)
	nextBlock               int      // height of the first block not in the cache
	latestHash              hash32.T // hash of the most recent (highest height) block, for detecting reorgs.
	mutex                   sync.RWMutex
}

// GetNextHeight returns the height of the lowest unobtained block.
func (c *BlockCache) GetNextHeight() int {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.nextBlock
}

// GetFirstHeight returns the height of the lowest block (usually Sapling activation).
func (c *BlockCache) GetFirstHeight() int {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.firstBlock
}

// GetLatestHash returns the hash (block ID) of the most recent (highest) known block.
func (c *BlockCache) GetLatestHash() hash32.T {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.latestHash
}

// HashMatch indicates if the given prev-hash matches the most recent block's hash
// so reorgs can be detected.
func (c *BlockCache) HashMatch(prevhash hash32.T) bool {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	return c.latestHash == hash32.Nil || c.latestHash == prevhash
}

// Reset the database files to the empty state.
// Caller should hold c.mutex.Lock().
func (c *BlockCache) clearDbFiles() {
	if err := c.lengthsFile.Truncate(0); err != nil {
		Log.Fatal("truncate lengths file failed: ", err)
	}
	if err := c.blocksFile.Truncate(0); err != nil {
		Log.Fatal("truncate blocks file failed: ", err)
	}
	c.Sync()
	c.starts = c.starts[:1]
	c.nextBlock = 0
	c.latestHash = hash32.Nil
}

// Caller should hold c.mutex.Lock().
func (c *BlockCache) recoverFromCorruption() {
	Log.Warning("CORRUPTION detected in db blocks-cache files, redownloading")
	c.clearDbFiles()
}

// not including the checksum
func (c *BlockCache) blockLength(height int) int {
	index := height - c.firstBlock
	return int(c.starts[index+1] - c.starts[index] - 8)
}

// Calculate the 8-byte checksum that precedes each block in the blocks file.
func checksum(height int, b []byte) []byte {
	h := make([]byte, 8)
	binary.LittleEndian.PutUint64(h, uint64(height))
	cs := fnv.New64a()
	cs.Write(h)
	cs.Write(b)
	return cs.Sum(nil)
}

// Caller should hold (at least) c.mutex.RLock().
func (c *BlockCache) readBlock(height int) *walletrpc.CompactBlock {
	blockLen := c.blockLength(height)
	b := make([]byte, blockLen+8)
	offset := c.starts[height-c.firstBlock]
	n, err := c.blocksFile.ReadAt(b, offset)
	if err != nil || n != len(b) {
		Log.Warning("blocks read offset: ", offset, " failed: ", n, err)
		return nil
	}
	diskcs := b[:8]
	b = b[8 : blockLen+8]
	if !bytes.Equal(checksum(height, b), diskcs) {
		Log.Warning("bad block checksum at height: ", height, " offset: ", offset)
		return nil
	}
	block := &walletrpc.CompactBlock{}
	err = proto.Unmarshal(b, block)
	if err != nil {
		// Could be file corruption.
		Log.Warning("blocks unmarshal at offset: ", offset, " failed: ", err)
		return nil
	}
	if int(block.Height) != height {
		// Could be file corruption.
		Log.Warning("block unexpected height at height ", height, " offset: ", offset)
		return nil
	}
	return block
}

// Caller should hold c.mutex.Lock() (unless being called from startServer()/NewBlockCache()
// during startup, when the server is single-threaded).
func (c *BlockCache) setLatestHash() {
	c.latestHash = hash32.Nil
	// There is at least one block; get the last block's hash
	if c.nextBlock > c.firstBlock {
		// At least one block remains; get the last block's hash
		block := c.readBlock(c.nextBlock - 1)
		if block == nil {
			c.recoverFromCorruption()
			return
		}
		latestHash, err := hash32.FromSlice(block.Hash)
		if err != nil {
			Log.Warning("bad block hash at height: ", c.nextBlock-1, ": ", err)
			c.recoverFromCorruption()
			return
		}
		c.latestHash = latestHash
	}
}

// Reset is used only for darkside testing.
func (c *BlockCache) Reset(startHeight int) {
	c.clearDbFiles() // empty the cache
	c.firstBlock = startHeight
	c.nextBlock = startHeight
}

// NewBlockCache returns an instance of a block cache object.
// (No locking here, we assume this is single-threaded.)
// syncFromHeight < 0 means latest (tip) height.
func NewBlockCache(dbPath string, chainName string, startHeight int, syncFromHeight int) *BlockCache {
	c := &BlockCache{}
	c.firstBlock = startHeight
	c.nextBlock = startHeight
	c.lengthsName, c.blocksName = DbFileNames(dbPath, chainName)
	var err error
	if err := os.MkdirAll(filepath.Join(dbPath, chainName), 0755); err != nil {
		Log.Fatal("mkdir ", dbPath, " failed: ", err)
	}
	c.blocksFile, err = os.OpenFile(c.blocksName, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		Log.Fatal("open ", c.blocksName, " failed: ", err)
	}
	c.lengthsFile, err = os.OpenFile(c.lengthsName, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0644)
	if err != nil {
		Log.Fatal("open ", c.lengthsName, " failed: ", err)
	}
	c.starts = []int64{0}
	lengths, err := os.ReadFile(c.lengthsName)
	if err != nil {
		Log.Fatal("read ", c.lengthsName, " failed: ", err)
	}
	versionPath := DbVersionFileName(dbPath, chainName)
	verBytes, verErr := os.ReadFile(versionPath)
	versionMatches := verErr == nil && strings.TrimSpace(string(verBytes)) == cacheFormatVersion
	// A cache with no version file was written by a build before format 2.
	// Those builds stored the same bytes for every block below the first
	// height that can carry PQ data, so keep that prefix and rewind to it
	// instead of re-downloading the whole chain.
	rewindTo := -1
	if len(lengths) > 0 && !versionMatches {
		if h, ok := legacyCacheValidBelow[chainName]; ok && os.IsNotExist(verErr) && h > startHeight {
			rewindTo = h
			Log.Warning("block cache has no format version, keeping blocks below ", h)
		} else {
			Log.Warning("block cache format version mismatch, recreating the cache")
			c.clearDbFiles()
			c.nextBlock = startHeight
			lengths = nil
		}
	}
	// 4 bytes per lengths[] value (block length)
	discarded := false
	if syncFromHeight >= 0 {
		if syncFromHeight < startHeight {
			syncFromHeight = startHeight
		}
		if (syncFromHeight-startHeight)*4 < len(lengths) {
			// discard the entries at and beyond (newer than) the specified height
			lengths = lengths[:(syncFromHeight-startHeight)*4]
			discarded = true
		}
	}

	// The last entry in starts[] is where to write the next block.
	var offset int64
	nBlocks := len(lengths) / 4
	Log.Info("Reading ", nBlocks, " blocks from the cache ...")
	for i := 0; i < nBlocks; i++ {
		if len(lengths[:4]) < 4 {
			Log.Warning("lengths file has a partial entry")
			c.recoverFromCorruption()
			break
		}
		length := binary.LittleEndian.Uint32(lengths[i*4 : (i+1)*4])
		if length < 74 || length > 4*1000*1000 {
			Log.Warning("lengths file has impossible value ", length)
			c.recoverFromCorruption()
			break
		}
		offset += int64(length) + 8
		c.starts = append(c.starts, offset)

		// After the changes that store transparent transaction data, the cache
		// starts at block height zero, not the Sapling activation height.
		// If the first block does not deserialize (the checksum depends on height),
		// we're probably running on an old data (cache) directory, so we must
		// rebuild the cache.
		if i == 0 && chainName != "unittestnet" {
			block := c.readBlock(c.nextBlock)
			if block == nil {
				Log.Warning("first block is incorrect, likely upgrading, recreating the cache")
				Log.Warning("  this will take a few hours but the server is available immediately")
				c.clearDbFiles()
				break
			}
		}
		c.nextBlock++
	}
	// Remove the discarded blocks from disk, or new blocks are appended after them.
	if discarded && c.nextBlock-c.firstBlock == nBlocks {
		if err := c.lengthsFile.Truncate(int64(4 * nBlocks)); err != nil {
			Log.Fatal("truncate lengths file failed: ", err)
		}
		if err := c.blocksFile.Truncate(c.starts[nBlocks]); err != nil {
			Log.Fatal("truncate blocks file failed: ", err)
		}
		c.Sync()
	}
	if rewindTo >= 0 && c.nextBlock > rewindTo {
		Log.Warning("rewinding the block cache from ", c.nextBlock, " to ", rewindTo)
		c.Reorg(rewindTo)
	}
	// Stamp the version only once the cache holds nothing in an older
	// projection, so a crash before this point retries the upgrade.
	if !versionMatches {
		c.Sync()
		if err := writeVersionFile(versionPath, []byte(cacheFormatVersion+"\n")); err != nil {
			Log.Fatal("write ", versionPath, " failed: ", err)
		}
	}
	Log.Info("Done reading ", c.nextBlock-c.firstBlock, " blocks from disk cache")

	// Initialize latestHash from the last block on disk so that the first
	// block ingested after a restart is checked against the cache tip.
	// Otherwise, a reorg that occurred while the server was down would go
	// undetected, permanently leaving orphan blocks in the cache.
	c.setLatestHash()
	return c
}

func DbFileNames(dbPath string, chainName string) (string, string) {
	return filepath.Join(dbPath, chainName, "lengths"),
		filepath.Join(dbPath, chainName, "blocks")
}

// DbVersionFileName returns the path to the format version file for chainName's
// block cache.
func DbVersionFileName(dbPath string, chainName string) string {
	return filepath.Join(dbPath, chainName, "version")
}

// writeVersionFile writes content to path via a temp file in the same
// directory, syncs it, and renames it into place so a crash mid-write cannot
// leave an empty version file behind.
func writeVersionFile(path string, content []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".version-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Add adds the given block to the cache at the given height, returning true
// if a reorg was detected.
func (c *BlockCache) Add(height int, block *walletrpc.CompactBlock) error {
	// Invariant: m[firstBlock..nextBlock) are valid.
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if height > c.nextBlock {
		// Cache has been reset (for example, checksum error)
		return nil
	}
	if height < c.firstBlock {
		// Should never try to add a block before Sapling activation height
		Log.Fatal("cache.Add height below Sapling: ", height)
		return nil
	}
	if height < c.nextBlock {
		// Should never try to "backup" (call Reorg() instead).
		Log.Fatal("cache.Add height going backwards: ", height)
		return nil
	}
	bheight := int(block.Height)

	if bheight != height {
		// This could only happen if zcashd returned the wrong
		// block (not the height we requested).
		Log.Fatal("cache.Add wrong height: ", bheight, " expecting: ", height)
		return nil
	}

	// Check this before writing anything to the db files.
	latestHash, err := hash32.FromSlice(block.Hash)
	if err != nil {
		return fmt.Errorf("bad block hash at height %d: %w", height, err)
	}

	// Add the new block and its length to the db files.
	data, err := proto.Marshal(block)
	if err != nil {
		return err
	}
	b := append(checksum(height, data), data...)
	n, err := c.blocksFile.Write(b)
	if err != nil {
		Log.Fatal("blocks write failed: ", err)
	}
	if n != len(b) {
		Log.Fatal("blocks write incorrect length: expected: ", len(b), "written: ", n)
	}
	b = make([]byte, 4)
	binary.LittleEndian.PutUint32(b, uint32(len(data)))
	n, err = c.lengthsFile.Write(b)
	if err != nil {
		Log.Fatal("lengths write failed: ", err)
	}
	if n != len(b) {
		Log.Fatal("lengths write incorrect length: expected: ", len(b), "written: ", n)
	}

	// update the in-memory variables
	offset := c.starts[len(c.starts)-1]
	c.starts = append(c.starts, offset+int64(len(data)+8))

	c.latestHash = latestHash
	c.nextBlock++
	// Invariant: m[firstBlock..nextBlock) are valid.
	return nil
}

// Reorg resets nextBlock (the block that should be Add()ed next)
// downward to the given height.
func (c *BlockCache) Reorg(height int) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	// Allow the caller not to have to worry about Sapling start height.
	if height < c.firstBlock {
		height = c.firstBlock
	}
	if height >= c.nextBlock {
		// Timing window, ignore this request
		return
	}
	// Remove the end of the cache.
	c.nextBlock = height
	newCacheLen := height - c.firstBlock
	c.starts = c.starts[:newCacheLen+1]

	if err := c.lengthsFile.Truncate(int64(4 * newCacheLen)); err != nil {
		Log.Fatal("truncate failed: ", err)
	}
	if err := c.blocksFile.Truncate(c.starts[newCacheLen]); err != nil {
		Log.Fatal("truncate failed: ", err)
	}
	c.setLatestHash()
}

// recoverIfStillCorrupt clears the cache only if the failed height is still
// present and unreadable after this goroutine obtains the write lock.
func (c *BlockCache) recoverIfStillCorrupt(height int) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if height >= c.firstBlock && height < c.nextBlock && c.readBlock(height) == nil {
		c.recoverFromCorruption()
	}
}

// Get returns the compact block at the requested height if it's
// in the cache, else nil.
func (c *BlockCache) Get(height int) *walletrpc.CompactBlock {
	c.mutex.RLock()
	defer c.mutex.RUnlock()

	if height < c.firstBlock || height >= c.nextBlock {
		return nil
	}
	block := c.readBlock(height)
	if block == nil {
		go c.recoverIfStillCorrupt(height)
		return nil
	}
	return block
}

// GetLatestHeight returns the height of the most recent block, or -1
// if the cache is empty.
func (c *BlockCache) GetLatestHeight() int {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	if c.firstBlock == c.nextBlock {
		return -1
	}
	return c.nextBlock - 1
}

// Sync ensures that the db files are flushed to disk, can be called unnecessarily.
func (c *BlockCache) Sync() {
	if err := c.lengthsFile.Sync(); err != nil {
		Log.Fatal("sync ", c.lengthsName, " failed: ", err)
	}
	if err := c.blocksFile.Sync(); err != nil {
		Log.Fatal("sync ", c.blocksName, " failed: ", err)
	}
}

// Close is Currently used only for testing.
func (c *BlockCache) Close() {
	// Some operating system require you to close files before you can remove them.
	if c.lengthsFile != nil {
		c.lengthsFile.Close()
		c.lengthsFile = nil
	}
	if c.blocksFile != nil {
		c.blocksFile.Close()
		c.blocksFile = nil
	}
}
