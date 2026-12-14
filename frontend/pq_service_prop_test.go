// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package frontend

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/pqaddress"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	defaultPQFrontendSeed int64 = 0x50515f66726f04
	legacyMainTaddr             = "t1Hsc1LR8yKnbbe3twRp88p6vFfC5t7DLbs"
)

func pqFrontendCases(t *testing.T, defaultN int) int {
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

func pqFrontendSeed(t *testing.T, salt int64) (int64, int64) {
	t.Helper()
	base := defaultPQFrontendSeed
	if raw := os.Getenv("PROPTEST_SEED"); raw != "" {
		s, err := strconv.ParseInt(raw, 0, 64)
		if err != nil {
			t.Fatalf("invalid PROPTEST_SEED=%q: %v", raw, err)
		}
		base = s
	}
	return base, base ^ salt
}

type frontendCoin struct {
	isPQ       bool
	commitment [32]byte
	legacyIdx  int
	legacyN    int
	pqPos      int
	value      uint64
	height     int
	txidBEHex  string
}

func reverseHexBytes(beHex string) []byte {
	raw, _ := hex.DecodeString(beHex)
	rev := make([]byte, len(raw))
	for i := range raw {
		rev[i] = raw[len(raw)-1-i]
	}
	return rev
}

func checkMixedFrontendOracle(
	coins []frontendCoin,
	startHeight, maxEntries uint32,
	forceStreamMismatch, forceBalanceDoubleCount bool,
) error {
	hrp := pqaddress.HRPMainnet
	common.SetPQSupport(hrp, true)

	lwd, cache := testsetup()
	defer cache.Close()

	wantForwarded := []string{legacyMainTaddr}
	reqAddrs := []string{legacyMainTaddr}
	expectedBalByAddr := map[string]uint64{legacyMainTaddr: 0}

	var rpcUtxos []common.ZcashdRpcReplyGetaddressutxos
	var wantTotalZat uint64
	for i, c := range coins {
		wantTotalZat += c.value
		var rpcAddr, canonAddr, script string
		var idx int64
		if c.isPQ {
			lock := pqaddress.Lock{Format: 0, Scheme: 1, Commitment: c.commitment}
			canonAddr = pqaddress.Encode(hrp, lock)
			if _, ok := expectedBalByAddr[canonAddr]; !ok {
				expectedBalByAddr[canonAddr] = 0
				wantForwarded = append(wantForwarded, canonAddr)
				expiryAddr := encodeFrontendPQWithExpiry(hrp, lock, uint32(10+i), i%2 == 0)
				reqAddrs = append(reqAddrs, expiryAddr, strings.ToUpper(canonAddr), canonAddr)
			}
			rpcAddr = canonAddr
			if i%2 == 1 {
				// Return uppercase PQ address from backend on alternating coins to test canonicalization.
				rpcAddr = strings.ToUpper(canonAddr)
			}
			idx = int64(c.legacyN + c.pqPos)
		} else {
			canonAddr = legacyMainTaddr
			rpcAddr = legacyMainTaddr
			script = "51"
			idx = int64(c.legacyIdx)
		}
		expectedBalByAddr[canonAddr] += c.value
		rpcUtxos = append(rpcUtxos, common.ZcashdRpcReplyGetaddressutxos{
			Address:     rpcAddr,
			Txid:        c.txidBEHex,
			OutputIndex: idx,
			Script:      script,
			Satoshis:    c.value,
			Height:      c.height,
		})
	}

	var forwardedBalAddrs, forwardedUtxoAddrs []string
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getaddressbalance":
			var req common.ZcashdRpcRequestGetaddressbalance
			if err := json.Unmarshal(params[0], &req); err != nil {
				return nil, err
			}
			forwardedBalAddrs = append([]string(nil), req.Addresses...)
			// Derive balance from the actual canonical addresses forwarded by the handler
			// so un-deduplicated or non-canonical spellings yield wrong totals.
			var sum uint64
			for _, a := range req.Addresses {
				v, ok := expectedBalByAddr[a]
				if !ok {
					return nil, fmt.Errorf("non-canonical or unexpected address forwarded to getaddressbalance: %q", a)
				}
				sum += v
			}
			if forceBalanceDoubleCount {
				sum += 1
			}
			return json.Marshal(common.ZcashdRpcReplyGetaddressbalance{Balance: int64(sum)})
		case "getaddressutxos":
			var req common.ZcashdRpcRequestGetaddressutxos
			if err := json.Unmarshal(params[0], &req); err != nil {
				return nil, err
			}
			forwardedUtxoAddrs = append([]string(nil), req.Addresses...)
			return json.Marshal(rpcUtxos)
		default:
			return nil, fmt.Errorf("unexpected method %s", method)
		}
	}

	bal, err := lwd.GetTaddressBalance(context.Background(), &walletrpc.AddressList{Addresses: reqAddrs})
	if err != nil {
		return fmt.Errorf("GetTaddressBalance: %w", err)
	}
	if uint64(bal.ValueZat) != wantTotalZat {
		return fmt.Errorf("balance=%d, want %d", bal.ValueZat, wantTotalZat)
	}
	if !slices.Equal(forwardedBalAddrs, wantForwarded) {
		return fmt.Errorf("forwarded balance addrs=%v, want %v", forwardedBalAddrs, wantForwarded)
	}

	forwardedBalAddrs = nil
	balStream := &testtaddrbalance{addrs: reqAddrs}
	if err := lwd.GetTaddressBalanceStream(balStream); err != nil {
		return fmt.Errorf("GetTaddressBalanceStream: %w", err)
	}
	if balStream.balance == nil || balStream.balance.ValueZat != bal.ValueZat {
		return fmt.Errorf("stream balance mismatch: got %v want %v", balStream.balance, bal)
	}
	if !slices.Equal(forwardedBalAddrs, wantForwarded) {
		return fmt.Errorf("stream forwarded balance addrs=%v, want %v", forwardedBalAddrs, wantForwarded)
	}

	arg := &walletrpc.GetAddressUtxosArg{
		Addresses:   reqAddrs,
		StartHeight: uint64(startHeight),
		MaxEntries:  maxEntries,
	}
	unary, err := lwd.GetAddressUtxos(context.Background(), arg)
	if err != nil {
		return fmt.Errorf("GetAddressUtxos: %w", err)
	}
	if !slices.Equal(forwardedUtxoAddrs, wantForwarded) {
		return fmt.Errorf("forwarded utxo addrs=%v, want %v", forwardedUtxoAddrs, wantForwarded)
	}
	stream := &utxoStream{}
	if err := lwd.GetAddressUtxosStream(arg, stream); err != nil {
		return fmt.Errorf("GetAddressUtxosStream: %w", err)
	}
	if forceStreamMismatch {
		stream.sent = nil
	}
	if len(unary.AddressUtxos) != len(stream.sent) {
		return fmt.Errorf("unary vs stream UTXO len mismatch: unary=%d stream=%d", len(unary.AddressUtxos), len(stream.sent))
	}
	for i := range unary.AddressUtxos {
		if !proto.Equal(unary.AddressUtxos[i], stream.sent[i]) {
			return fmt.Errorf("unary vs stream UTXO[%d] mismatch", i)
		}
	}

	var wantCoins []frontendCoin
	for _, c := range coins {
		if uint32(c.height) < startHeight {
			continue
		}
		wantCoins = append(wantCoins, c)
		if maxEntries > 0 && uint32(len(wantCoins)) == maxEntries {
			break
		}
	}
	if len(unary.AddressUtxos) != len(wantCoins) {
		return fmt.Errorf("filtered utxo len=%d, want %d", len(unary.AddressUtxos), len(wantCoins))
	}
	var prevHeight uint64
	for i, got := range unary.AddressUtxos {
		c := wantCoins[i]
		if got.Height < prevHeight {
			return fmt.Errorf("utxo[%d] height=%d decreased below %d", i, got.Height, prevHeight)
		}
		prevHeight = got.Height
		if got.ValueZat != int64(c.value) || got.Height != uint64(c.height) {
			return fmt.Errorf("utxo[%d] value/height mismatch: got (%d,%d), want (%d,%d)",
				i, got.ValueZat, got.Height, c.value, c.height)
		}
		wantTxid := reverseHexBytes(c.txidBEHex)
		if !bytes.Equal(got.Txid, wantTxid) {
			return fmt.Errorf("utxo[%d] txid=%x, want %x", i, got.Txid, wantTxid)
		}
		if c.isPQ {
			wantAddr := pqaddress.Encode(hrp, pqaddress.Lock{Format: 0, Scheme: 1, Commitment: c.commitment})
			if got.Address != wantAddr {
				return fmt.Errorf("PQ utxo[%d] address=%q, want canonical %q", i, got.Address, wantAddr)
			}
			if len(got.Script) != 0 || got.Pq == nil {
				return fmt.Errorf("PQ utxo[%d] missing Pq or has non-empty Script", i)
			}
			if got.Index != int32(c.legacyN+c.pqPos) || got.Pq.Format != 0 || got.Pq.Scheme != 1 ||
				!bytes.Equal(got.Pq.Commitment, c.commitment[:]) {
				return fmt.Errorf("PQ utxo[%d] index/lock mismatch", i)
			}
		} else {
			if got.Address != legacyMainTaddr || got.Index != int32(c.legacyIdx) ||
				len(got.Script) == 0 || got.Pq != nil {
				return fmt.Errorf("legacy utxo[%d] mismatch: addr=%q idx=%d script=%x pq=%v",
					i, got.Address, got.Index, got.Script, got.Pq)
			}
		}
	}
	return nil
}

func buildSyntheticMempoolV7(rng *rand.Rand, includeLegacyOut, includePQOut, includeSapling, includeOrchard bool) []byte {
	var tp []byte
	tp = append(tp, 0x00) // tx_in_count = 0
	if includeLegacyOut {
		tp = append(tp, 0x01)
		tp = binary.LittleEndian.AppendUint64(tp, uint64(500+rng.Intn(500)))
		tp = append(tp, 0x01, 0x51)
	} else {
		tp = append(tp, 0x00)
	}
	tp = append(tp, 0x00) // pq_in_count = 0
	if includePQOut {
		tp = append(tp, 0x01)
		tp = binary.LittleEndian.AppendUint64(tp, uint64(800+rng.Intn(500)))
		tp = append(tp, 0x00, 0x01)
		for i := 0; i < 32; i++ {
			tp = append(tp, byte(rng.Intn(256)))
		}
	} else {
		tp = append(tp, 0x00)
	}

	var bundles []struct {
		bt   byte
		data []byte
	}
	if includeLegacyOut || includePQOut {
		bundles = append(bundles, struct {
			bt   byte
			data []byte
		}{0x00, tp})
	}
	if includeSapling {
		sap := []byte{0x00, 0x01} // 0 spends, 1 output
		for i := 0; i < 32; i++ {
			sap = append(sap, byte(rng.Intn(256))) // cv
		}
		for i := 0; i < 32; i++ {
			sap = append(sap, byte(rng.Intn(256))) // cmu
		}
		for i := 0; i < 32; i++ {
			sap = append(sap, byte(rng.Intn(256))) // epk
		}
		sap = append(sap, bytes.Repeat([]byte{0x44}, 580+80)...)
		bundles = append(bundles, struct {
			bt   byte
			data []byte
		}{0x02, sap})
	}
	if includeOrchard {
		orch := []byte{0x01} // 1 action
		for i := 0; i < 32*5; i++ {
			orch = append(orch, byte(rng.Intn(256)))
		}
		orch = append(orch, bytes.Repeat([]byte{0x55}, 580+80)...)
		orch = append(orch, 0x03) // flags
		bundles = append(bundles, struct {
			bt   byte
			data []byte
		}{0x03, orch})
	}

	var raw []byte
	raw = append(raw, 0x07, 0x00, 0x00, 0x80) // fOverwintered | v7
	raw = append(raw, 0x20, 0xa3, 0x87, 0x87) // ZIP248_VERSION_GROUP_ID
	raw = append(raw, 0xfe, 0xff, 0xff, 0xff) // consensusBranchID
	raw = append(raw, 0x64, 0x00, 0x00, 0x00) // expiryHeight
	raw = append(raw, 0x00)                   // nValuePoolDeltas = 0
	raw = append(raw, byte(len(bundles)))
	for _, bd := range bundles {
		raw = append(raw, bd.bt, 0x00)
		switch {
		case len(bd.data) < 253:
			raw = append(raw, byte(len(bd.data)))
		default:
			raw = binary.LittleEndian.AppendUint16(append(raw, 253), uint16(len(bd.data)))
		}
		raw = append(raw, bd.data...)
	}
	raw = append(raw, 0x00) // nAuthBundles = 0
	return raw
}

type taddrTxCollector struct {
	grpc.ServerStream
	ctx context.Context
	txs []*walletrpc.RawTransaction
}

func (c *taddrTxCollector) Context() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

func (c *taddrTxCollector) Send(tx *walletrpc.RawTransaction) error {
	c.txs = append(c.txs, tx)
	return nil
}

func TestPropPQAddressCapabilityAndValidationPrecedence(t *testing.T) {
	testT = t
	defer resetGlobals()

	baseSeed, seed := pqFrontendSeed(t, 1)
	rng := rand.New(rand.NewSource(seed))
	cases := pqFrontendCases(t, 64)
	hrps := []string{pqaddress.HRPMainnet, pqaddress.HRPTestnet, pqaddress.HRPRegtest}

	for iter := 0; iter < cases; iter++ {
		hrp := hrps[iter%len(hrps)]
		otherHRP := hrps[(iter+1)%len(hrps)]
		var commitment [32]byte
		for i := range commitment {
			commitment[i] = byte(rng.Intn(256))
		}
		lock := pqaddress.Lock{Format: 0, Scheme: 1, Commitment: commitment}
		canonPQ := pqaddress.Encode(hrp, lock)
		validPQ := encodeFrontendPQWithExpiry(hrp, lock, uint32(100+iter), iter%2 == 0)
		if validPQ == canonPQ {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: expiry encoding unexpectedly matched canonical %q", baseSeed, iter, canonPQ)
		}
		wrongNetPQ := pqaddress.Encode(otherHRP, lock)

		// Unsupported node: valid own-network PQ -> Unimplemented; wrong-net / malformed -> InvalidArgument.
		common.SetPQSupport(hrp, false)
		if _, err := checkAddress(validPQ); status.Code(err) != codes.Unimplemented {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: expected Unimplemented when PQ disabled, got %v", baseSeed, iter, err)
		}
		for _, bad := range []string{wrongNetPQ, "tu1invalid"} {
			if _, err := checkAddress(bad); status.Code(err) != codes.InvalidArgument {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: expected InvalidArgument for %q, got %v", baseSeed, iter, bad, err)
			}
		}

		lwd, cache := testsetup()
		common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
			t.Fatalf("backend must not be contacted on invalid/unsupported batch")
			return nil, nil
		}
		for _, addrs := range [][]string{
			{validPQ, wrongNetPQ},
			{validPQ, "tu1invalid"},
		} {
			if _, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
				Addresses: addrs,
			}); status.Code(err) != codes.InvalidArgument {
				cache.Close()
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetAddressUtxos(%v) = %v, want InvalidArgument", baseSeed, iter, addrs, err)
			}
			if _, err := lwd.GetTaddressBalance(context.Background(), &walletrpc.AddressList{
				Addresses: addrs,
			}); status.Code(err) != codes.InvalidArgument {
				cache.Close()
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetTaddressBalance(%v) = %v, want InvalidArgument", baseSeed, iter, addrs, err)
			}
			if err := lwd.GetTaddressBalanceStream(&testtaddrbalance{addrs: addrs}); status.Code(err) != codes.InvalidArgument {
				cache.Close()
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetTaddressBalanceStream(%v) = %v, want InvalidArgument", baseSeed, iter, addrs, err)
			}
		}
		if _, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
			Addresses: []string{validPQ},
		}); status.Code(err) != codes.Unimplemented {
			cache.Close()
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetAddressUtxos([validPQ]) = %v, want Unimplemented", baseSeed, iter, err)
		}
		if _, err := lwd.GetTaddressBalance(context.Background(), &walletrpc.AddressList{
			Addresses: []string{validPQ},
		}); status.Code(err) != codes.Unimplemented {
			cache.Close()
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetTaddressBalance([validPQ]) = %v, want Unimplemented", baseSeed, iter, err)
		}
		if err := lwd.GetTaddressBalanceStream(&testtaddrbalance{addrs: []string{validPQ}}); status.Code(err) != codes.Unimplemented {
			cache.Close()
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetTaddressBalanceStream([validPQ]) = %v, want Unimplemented", baseSeed, iter, err)
		}
		cache.Close()

		// Supported node: uppercase/metadata PQ canonicalizes to lowercase bare string.
		common.SetPQSupport(hrp, true)
		gotCanon, err := checkAddress(validPQ)
		if err != nil || gotCanon != canonPQ {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: checkAddress(%q) = (%q, %v), want %q", baseSeed, iter, validPQ, gotCanon, err, canonPQ)
		}
	}
}

func TestPropPQGetBlockAndNullifiers(t *testing.T) {
	testT = t
	defer resetGlobals()

	baseSeed, seed := pqFrontendSeed(t, 2)
	rng := rand.New(rand.NewSource(seed))
	cases := pqFrontendCases(t, 32)

	for iter := 0; iter < cases; iter++ {
		dir := t.TempDir()
		cache := common.NewBlockCache(dir, "unittestnet", 100, -1)
		lwd, err := NewLwdStreamer(cache, "main", false, 0, 0)
		if err != nil {
			cache.Close()
			t.Fatal(err)
		}

		sapNf := bytes.Repeat([]byte{byte(0x10 + iter)}, 32)
		orchNf := bytes.Repeat([]byte{byte(0x20 + iter)}, 32)
		ironNf := bytes.Repeat([]byte{byte(0x30 + iter)}, 32)
		tx := &walletrpc.CompactTx{
			Index:           0,
			Txid:            bytes.Repeat([]byte{byte(rng.Intn(255) + 1)}, 32),
			Vin:             []*walletrpc.CompactTxIn{{PrevoutTxid: bytes.Repeat([]byte{1}, 32), PrevoutIndex: 0}},
			Vout:            []*walletrpc.TxOut{{Value: 100, ScriptPubKey: []byte{0x51}}},
			PqVin:           []*walletrpc.CompactTxIn{{PrevoutTxid: bytes.Repeat([]byte{2}, 32), PrevoutIndex: 1}},
			PqVout:          []*walletrpc.CompactPqTxOut{{Index: 1, Value: 250, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{3}, 32)}},
			Spends:          []*walletrpc.CompactSaplingSpend{{Nf: sapNf}},
			Outputs:         []*walletrpc.CompactSaplingOutput{{Cmu: bytes.Repeat([]byte{4}, 32), EphemeralKey: bytes.Repeat([]byte{5}, 32), Ciphertext: bytes.Repeat([]byte{6}, 52)}},
			Actions:         []*walletrpc.CompactOrchardAction{{Nullifier: orchNf, Cmx: bytes.Repeat([]byte{7}, 32), EphemeralKey: bytes.Repeat([]byte{8}, 32), Ciphertext: bytes.Repeat([]byte{9}, 52)}},
			IronwoodActions: []*walletrpc.CompactOrchardAction{{Nullifier: ironNf, Cmx: bytes.Repeat([]byte{10}, 32), EphemeralKey: bytes.Repeat([]byte{11}, 32), Ciphertext: bytes.Repeat([]byte{12}, 52)}},
		}
		blk := &walletrpc.CompactBlock{
			Height:        100,
			Hash:          bytes.Repeat([]byte{0xaa}, 32),
			PrevHash:      bytes.Repeat([]byte{0x00}, 32),
			Time:          1_700_000_100,
			Header:        bytes.Repeat([]byte{0x01}, 80),
			Vtx:           []*walletrpc.CompactTx{tx},
			ChainMetadata: &walletrpc.ChainMetadata{SaplingCommitmentTreeSize: 5, OrchardCommitmentTreeSize: 7, IronwoodCommitmentTreeSize: 9},
		}
		if err := cache.Add(100, blk); err != nil {
			cache.Close()
			t.Fatal(err)
		}

		fullBlk, err := lwd.GetBlock(context.Background(), &walletrpc.BlockID{Height: 100})
		if err != nil || !proto.Equal(fullBlk, blk) {
			cache.Close()
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetBlock mismatch: err=%v\ngot:  %+v\nwant: %+v", baseSeed, iter, err, fullBlk, blk)
		}
		nfBlk, err := lwd.GetBlockNullifiers(context.Background(), &walletrpc.BlockID{Height: 100})
		cache.Close()
		if err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetBlockNullifiers failed: %v", baseSeed, iter, err)
		}
		// pruneCompactBlockToNullifiers intentionally zeroes ChainMetadata tree sizes while preserving header fields.
		if len(nfBlk.Vtx) != 1 || nfBlk.Height != blk.Height || !bytes.Equal(nfBlk.Hash, blk.Hash) ||
			!bytes.Equal(nfBlk.PrevHash, blk.PrevHash) || nfBlk.Time != blk.Time ||
			!bytes.Equal(nfBlk.Header, blk.Header) || !proto.Equal(nfBlk.ChainMetadata, &walletrpc.ChainMetadata{}) {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetBlockNullifiers unexpected header/txs: %+v", baseSeed, iter, nfBlk)
		}

		nfTx := nfBlk.Vtx[0]
		if len(nfTx.Outputs) != 0 || len(nfTx.Vin) != 0 || len(nfTx.Vout) != 0 || len(nfTx.PqVin) != 0 || len(nfTx.PqVout) != 0 {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetBlockNullifiers retained non-nullifier fields", baseSeed, iter)
		}
		if len(nfTx.Spends) != 1 || !bytes.Equal(nfTx.Spends[0].Nf, sapNf) ||
			len(nfTx.Actions) != 1 || !bytes.Equal(nfTx.Actions[0].Nullifier, orchNf) || len(nfTx.Actions[0].Cmx) != 0 ||
			len(nfTx.IronwoodActions) != 1 || !bytes.Equal(nfTx.IronwoodActions[0].Nullifier, ironNf) || len(nfTx.IronwoodActions[0].Cmx) != 0 {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetBlockNullifiers corrupted nullifiers: %+v", baseSeed, iter, nfTx)
		}
	}
}

func TestPropMixedLegacyAndPQUtxosAndBalance(t *testing.T) {
	testT = t
	defer resetGlobals()

	baseSeed, seed := pqFrontendSeed(t, 3)
	rng := rand.New(rand.NewSource(seed))
	cases := pqFrontendCases(t, 64)

	for iter := 0; iter < cases; iter++ {
		n := 1 + rng.Intn(6)
		coins := make([]frontendCoin, n)
		for i := range coins {
			var c [32]byte
			for j := range c {
				c[j] = byte(rng.Intn(256))
			}
			txid := make([]byte, 32)
			txid[0] = byte(i + 1)
			txid[1] = byte(iter + 1)
			coins[i] = frontendCoin{
				isPQ:       rng.Intn(2) == 0,
				commitment: c,
				legacyIdx:  i,
				legacyN:    rng.Intn(4),
				pqPos:      rng.Intn(4),
				value:      uint64(100 + rng.Intn(100_000)),
				height:     10 + rng.Intn(40),
				txidBEHex:  hex.EncodeToString(txid),
			}
		}
		// Keep backend UTXOs in non-decreasing height order (utxo-4).
		slices.SortStableFunc(coins, func(a, b frontendCoin) int {
			return a.height - b.height
		})
		startHt := uint32(rng.Intn(35))
		maxEnt := uint32(rng.Intn(5))
		if err := checkMixedFrontendOracle(coins, startHt, maxEnt, false, false); err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: %v", baseSeed, iter, err)
		}
	}
}

func TestPropMempoolPQFilterAndSuffixExclusion(t *testing.T) {
	testT = t
	defer resetGlobals()

	baseSeed, seed := pqFrontendSeed(t, 4)
	rng := rand.New(rand.NewSource(seed))
	cases := pqFrontendCases(t, 32)

	for iter := 0; iter < cases; iter++ {
		resetGlobals()
		lwd, cache := testsetup()
		common.SetPQSupport(pqaddress.HRPMainnet, true)

		rawPQOnly := buildSyntheticMempoolV7(rng, false, true, false, false)
		rawMixed := buildSyntheticMempoolV7(rng, true, true, true, true)
		rawExcluded := buildSyntheticMempoolV7(rng, false, false, false, true)
		var idPQ, idMixed, idExcl [32]byte
		idPQ[0], idPQ[31] = 0x11, byte(0xa0+iter%16)
		idMixed[0], idMixed[31] = 0x22, byte(0xb0+iter%16)
		idExcl[0], idExcl[31] = 0x33, byte(0xc0+iter%16)
		hexPQ := hex.EncodeToString(idPQ[:])
		hexMixed := hex.EncodeToString(idMixed[:])
		hexExcl := hex.EncodeToString(idExcl[:])

		common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			switch method {
			case "getrawmempool":
				return json.Marshal([]string{hexPQ, hexMixed, hexExcl})
			case "getrawtransaction":
				var txid string
				if err := json.Unmarshal(params[0], &txid); err != nil {
					return nil, err
				}
				switch txid {
				case hexPQ:
					return json.Marshal(hex.EncodeToString(rawPQOnly))
				case hexMixed:
					return json.Marshal(hex.EncodeToString(rawMixed))
				case hexExcl:
					return json.Marshal(hex.EncodeToString(rawExcluded))
				}
			}
			return nil, fmt.Errorf("unexpected RPC %s", method)
		}

		// Exclude only idExcl so PQ-only tx (idPQ) and mixed tx (idMixed) must both be returned,
		// with idMixed preserving PqVout[0].Index == 1 even when Vout is pruned (parse-6/compact-4).
		resp := &testmempooltx{}
		leExcl := reverseHexBytes(hexExcl)
		req := &walletrpc.GetMempoolTxRequest{
			ExcludeTxidSuffixes: [][]byte{leExcl[len(leExcl)-4:]},
			PoolTypes: []walletrpc.PoolType{
				walletrpc.PoolType_PQ_TRANSPARENT,
				walletrpc.PoolType_PQ_TRANSPARENT,
				walletrpc.PoolType_ORCHARD,
			},
		}
		err := lwd.GetMempoolTx(req, resp)
		cache.Close()
		if err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetMempoolTx: %v", baseSeed, iter, err)
		}
		if len(resp.txs) != 2 {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: expected 2 mempool txs, got %d (%+v)", baseSeed, iter, len(resp.txs), resp.txs)
		}
		byTxid := make(map[string]*walletrpc.CompactTx, len(resp.txs))
		for _, tx := range resp.txs {
			byTxid[hex.EncodeToString(tx.Txid)] = tx
		}
		gotPQOnly := byTxid[hex.EncodeToString(reverseHexBytes(hexPQ))]
		gotMixed := byTxid[hex.EncodeToString(reverseHexBytes(hexMixed))]
		if gotPQOnly == nil || len(gotPQOnly.PqVout) != 1 || gotPQOnly.PqVout[0].Index != 0 ||
			len(gotPQOnly.Vout) != 0 || len(gotPQOnly.Outputs) != 0 || len(gotPQOnly.Actions) != 0 {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: unexpected PQ-only filtered tx: %+v", baseSeed, iter, gotPQOnly)
		}
		if gotMixed == nil || len(gotMixed.Vout) != 0 || len(gotMixed.Spends) != 0 || len(gotMixed.Outputs) != 0 ||
			len(gotMixed.PqVout) != 1 || gotMixed.PqVout[0].Index != 1 || len(gotMixed.Actions) != 1 {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: unexpected mixed filtered tx (want PqVout[0].Index=1, 1 Orchard action, no Vout/Sapling): %+v",
				baseSeed, iter, gotMixed)
		}
	}
}

func TestPropTaddressTransactionsReorgBounds(t *testing.T) {
	testT = t
	defer resetGlobals()

	baseSeed, seed := pqFrontendSeed(t, 5)
	rng := rand.New(rand.NewSource(seed))
	cases := pqFrontendCases(t, 25)
	rawSample := buildSyntheticMempoolV7(rng, false, true, false, false)

	for iter := 0; iter < cases; iter++ {
		lwd, cache := testsetup()
		common.SetPQSupport(pqaddress.HRPMainnet, true)

		var commitment [32]byte
		for i := range commitment {
			commitment[i] = byte(rng.Intn(256))
		}
		lock := pqaddress.Lock{Format: 0, Scheme: 1, Commitment: commitment}
		canonPQ := pqaddress.Encode(pqaddress.HRPMainnet, lock)
		reqPQ := encodeFrontendPQWithExpiry(pqaddress.HRPMainnet, lock, uint32(10+iter), iter%2 == 0)
		startHt := uint64(10 + rng.Intn(20))
		endHt := startHt + uint64(1+rng.Intn(20))
		tip := int(endHt + 5)

		var txid [32]byte
		txid[0] = byte(iter + 1)
		txidHex := hex.EncodeToString(txid[:])

		// Reversed range start > end (both endpoints non-zero) must be rejected before calling any backend RPC.
		common.RawRequest = func(_ context.Context, method string, _ []json.RawMessage) (json.RawMessage, error) {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: backend must not be called for reversed range [%d,%d] (method=%s)",
				baseSeed, iter, endHt, startHt, method)
			return nil, nil
		}
		revFilter := &walletrpc.TransparentAddressBlockFilter{
			Address: reqPQ,
			Range: &walletrpc.BlockRange{
				Start: &walletrpc.BlockID{Height: endHt},
				End:   &walletrpc.BlockID{Height: startHt},
			},
		}
		if revErr := lwd.GetTaddressTransactions(revFilter, &taddrTxCollector{}); status.Code(revErr) != codes.InvalidArgument {
			cache.Close()
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetTaddressTransactions expected InvalidArgument for reversed range [%d,%d], got %v",
				baseSeed, iter, endHt, startHt, revErr)
		}
		if revErr := lwd.GetTaddressTxids(revFilter, &taddrTxCollector{}); status.Code(revErr) != codes.InvalidArgument {
			cache.Close()
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: GetTaddressTxids expected InvalidArgument for reversed range [%d,%d], got %v",
				baseSeed, iter, endHt, startHt, revErr)
		}

		reqStart := startHt
		var txHt int64
		wantAborted := true
		switch iter % 5 {
		case 0:
			txHt = -1 // side-chain
		case 1:
			// Exercise height 0 with start=0 so only explicit mempool height==0 rejection catches it.
			reqStart = 0
			txHt = 0
		case 2:
			txHt = int64(startHt - 1) // below start (startHt >= 10 here)
		case 3:
			txHt = int64(endHt + 1) // above end
		default:
			txHt = int64(startHt + (endHt-startHt)/2)
			wantAborted = false
		}

		common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			switch method {
			case "getblockchaininfo":
				return json.Marshal(&common.ZcashdRpcReplyGetblockchaininfo{
					Blocks:        tip,
					Chain:         "main",
					BestBlockHash: strings.Repeat("aa", 32),
				})
			case "getaddresstxids":
				var filter struct {
					Addresses []string `json:"addresses"`
					Start     uint64   `json:"start"`
					End       uint64   `json:"end"`
				}
				if err := json.Unmarshal(params[0], &filter); err != nil {
					return nil, err
				}
				if len(filter.Addresses) != 1 || filter.Addresses[0] != canonPQ ||
					filter.Start != reqStart || filter.End != endHt {
					return nil, fmt.Errorf("unexpected getaddresstxids filter: %+v", filter)
				}
				return json.Marshal([]string{txidHex})
			case "getrawtransaction":
				return json.Marshal(&common.ZcashdRpcReplyGetrawtransaction{
					Hex:    hex.EncodeToString(rawSample),
					Height: txHt,
				})
			default:
				return nil, fmt.Errorf("unexpected method %s", method)
			}
		}

		collector := &taddrTxCollector{}
		err := lwd.GetTaddressTransactions(&walletrpc.TransparentAddressBlockFilter{
			Address: reqPQ,
			Range: &walletrpc.BlockRange{
				Start: &walletrpc.BlockID{Height: reqStart},
				End:   &walletrpc.BlockID{Height: endHt},
			},
		}, collector)
		cache.Close()
		if wantAborted {
			if status.Code(err) != codes.Aborted {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d (txHt=%d range=[%d,%d]): expected Aborted, got err=%v",
					baseSeed, iter, txHt, reqStart, endHt, err)
			}
		} else {
			if err != nil || len(collector.txs) != 1 || int64(collector.txs[0].Height) != txHt {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: expected 1 tx at %d, got err=%v txs=%+v",
					baseSeed, iter, txHt, err, collector.txs)
			}
		}
	}
}

func TestBoundedCodecRejectsOversizedRepeatedFields(t *testing.T) {
	codec := NewBoundedCodec()

	overPools := make([]walletrpc.PoolType, maxDecodedPoolTypes+1)
	rawOver, err := proto.Marshal(&walletrpc.BlockRange{PoolTypes: overPools})
	if err != nil {
		t.Fatalf("proto.Marshal(overPools): %v", err)
	}
	if err := codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(rawOver)}, &walletrpc.BlockRange{}); err == nil {
		t.Fatal("expected BoundedCodec to reject BlockRange over maxDecodedPoolTypes")
	}

	overExcludes := make([][]byte, maxDecodedExcludes+1)
	for i := range overExcludes {
		overExcludes[i] = []byte{0x01}
	}
	rawOverEx, err := proto.Marshal(&walletrpc.GetMempoolTxRequest{ExcludeTxidSuffixes: overExcludes})
	if err != nil {
		t.Fatalf("proto.Marshal(overExcludes): %v", err)
	}
	if err := codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(rawOverEx)}, &walletrpc.GetMempoolTxRequest{}); err == nil {
		t.Fatal("expected BoundedCodec to reject GetMempoolTxRequest over maxDecodedExcludes")
	}

	overAddrs := make([]string, maxDecodedAddresses+1)
	for i := range overAddrs {
		overAddrs[i] = legacyMainTaddr
	}
	rawOverAddrList, err := proto.Marshal(&walletrpc.AddressList{Addresses: overAddrs})
	if err != nil {
		t.Fatalf("proto.Marshal(overAddrs): %v", err)
	}
	if err := codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(rawOverAddrList)}, &walletrpc.AddressList{}); err == nil {
		t.Fatal("expected BoundedCodec to reject AddressList over maxDecodedAddresses")
	}
	rawOverUtxoArg, err := proto.Marshal(&walletrpc.GetAddressUtxosArg{Addresses: overAddrs})
	if err != nil {
		t.Fatalf("proto.Marshal(overUtxoArg): %v", err)
	}
	if err := codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(rawOverUtxoArg)}, &walletrpc.GetAddressUtxosArg{}); err == nil {
		t.Fatal("expected BoundedCodec to reject GetAddressUtxosArg over maxDecodedAddresses")
	}
}

func FuzzBoundedCodec(f *testing.F) {
	codec := NewBoundedCodec()
	if b, err := proto.Marshal(&walletrpc.AddressList{Addresses: []string{legacyMainTaddr}}); err == nil {
		f.Add(uint8(0), b)
	}
	if b, err := proto.Marshal(&walletrpc.GetAddressUtxosArg{Addresses: []string{legacyMainTaddr}, MaxEntries: 10}); err == nil {
		f.Add(uint8(1), b)
	}
	if b, err := proto.Marshal(&walletrpc.GetMempoolTxRequest{PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT}}); err == nil {
		f.Add(uint8(2), b)
	}
	if b, err := proto.Marshal(&walletrpc.BlockRange{PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_ORCHARD}}); err == nil {
		f.Add(uint8(3), b)
	}
	if b, err := proto.Marshal(&walletrpc.TransparentAddressBlockFilter{
		Address: legacyMainTaddr,
		Range:   &walletrpc.BlockRange{PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_SAPLING}},
	}); err == nil {
		f.Add(uint8(4), b)
	}

	f.Fuzz(func(t *testing.T, target uint8, data []byte) {
		var dst, redecoded proto.Message
		switch target % 5 {
		case 0:
			dst, redecoded = &walletrpc.AddressList{}, &walletrpc.AddressList{}
		case 1:
			dst, redecoded = &walletrpc.GetAddressUtxosArg{}, &walletrpc.GetAddressUtxosArg{}
		case 2:
			dst, redecoded = &walletrpc.GetMempoolTxRequest{}, &walletrpc.GetMempoolTxRequest{}
		case 3:
			dst, redecoded = &walletrpc.BlockRange{}, &walletrpc.BlockRange{}
		case 4:
			dst, redecoded = &walletrpc.TransparentAddressBlockFilter{}, &walletrpc.TransparentAddressBlockFilter{}
		}
		if err := codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(data)}, dst); err != nil {
			return
		}
		switch m := dst.(type) {
		case *walletrpc.AddressList:
			if len(m.Addresses) > maxDecodedAddresses {
				t.Fatalf("decoded AddressList len=%d > max %d", len(m.Addresses), maxDecodedAddresses)
			}
		case *walletrpc.GetAddressUtxosArg:
			if len(m.Addresses) > maxDecodedAddresses {
				t.Fatalf("decoded GetAddressUtxosArg len=%d > max %d", len(m.Addresses), maxDecodedAddresses)
			}
		case *walletrpc.GetMempoolTxRequest:
			if len(m.ExcludeTxidSuffixes) > maxDecodedExcludes || len(m.PoolTypes) > maxDecodedPoolTypes {
				t.Fatalf("decoded GetMempoolTxRequest exceeds bounds: (%d,%d)", len(m.ExcludeTxidSuffixes), len(m.PoolTypes))
			}
		case *walletrpc.BlockRange:
			if len(m.PoolTypes) > maxDecodedPoolTypes {
				t.Fatalf("decoded BlockRange len=%d > max %d", len(m.PoolTypes), maxDecodedPoolTypes)
			}
		}
		raw, err := proto.Marshal(dst)
		if err != nil {
			t.Fatalf("proto.Marshal round-trip failed: %v", err)
		}
		if err := codec.Unmarshal(mem.BufferSlice{mem.SliceBuffer(raw)}, redecoded); err != nil {
			t.Fatalf("round-trip codec.Unmarshal failed: %v", err)
		}
		if !proto.Equal(dst, redecoded) {
			t.Fatalf("round-trip mismatch:\ngot:  %v\nwant: %v", redecoded, dst)
		}
	})
}

func TestNegFrontendPQControls(t *testing.T) {
	testT = t
	defer resetGlobals()

	coin := frontendCoin{
		isPQ:       true,
		commitment: [32]byte{0x77},
		legacyN:    2,
		pqPos:      0,
		value:      5_000,
		height:     12,
		txidBEHex:  strings.Repeat("ab", 32),
	}
	if err := checkMixedFrontendOracle([]frontendCoin{coin}, 0, 0, false, false); err != nil {
		t.Fatalf("baseline mixed frontend oracle unexpectedly failed: %v", err)
	}
	if err := checkMixedFrontendOracle([]frontendCoin{coin}, 0, 0, true, false); err == nil {
		t.Fatal("negative control expected stream/unary UTXO mismatch to fail")
	}
	if err := checkMixedFrontendOracle([]frontendCoin{coin}, 0, 0, false, true); err == nil {
		t.Fatal("negative control expected balance mismatch to fail")
	}
}

func TestCap2MempoolTxRejectsPQTransparentAndUnknownPoolTypes(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, cache := testsetup()
	defer cache.Close()
	// Compact PQ gating follows PQCompactSupport, independent of PQSupport.
	common.SetPQSupport(pqaddress.HRPMainnet, true)
	common.SetPQCompactSupport(false)
	common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		return []byte("[]"), nil
	}

	err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{
		PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT},
	}, &testmempooltx{})
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("expected codes.Unimplemented when PQCompactSupport is false, got %v (code=%v)", err, status.Code(err))
	}

	for _, tc := range []struct {
		name  string
		pools []walletrpc.PoolType
	}{
		{name: "pool_type_invalid", pools: []walletrpc.PoolType{walletrpc.PoolType_POOL_TYPE_INVALID}},
		{name: "sapling_then_invalid", pools: []walletrpc.PoolType{walletrpc.PoolType_SAPLING, walletrpc.PoolType_POOL_TYPE_INVALID}},
		{name: "pq_then_invalid", pools: []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT, walletrpc.PoolType_POOL_TYPE_INVALID}},
		{name: "pq_then_unknown_99", pools: []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT, walletrpc.PoolType(99)}},
		{name: "unknown_99", pools: []walletrpc.PoolType{walletrpc.PoolType(99)}},
		{name: "unknown_99_100", pools: []walletrpc.PoolType{walletrpc.PoolType(99), walletrpc.PoolType(100)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{
				PoolTypes: tc.pools,
			}, &testmempooltx{})
			if status.Code(err) != codes.InvalidArgument {
				t.Fatalf("pools=%v: expected codes.InvalidArgument, got %v (code=%v)", tc.pools, err, status.Code(err))
			}
		})
	}

	// Conversely, when PQCompactSupport is true and PQSupport is false,
	// GetMempoolTx with PQ_TRANSPARENT must succeed.
	common.SetPQSupport(pqaddress.HRPMainnet, false)
	common.SetPQCompactSupport(true)
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{
		PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT},
	}, &testmempooltx{}); err != nil {
		t.Fatalf("expected GetMempoolTx with PQ_TRANSPARENT to succeed when PQCompactSupport is true, got %v", err)
	}
}

func TestCap7BatchInvalidAddressPrecedesPQUnimplemented(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, cache := testsetup()
	defer cache.Close()
	common.SetPQSupport(pqaddress.HRPMainnet, false)
	common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		t.Fatal("backend must not be called on cap-7/invalid requests")
		return nil, nil
	}
	validPQ := pqaddress.Encode(pqaddress.HRPMainnet, pqaddress.Lock{Format: 0, Scheme: 1, Commitment: [32]byte{0x42}})
	wrongNetPQ := pqaddress.Encode(pqaddress.HRPTestnet, pqaddress.Lock{Format: 0, Scheme: 1, Commitment: [32]byte{0x42}})

	for _, addrs := range [][]string{
		{validPQ, wrongNetPQ},
		{validPQ, "tu1invalid"},
	} {
		if _, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
			Addresses: addrs,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("GetAddressUtxos(%v) = %v (code=%v), want InvalidArgument", addrs, err, status.Code(err))
		}
		if _, err := lwd.GetTaddressBalance(context.Background(), &walletrpc.AddressList{
			Addresses: addrs,
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("GetTaddressBalance(%v) = %v (code=%v), want InvalidArgument", addrs, err, status.Code(err))
		}
		if err := lwd.GetTaddressBalanceStream(&testtaddrbalance{addrs: addrs}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("GetTaddressBalanceStream(%v) = %v (code=%v), want InvalidArgument", addrs, err, status.Code(err))
		}
	}

	if _, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
		Addresses: []string{validPQ},
	}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("GetAddressUtxos([validPQ]) = %v, want Unimplemented", err)
	}
	if _, err := lwd.GetTaddressBalance(context.Background(), &walletrpc.AddressList{
		Addresses: []string{validPQ},
	}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("GetTaddressBalance([validPQ]) = %v, want Unimplemented", err)
	}
	if err := lwd.GetTaddressBalanceStream(&testtaddrbalance{addrs: []string{validPQ}}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("GetTaddressBalanceStream([validPQ]) = %v, want Unimplemented", err)
	}
}

func TestUtxo5AddressUtxosCanonicalizesBackendAddress(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, cache := testsetup()
	defer cache.Close()
	common.SetPQSupport(pqaddress.HRPMainnet, true)
	canon := pqaddress.Encode(pqaddress.HRPMainnet, pqaddress.Lock{Format: 0, Scheme: 1, Commitment: [32]byte{0x33}})
	upper := strings.ToUpper(canon)

	common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		return json.Marshal([]common.ZcashdRpcReplyGetaddressutxos{{
			Address:     upper,
			Txid:        strings.Repeat("12", 32),
			OutputIndex: 0,
			Script:      "",
			Satoshis:    1000,
			Height:      5,
		}})
	}
	reply, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
		Addresses: []string{upper},
	})
	if err != nil {
		t.Fatalf("GetAddressUtxos failed: %v", err)
	}
	if len(reply.AddressUtxos) != 1 {
		t.Fatalf("expected 1 UTXO, got %d (%+v)", len(reply.AddressUtxos), reply.AddressUtxos)
	}
	if reply.AddressUtxos[0].Address != canon {
		t.Fatalf("expected canonical address %q, got %q", canon, reply.AddressUtxos[0].Address)
	}
}

func TestMempool6SendTransactionNoJsonQuotesAndUnavailableError(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, cache := testsetup()
	defer cache.Close()

	common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		t.Fatal("backend must not be called for nil or empty SendTransaction data")
		return nil, nil
	}
	for _, raw := range []*walletrpc.RawTransaction{nil, {}, {Data: []byte{}}} {
		if _, err := lwd.SendTransaction(context.Background(), raw); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("SendTransaction(%+v) = %v, want InvalidArgument", raw, err)
		}
	}

	wantTxid := strings.Repeat("ab", 32)
	common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(wantTxid)
	}
	resp, err := lwd.SendTransaction(context.Background(), &walletrpc.RawTransaction{Data: []byte{0x01, 0x02}})
	if err != nil {
		t.Fatalf("SendTransaction unexpected error: %v", err)
	}
	if resp.ErrorCode != 0 || resp.ErrorMessage != wantTxid {
		t.Fatalf("expected (0, %q), got (%d, %q)", wantTxid, resp.ErrorCode, resp.ErrorMessage)
	}

	common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		return nil, &btcjson.RPCError{Code: -22, Message: "TX decode failed"}
	}
	resp, err = lwd.SendTransaction(context.Background(), &walletrpc.RawTransaction{Data: []byte{0x01, 0x02}})
	if err != nil {
		t.Fatalf("SendTransaction unexpected error on RPCError: %v", err)
	}
	if resp.ErrorCode != -22 || resp.ErrorMessage != "TX decode failed" {
		t.Fatalf("expected (-22, TX decode failed), got %+v", resp)
	}

	common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("connection refused")
	}
	_, err = lwd.SendTransaction(context.Background(), &walletrpc.RawTransaction{Data: []byte{0x01, 0x02}})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("expected codes.Unavailable on transport failure, got %v (code=%v)", err, status.Code(err))
	}
}
