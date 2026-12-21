// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package common

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/pqaddress"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const defaultPQCommonSeed int64 = 0x50515f636f6d03

func pqCommonCases(t *testing.T, defaultN int) int {
	t.Helper()
	if raw := os.Getenv("PROPTEST_CASES"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			t.Fatalf("invalid PROPTEST_CASES=%q", raw)
		}
		return n
	}
	return defaultN
}

func pqCommonSeed(t *testing.T, salt int64) (int64, int64) {
	t.Helper()
	base := defaultPQCommonSeed
	if raw := os.Getenv("PROPTEST_SEED"); raw != "" {
		s, err := strconv.ParseInt(raw, 0, 64)
		if err != nil {
			t.Fatalf("invalid PROPTEST_SEED=%q: %v", raw, err)
		}
		base = s
	}
	return base, base ^ salt
}

func makeSyntheticBlock(height int, forkTag byte, prevHash []byte) *walletrpc.CompactBlock {
	h := make([]byte, 32)
	h[0] = forkTag
	h[1] = byte(height)
	h[2] = byte(height >> 8)
	if len(prevHash) == 0 {
		prevHash = make([]byte, 32)
	}
	return &walletrpc.CompactBlock{
		Height:   uint64(height),
		Hash:     h,
		PrevHash: append([]byte(nil), prevHash...),
		Time:     uint32(1_700_000_000 + height),
		Header:   bytes.Repeat([]byte{forkTag}, 80),
	}
}

func expectedPoolFilteredTx(tx *walletrpc.CompactTx, pools []walletrpc.PoolType) *walletrpc.CompactTx {
	want := &walletrpc.CompactTx{
		Index: tx.Index,
		Txid:  tx.Txid,
		Fee:   tx.Fee,
	}
	if slices.Contains(pools, walletrpc.PoolType_TRANSPARENT) {
		want.Vin, want.Vout = tx.Vin, tx.Vout
	}
	if slices.Contains(pools, walletrpc.PoolType_SAPLING) {
		want.Spends, want.Outputs = tx.Spends, tx.Outputs
	}
	if slices.Contains(pools, walletrpc.PoolType_ORCHARD) {
		want.Actions = tx.Actions
	}
	if slices.Contains(pools, walletrpc.PoolType_IRONWOOD) {
		want.IronwoodActions = tx.IronwoodActions
	}
	if slices.Contains(pools, walletrpc.PoolType_PQ_TRANSPARENT) {
		want.PqVin, want.PqVout = tx.PqVin, tx.PqVout
	}
	if len(want.Vin) == 0 && len(want.Vout) == 0 &&
		len(want.Spends) == 0 && len(want.Outputs) == 0 &&
		len(want.Actions) == 0 && len(want.IronwoodActions) == 0 &&
		len(want.PqVin) == 0 && len(want.PqVout) == 0 {
		return nil
	}
	return want
}

func checkPoolFilterOracle(
	tx *walletrpc.CompactTx,
	pools []walletrpc.PoolType,
	forceLeakUnrequested bool,
) error {
	canon := CanonicalPoolTypes(pools)
	want := expectedPoolFilteredTx(tx, canon)
	gotDirect := FilterTxPool(tx, pools)
	gotCanon := FilterTxPool(tx, canon)

	if forceLeakUnrequested && gotDirect != nil {
		gotDirect = &walletrpc.CompactTx{
			Index:           gotDirect.Index,
			Txid:            gotDirect.Txid,
			Fee:             gotDirect.Fee,
			Outputs:         tx.Outputs,
			Spends:          tx.Spends,
			Actions:         tx.Actions,
			IronwoodActions: tx.IronwoodActions,
			Vin:             tx.Vin,
			Vout:            tx.Vout,
			PqVin:           tx.PqVin,
			PqVout:          tx.PqVout,
		}
	}
	if !proto.Equal(gotDirect, want) {
		return fmt.Errorf("FilterTxPool(pools=%v) mismatch:\ngot:  %v\nwant: %v", pools, gotDirect, want)
	}
	if !proto.Equal(gotCanon, want) {
		return fmt.Errorf("FilterTxPool(canon=%v) mismatch:\ngot:  %v\nwant: %v", canon, gotCanon, want)
	}
	return nil
}

func checkReorgOracle(
	cache *BlockCache,
	tipBeforeFork, forkHeight, newLen int,
) error {
	startHeight := cache.GetFirstHeight()
	newTip := forkHeight + newLen - 1

	for h := startHeight; h < forkHeight; h++ {
		if cb := cache.Get(h); cb == nil || !bytes.Equal(cb.Header, bytes.Repeat([]byte{0x01}, 80)) {
			return fmt.Errorf("pre-fork block %d damaged after reorg", h)
		}
	}
	if cache.GetLatestHeight() != newTip {
		return fmt.Errorf("latest height=%d, want %d", cache.GetLatestHeight(), newTip)
	}
	for h := forkHeight; h <= newTip; h++ {
		cb := cache.Get(h)
		if cb == nil || !bytes.Equal(cb.Header, bytes.Repeat([]byte{0x02}, 80)) {
			return fmt.Errorf("new-fork block %d missing or still old fork", h)
		}
		if prev := cache.Get(h - 1); prev != nil && !bytes.Equal(cb.PrevHash, prev.Hash) {
			return fmt.Errorf("hash linkage broken at height %d", h)
		}
	}
	for h := newTip + 1; h <= tipBeforeFork; h++ {
		if staleBlock := cache.Get(h); staleBlock != nil {
			return fmt.Errorf("orphaned block %d still present in cache", h)
		}
	}
	return nil
}

func TestPropPQSupportAndChainNaming(t *testing.T) {
	testT = t
	defer resetGlobals()

	baseSeed, seed := pqCommonSeed(t, 1)
	rng := rand.New(rand.NewSource(seed))
	cases := pqCommonCases(t, 64)
	chains := []struct {
		name    string
		wantHRP string
	}{
		{"main", pqaddress.HRPMainnet},
		{"regtest", pqaddress.HRPRegtest},
		{"test", pqaddress.HRPTestnet},
		{"signet", pqaddress.HRPTestnet},
	}

	for iter := 0; iter < cases; iter++ {
		c := chains[iter%len(chains)]
		mode := rng.Intn(3) // 0=accept probe, 1=rpc error, 2=transport error
		var seenAddrs []string
		var probeErr error
		RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			if method != "getaddressbalance" && method != "getaddresstxids" && method != "getaddressutxos" {
				err := fmt.Errorf("unexpected method %s", method)
				if probeErr == nil {
					probeErr = err
				}
				return nil, err
			}
			var req ZcashdRpcRequestGetaddressbalance
			if err := json.Unmarshal(params[0], &req); err != nil {
				if probeErr == nil {
					probeErr = err
				}
				return nil, err
			}
			if len(req.Addresses) != 1 {
				err := fmt.Errorf("expected single probe address, got %v", req.Addresses)
				if probeErr == nil {
					probeErr = err
				}
				return nil, err
			}
			addr := req.Addresses[0]
			seenAddrs = append(seenAddrs, addr)
			hrp, lock, err := pqaddress.Decode(addr)
			if err != nil || hrp != c.wantHRP || lock.Format != 0 || lock.Scheme != 1 {
				pErr := fmt.Errorf("invalid probe address %q for chain %s (want hrp %q): err=%v", addr, c.name, c.wantHRP, err)
				if probeErr == nil {
					probeErr = pErr
				}
				return nil, pErr
			}
			switch mode {
			case 0:
				if method != "getaddressbalance" {
					return json.RawMessage(`[]`), nil
				}
				return json.RawMessage(`{"balance":0}`), nil
			case 1:
				return nil, &btcjson.RPCError{Code: btcjson.ErrRPCInvalidAddressOrKey, Message: "unsupported"}
			default:
				return nil, errors.New("connection refused")
			}
		}

		// Sentinel distinct from every valid chain HRP to verify fail-closed preservation on transport error.
		const sentinelHRP = "sentinel"
		sentinelSup := iter%2 == 0
		SetPQSupport(sentinelHRP, sentinelSup)
		err := ProbePQSupport(context.Background(), c.name)
		if probeErr != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d chain=%s: %v", baseSeed, iter, c.name, probeErr)
		}
		wantCalls := 1
		if mode == 0 {
			wantCalls = 3
		}
		if len(seenAddrs) != wantCalls {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d chain=%s: expected %d probes, got %d (%v)",
				baseSeed, iter, c.name, wantCalls, len(seenAddrs), seenAddrs)
		}
		gotHRP, gotSupported := PQSupport()

		switch mode {
		case 0:
			if err != nil || !gotSupported || gotHRP != c.wantHRP {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d chain=%s mode=0: err=%v hrp=%q sup=%v", baseSeed, iter, c.name, err, gotHRP, gotSupported)
			}
		case 1:
			if err != nil || gotSupported || gotHRP != c.wantHRP {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d chain=%s mode=1: err=%v hrp=%q sup=%v", baseSeed, iter, c.name, err, gotHRP, gotSupported)
			}
		default:
			if err == nil || gotSupported != sentinelSup || gotHRP != sentinelHRP {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d chain=%s mode=2: expected error preserving cached state (%q,%v), got err=%v hrp=%q sup=%v",
					baseSeed, iter, c.name, sentinelHRP, sentinelSup, err, gotHRP, gotSupported)
			}
		}
	}
}

func TestPropCanonicalPoolTypes(t *testing.T) {
	baseSeed, seed := pqCommonSeed(t, 2)
	rng := rand.New(rand.NewSource(seed))
	cases := pqCommonCases(t, 128)
	validPools := []walletrpc.PoolType{
		walletrpc.PoolType_TRANSPARENT,
		walletrpc.PoolType_SAPLING,
		walletrpc.PoolType_ORCHARD,
		walletrpc.PoolType_IRONWOOD,
		walletrpc.PoolType_PQ_TRANSPARENT,
	}

	fullTx := &walletrpc.CompactTx{
		Index:           1,
		Txid:            bytes.Repeat([]byte{0x42}, 32),
		Fee:             1000,
		Vin:             []*walletrpc.CompactTxIn{{PrevoutTxid: bytes.Repeat([]byte{1}, 32), PrevoutIndex: 0}},
		Vout:            []*walletrpc.TxOut{{Value: 100, ScriptPubKey: []byte{0x51}}},
		Spends:          []*walletrpc.CompactSaplingSpend{{Nf: bytes.Repeat([]byte{2}, 32)}},
		Outputs:         []*walletrpc.CompactSaplingOutput{{Cmu: bytes.Repeat([]byte{3}, 32), EphemeralKey: bytes.Repeat([]byte{4}, 32), Ciphertext: bytes.Repeat([]byte{5}, 52)}},
		Actions:         []*walletrpc.CompactOrchardAction{{Nullifier: bytes.Repeat([]byte{6}, 32), Cmx: bytes.Repeat([]byte{7}, 32), EphemeralKey: bytes.Repeat([]byte{8}, 32), Ciphertext: bytes.Repeat([]byte{9}, 52)}},
		IronwoodActions: []*walletrpc.CompactOrchardAction{{Nullifier: bytes.Repeat([]byte{10}, 32), Cmx: bytes.Repeat([]byte{11}, 32), EphemeralKey: bytes.Repeat([]byte{12}, 32), Ciphertext: bytes.Repeat([]byte{13}, 52)}},
		PqVin:           []*walletrpc.CompactTxIn{{PrevoutTxid: bytes.Repeat([]byte{14}, 32), PrevoutIndex: 2}},
		PqVout:          []*walletrpc.CompactPqTxOut{{Index: 1, Value: 500, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{15}, 32)}},
	}
	pqOnlyTx := &walletrpc.CompactTx{
		Index:  2,
		Txid:   bytes.Repeat([]byte{0x43}, 32),
		PqVin:  fullTx.PqVin,
		PqVout: fullTx.PqVout,
	}
	transOnlyTx := &walletrpc.CompactTx{
		Index: 3,
		Txid:  bytes.Repeat([]byte{0x44}, 32),
		Vin:   fullTx.Vin,
		Vout:  fullTx.Vout,
	}
	shieldOnlyTx := &walletrpc.CompactTx{
		Index:           4,
		Txid:            bytes.Repeat([]byte{0x45}, 32),
		Spends:          fullTx.Spends,
		Outputs:         fullTx.Outputs,
		Actions:         fullTx.Actions,
		IronwoodActions: fullTx.IronwoodActions,
	}
	fixtures := []*walletrpc.CompactTx{fullTx, pqOnlyTx, transOnlyTx, shieldOnlyTx}

	for iter := 0; iter < cases; iter++ {
		n := 1 + rng.Intn(12)
		pools := make([]walletrpc.PoolType, n)
		for i := range pools {
			pools[i] = validPools[rng.Intn(len(validPools))]
		}
		canon := CanonicalPoolTypes(pools)
		seen := map[walletrpc.PoolType]bool{}
		for _, p := range canon {
			if seen[p] {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: CanonicalPoolTypes returned duplicate %v in %v", baseSeed, iter, p, canon)
			}
			seen[p] = true
		}
		if !slices.Equal(CanonicalPoolTypes(canon), canon) {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: CanonicalPoolTypes not idempotent", baseSeed, iter)
		}
		tx := fixtures[iter%len(fixtures)]
		if err := checkPoolFilterOracle(tx, pools, false); err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d (fixture=%d): %v", baseSeed, iter, iter%len(fixtures), err)
		}
	}

	// Empty pool slice defaults to shielded pools only (strips transparent & PQ, retains shielded).
	defaultFiltered := filterBlockPool([]*walletrpc.CompactTx{fullTx}, nil)
	wantShieldedOnly := expectedPoolFilteredTx(fullTx, []walletrpc.PoolType{
		walletrpc.PoolType_SAPLING,
		walletrpc.PoolType_ORCHARD,
		walletrpc.PoolType_IRONWOOD,
	})
	if len(defaultFiltered) != 1 || !proto.Equal(defaultFiltered[0], wantShieldedOnly) {
		t.Fatalf("empty pool filter mismatch:\ngot:  %v\nwant: %v", defaultFiltered, wantShieldedOnly)
	}
}

func TestPropBlockCacheAndTreeStateReorg(t *testing.T) {
	testT = t
	defer resetGlobals()

	baseSeed, seed := pqCommonSeed(t, 3)
	rng := rand.New(rand.NewSource(seed))
	cases := pqCommonCases(t, 32)
	const startHeight = 100

	for iter := 0; iter < cases; iter++ {
		initialLen := 5 + rng.Intn(10)
		forkOffset := 1 + rng.Intn(initialLen-1)
		forkHeight := startHeight + forkOffset
		newLen := 1 + rng.Intn(6)

		dir := t.TempDir()
		cache := NewBlockCache(dir, "unittestnet", startHeight, -1)

		var prev []byte
		tipBeforeFork := startHeight + initialLen - 1
		for h := startHeight; h <= tipBeforeFork; h++ {
			blk := makeSyntheticBlock(h, 0x01, prev)
			if err := cache.Add(h, blk); err != nil {
				cache.Close()
				t.Fatalf("cache.Add(%d): %v", h, err)
			}
			prev = blk.Hash
		}

		// Roll back cache to forkHeight and replay replacement chain.
		cache.Reorg(forkHeight)
		prevFork := cache.Get(forkHeight - 1).Hash
		for off := 0; off < newLen; off++ {
			h := forkHeight + off
			blk := makeSyntheticBlock(h, 0x02, prevFork)
			if err := cache.Add(h, blk); err != nil {
				cache.Close()
				t.Fatalf("new fork cache.Add(%d): %v", h, err)
			}
			prevFork = blk.Hash
		}

		err := checkReorgOracle(cache, tipBeforeFork, forkHeight, newLen)
		cache.Close()
		if err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: %v", baseSeed, iter, err)
		}
	}
}

func TestNegPoolAndReorgControls(t *testing.T) {
	tx := &walletrpc.CompactTx{
		Index:  0,
		Txid:   bytes.Repeat([]byte{0x11}, 32),
		Spends: []*walletrpc.CompactSaplingSpend{{Nf: bytes.Repeat([]byte{0x33}, 32)}},
		Vout:   []*walletrpc.TxOut{{Value: 100, ScriptPubKey: []byte{0x51}}},
		PqVout: []*walletrpc.CompactPqTxOut{{Index: 1, Value: 200, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{0x22}, 32)}},
	}
	if err := checkPoolFilterOracle(tx, []walletrpc.PoolType{walletrpc.PoolType_SAPLING}, false); err != nil {
		t.Fatalf("baseline pool filter oracle unexpectedly failed: %v", err)
	}
	if err := checkPoolFilterOracle(tx, []walletrpc.PoolType{walletrpc.PoolType_SAPLING}, true); err == nil {
		t.Fatal("negative control expected leaked unrequested PQ/transparent pool check to fail")
	}

	dir := t.TempDir()
	cache := NewBlockCache(dir, "unittestnet", 10, -1)
	defer cache.Close()

	var prev []byte
	for h := 10; h <= 14; h++ {
		blk := makeSyntheticBlock(h, 0x01, prev)
		if err := cache.Add(h, blk); err != nil {
			t.Fatal(err)
		}
		prev = blk.Hash
	}
	// Fault injection: without reorging, oracle expecting a fork at height 12 must fail.
	if err := checkReorgOracle(cache, 14, 12, 1); err == nil {
		t.Fatal("negative control expected un-reorged cache to fail checkReorgOracle")
	}
	cache.Reorg(12)
	if err := cache.Add(12, makeSyntheticBlock(12, 0x02, cache.Get(11).Hash)); err != nil {
		t.Fatal(err)
	}
	if err := checkReorgOracle(cache, 14, 12, 1); err != nil {
		t.Fatalf("reorg oracle unexpectedly failed after cache.Reorg: %v", err)
	}
}

func TestCap4UnknownPoolTypeRejected(t *testing.T) {
	testT = t
	defer resetGlobals()

	dir := t.TempDir()
	cache := NewBlockCache(dir, "unittestnet", 1, -1)
	defer cache.Close()
	if err := cache.Add(1, makeSyntheticBlock(1, 0x01, nil)); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		pools []walletrpc.PoolType
	}{
		{name: "pool_type_invalid", pools: []walletrpc.PoolType{walletrpc.PoolType_POOL_TYPE_INVALID}},
		{name: "sapling_then_invalid", pools: []walletrpc.PoolType{walletrpc.PoolType_SAPLING, walletrpc.PoolType_POOL_TYPE_INVALID}},
		{name: "unknown_99", pools: []walletrpc.PoolType{walletrpc.PoolType(99)}},
		{name: "unknown_99_100", pools: []walletrpc.PoolType{walletrpc.PoolType(99), walletrpc.PoolType(100)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blockOut := make(chan *walletrpc.CompactBlock, 1)
			errOut := make(chan error, 1)
			GetBlockRange(context.Background(), cache, blockOut, errOut, &walletrpc.BlockRange{
				Start:     &walletrpc.BlockID{Height: 1},
				End:       &walletrpc.BlockID{Height: 1},
				PoolTypes: tc.pools,
			})
			err := <-errOut
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("pools=%v: expected codes.InvalidArgument, got err=%v (code=%v)", tc.pools, err, status.Code(err))
			}
		})
	}
}

func TestCap2GetBlockRangeRejectsPQTransparentWhenUnsupported(t *testing.T) {
	testT = t
	defer resetGlobals()

	dir := t.TempDir()
	cache := NewBlockCache(dir, "unittestnet", 1, -1)
	defer cache.Close()
	if err := cache.Add(1, makeSyntheticBlock(1, 0x01, nil)); err != nil {
		t.Fatal(err)
	}

	// Compact PQ support is independent of address-indexed PQ support:
	// when PqCompactSupport is false, PQ_TRANSPARENT must fail with Unimplemented
	// even if PqTransparentSupport is true.
	SetPQSupport(pqaddress.HRPMainnet, true)
	SetPQCompactSupport(false)

	blockOut := make(chan *walletrpc.CompactBlock, 2)
	errOut := make(chan error, 1)
	GetBlockRange(context.Background(), cache, blockOut, errOut, &walletrpc.BlockRange{
		Start:     &walletrpc.BlockID{Height: 1},
		End:       &walletrpc.BlockID{Height: 1},
		PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT},
	})
	err := <-errOut
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("expected codes.Unimplemented when PQCompactSupport is false, got err=%v (code=%v)", err, status.Code(err))
	}

	// Invalid/unknown pool types still take precedence over Unimplemented.
	for _, pools := range [][]walletrpc.PoolType{
		{walletrpc.PoolType_PQ_TRANSPARENT, walletrpc.PoolType_POOL_TYPE_INVALID},
		{walletrpc.PoolType_PQ_TRANSPARENT, walletrpc.PoolType(99)},
	} {
		blockOut = make(chan *walletrpc.CompactBlock, 2)
		errOut = make(chan error, 1)
		GetBlockRange(context.Background(), cache, blockOut, errOut, &walletrpc.BlockRange{
			Start:     &walletrpc.BlockID{Height: 1},
			End:       &walletrpc.BlockID{Height: 1},
			PoolTypes: pools,
		})
		if err := <-errOut; status.Code(err) != codes.InvalidArgument {
			t.Fatalf("pools=%v: expected codes.InvalidArgument, got err=%v (code=%v)", pools, err, status.Code(err))
		}
	}

	// Conversely, when PqCompactSupport is true and PqTransparentSupport is false,
	// GetBlockRange with PQ_TRANSPARENT must succeed.
	SetPQSupport(pqaddress.HRPMainnet, false)
	SetPQCompactSupport(true)
	blockOut = make(chan *walletrpc.CompactBlock, 2)
	errOut = make(chan error, 1)
	GetBlockRange(context.Background(), cache, blockOut, errOut, &walletrpc.BlockRange{
		Start:     &walletrpc.BlockID{Height: 1},
		End:       &walletrpc.BlockID{Height: 1},
		PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT},
	})
	if err := <-errOut; err != nil {
		t.Fatalf("expected GetBlockRange with PQ_TRANSPARENT to succeed when PQCompactSupport is true, got %v", err)
	}
	if len(blockOut) != 1 {
		t.Fatalf("expected 1 compact block, got %d", len(blockOut))
	}
}

func TestCap2GetBlockGatesPQFieldsOnPQCompactSupport(t *testing.T) {
	testT = t
	defer resetGlobals()

	dir := t.TempDir()
	cache := NewBlockCache(dir, "unittestnet", 1, -1)
	defer cache.Close()

	blk := makeSyntheticBlock(1, 0x01, nil)
	blk.Vtx = []*walletrpc.CompactTx{
		{
			Index: 0,
			Txid:  bytes.Repeat([]byte{0xaa}, 32),
			Vout:  []*walletrpc.TxOut{{Value: 100, ScriptPubKey: []byte{0x51}}},
			PqVin: []*walletrpc.CompactTxIn{{PrevoutTxid: bytes.Repeat([]byte{0xbb}, 32), PrevoutIndex: 1}},
			PqVout: []*walletrpc.CompactPqTxOut{{
				Value:      500,
				Format:     0,
				Scheme:     1,
				Commitment: bytes.Repeat([]byte{0xcc}, 32),
				Index:      1,
			}},
		},
	}
	if err := cache.Add(1, blk); err != nil {
		t.Fatal(err)
	}

	// When PqCompactSupport is false (even with PqTransparentSupport true),
	// GetBlock must omit PqVin and PqVout while preserving legacy fields.
	SetPQSupport(pqaddress.HRPMainnet, true)
	SetPQCompactSupport(false)
	got, err := GetBlock(context.Background(), cache, 1)
	if err != nil {
		t.Fatalf("GetBlock with PqCompactSupport=false failed: %v", err)
	}
	if len(got.Vtx) != 1 {
		t.Fatalf("expected 1 tx, got %d", len(got.Vtx))
	}
	if len(got.Vtx[0].PqVin) != 0 || len(got.Vtx[0].PqVout) != 0 {
		t.Fatalf("expected empty PqVin/PqVout when PqCompactSupport=false, got pqVin=%d pqVout=%d",
			len(got.Vtx[0].PqVin), len(got.Vtx[0].PqVout))
	}
	if len(got.Vtx[0].Vout) != 1 {
		t.Fatalf("expected legacy Vout preserved, got %d", len(got.Vtx[0].Vout))
	}

	// Re-enabling PqCompactSupport returns the full cached PQ fields intact.
	SetPQCompactSupport(true)
	got, err = GetBlock(context.Background(), cache, 1)
	if err != nil {
		t.Fatalf("GetBlock with PqCompactSupport=true failed: %v", err)
	}
	if len(got.Vtx[0].PqVin) != 1 || len(got.Vtx[0].PqVout) != 1 {
		t.Fatalf("expected PqVin=1 PqVout=1 when PqCompactSupport=true, got pqVin=%d pqVout=%d",
			len(got.Vtx[0].PqVin), len(got.Vtx[0].PqVout))
	}
}
