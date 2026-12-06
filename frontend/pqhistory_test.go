// Copyright (c) 2019-2020 The Zcash developers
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
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pqHistoryStream collects the rows a GetPqReceiverHistory call sends.
type pqHistoryStream struct {
	walletrpc.CompactTxStreamer_GetPqReceiverHistoryServer
	rows []*walletrpc.RawTransaction
}

func (s *pqHistoryStream) Context() context.Context { return context.Background() }

func (s *pqHistoryStream) Send(row *walletrpc.RawTransaction) error {
	s.rows = append(s.rows, row)
	return nil
}

// pqTestTx is a mined transaction in the test chain.
type pqTestTx struct {
	id     byte // txid is 32 copies of id
	height uint64
	spends []pqOutpoint
	pays   [][]byte // commitments of format 0, scheme 1 outputs
}

func (tx pqTestTx) txid() []byte { return bytes.Repeat([]byte{tx.id}, 32) }

// raw encodes tx as a v7 transaction whose transparent bundle holds only its
// PQ inputs and outputs.
func (tx pqTestTx) raw() []byte {
	var effect []byte
	effect = append(effect, 0) // tx_in_count
	effect = append(effect, 0) // tx_out_count
	effect = append(effect, byte(len(tx.spends)))
	for _, in := range tx.spends {
		effect = append(effect, in.txid[:]...)
		effect = binary.LittleEndian.AppendUint32(effect, in.index)
		effect = binary.LittleEndian.AppendUint32(effect, 0xFFFFFFFF)
	}
	effect = append(effect, byte(len(tx.pays)))
	for _, c := range tx.pays {
		effect = binary.LittleEndian.AppendUint64(effect, 1000)
		effect = append(effect, 0, 1)
		effect = append(effect, c...)
	}
	if len(tx.spends) > 0 {
		effect = binary.LittleEndian.AppendUint32(effect, 0) // lock_time
	}
	b := binary.LittleEndian.AppendUint32(nil, 1<<31|parser.ZIP248_TX_VERSION)
	b = binary.LittleEndian.AppendUint32(b, parser.ZIP248_VERSION_GROUP_ID)
	b = binary.LittleEndian.AppendUint32(b, 0x8787A320) // nConsensusBranchId
	b = binary.LittleEndian.AppendUint32(b, 0)          // nExpiryHeight
	b = append(b, 0)                                    // no value pool deltas
	b = append(b, 1, 0, 0, byte(len(effect)))           // one transparent effect bundle
	b = append(b, effect...)
	return append(b, 0) // no auth bundles
}

// compact returns tx as the block cache stores it.
func (tx pqTestTx) compact() *walletrpc.CompactTx {
	c := &walletrpc.CompactTx{Txid: tx.txid()}
	for _, in := range tx.spends {
		c.PqVin = append(c.PqVin, &walletrpc.CompactTxIn{PrevoutTxid: append([]byte{}, in.txid[:]...), PrevoutIndex: in.index})
	}
	for j, commitment := range tx.pays {
		c.PqVout = append(c.PqVout, &walletrpc.CompactPqTxOut{Index: uint32(j), Value: 1000, Format: 0, Scheme: 1, Commitment: commitment})
	}
	return c
}

func pqOut(tx pqTestTx, index uint32) pqOutpoint {
	var p pqOutpoint
	copy(p.txid[:], tx.txid())
	p.index = index
	return p
}

// pqTestHash is the hash, in protocol order, of the test chain's block at height.
func pqTestHash(fork byte, height uint64) []byte {
	h := make([]byte, 32)
	binary.LittleEndian.PutUint64(h, height)
	h[31] = fork
	return h
}

var (
	pqReceiver = bytes.Repeat([]byte{0xAA}, 32)
	pqOther    = bytes.Repeat([]byte{0xBB}, 32)

	// A coin paid to the receiver at height 10, before the requested ranges.
	pqEarly = pqTestTx{id: 1, height: 10, pays: [][]byte{pqReceiver}}
	// Spends the early coin, so the index lists it, but it must be left out.
	pqSpendEarly = pqTestTx{id: 2, height: 30, spends: []pqOutpoint{pqOut(pqEarly, 0)}, pays: [][]byte{pqOther}}
	// A payment read from the index.
	pqPay = pqTestTx{id: 3, height: 40, pays: [][]byte{pqOther, pqReceiver}}
	// In the tail: spends the indexed payment and pays the receiver again.
	pqSpendAndPay = pqTestTx{id: 4, height: 160, spends: []pqOutpoint{pqOut(pqPay, 1)}, pays: [][]byte{pqReceiver}}
	// In the tail and unrelated.
	pqUnrelated = pqTestTx{id: 5, height: 170, pays: [][]byte{pqOther}}
	// In the tail: spends the tail payment.
	pqSpendTail = pqTestTx{id: 6, height: 200, spends: []pqOutpoint{pqOut(pqSpendAndPay, 0)}}

	pqChain = []pqTestTx{pqEarly, pqSpendEarly, pqPay, pqSpendAndPay, pqUnrelated, pqSpendTail}
)

const (
	pqTestTip       = 250
	pqTestTailStart = pqTestTip - pqHistoryTail + 1
)

// pqHistorySetup returns a streamer whose cache holds the tail blocks of the
// test chain, and installs a node stub that serves the chain. Each call to
// boundaryFork picks the fork byte of the hash that getblockhash returns.
func pqHistorySetup(t *testing.T, boundaryFork func() byte, rawHeight func(pqTestTx) int64) *lwdStreamer {
	t.Helper()
	cache := common.NewBlockCache(t.TempDir(), unitTestChain, pqTestTailStart, 0)
	t.Cleanup(cache.Close)
	for h := uint64(pqTestTailStart); h <= pqTestTip; h++ {
		block := &walletrpc.CompactBlock{Height: h, Hash: pqTestHash(0, h), PrevHash: pqTestHash(0, h-1)}
		for _, tx := range pqChain {
			if tx.height == h {
				block.Vtx = append(block.Vtx, tx.compact())
			}
		}
		if err := cache.Add(int(h), block); err != nil {
			t.Fatal(err)
		}
	}
	common.SetPQSupport("turegtest", true)
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getblockhash":
			var h uint64
			if err := json.Unmarshal(params[0], &h); err != nil {
				t.Fatal(err)
			}
			return json.Marshal(hex.EncodeToString(hash32.ReverseSlice(pqTestHash(boundaryFork(), h))))
		case "getaddresstxids":
			var req common.ZcashdRpcRequestGetaddresstxids
			if err := json.Unmarshal(params[0], &req); err != nil {
				t.Fatal(err)
			}
			if req.End == 0 || req.End >= pqTestTailStart {
				t.Fatalf("index read must stop below the tail, got end %d", req.End)
			}
			// The node lists every transaction that pays or spends from the
			// receiver's key, including spends of coins from before the range.
			var txids []string
			for _, tx := range []pqTestTx{pqEarly, pqSpendEarly, pqPay, pqSpendAndPay, pqSpendTail} {
				if tx.height >= req.Start && tx.height <= req.End {
					txids = append(txids, hex.EncodeToString(hash32.ReverseSlice(tx.txid())))
				}
			}
			return json.Marshal(txids)
		case "getrawtransaction":
			var txidHex string
			if err := json.Unmarshal(params[0], &txidHex); err != nil {
				t.Fatal(err)
			}
			for _, tx := range pqChain {
				if txidHex == hex.EncodeToString(hash32.ReverseSlice(tx.txid())) {
					if rawHeight(tx) == pqTxGone {
						return nil, &btcjson.RPCError{Code: btcjson.ErrRPCNoTxInfo, Message: "No such mempool or blockchain transaction"}
					}
					return json.Marshal(map[string]any{"hex": hex.EncodeToString(tx.raw()), "height": rawHeight(tx)})
				}
			}
			t.Fatalf("unknown txid %s", txidHex)
		}
		t.Fatalf("unexpected RPC %s", method)
		return nil, errors.New("unreachable")
	}
	return &lwdStreamer{cache: cache}
}

func pqRequest(start uint64) *walletrpc.PqReceiverHistoryRequest {
	return &walletrpc.PqReceiverHistoryRequest{
		Receiver: &walletrpc.PqOutputData{Format: 0, Scheme: 1, Commitment: pqReceiver},
		Range: &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: start},
			End:   &walletrpc.BlockID{Height: pqTestTip, Hash: pqTestHash(0, pqTestTip)},
		},
	}
}

func minedHeight(tx pqTestTx) int64 { return int64(tx.height) }

// pqTxGone makes the node stub answer that it has no such transaction.
const pqTxGone = -2

func sameChain() byte { return 0 }

func expectPqRows(t *testing.T, got []*walletrpc.RawTransaction, want ...pqTestTx) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d", len(got), len(want))
	}
	for i, tx := range want {
		if !bytes.Equal(got[i].Data, tx.raw()) || got[i].Height != tx.height {
			t.Fatalf("row %d is not transaction %d at height %d", i, tx.id, tx.height)
		}
	}
}

func TestGetPqReceiverHistoryIndexAndTail(t *testing.T) {
	defer resetGlobals()
	lwd := pqHistorySetup(t, sameChain, minedHeight)
	stream := &pqHistoryStream{}
	// The index covers heights 20 to 150 and the tail 151 to 250. The spend
	// of the coin from height 10 is listed by the index but left out, and the
	// transaction that both spends and pays the receiver is sent once.
	if err := lwd.GetPqReceiverHistory(pqRequest(20), stream); err != nil {
		t.Fatal(err)
	}
	expectPqRows(t, stream.rows, pqPay, pqSpendAndPay, pqSpendTail)
}

func TestGetPqReceiverHistoryTailOnly(t *testing.T) {
	defer resetGlobals()
	lwd := pqHistorySetup(t, sameChain, minedHeight)
	stream := &pqHistoryStream{}
	// A range inside the tail never reads the index (the stub fails if it does).
	// The tail transaction's spend of the earlier payment is out of range, but
	// its new payment is in range.
	if err := lwd.GetPqReceiverHistory(pqRequest(pqTestTailStart), stream); err != nil {
		t.Fatal(err)
	}
	expectPqRows(t, stream.rows, pqSpendAndPay, pqSpendTail)
}

func TestGetPqReceiverHistoryAborts(t *testing.T) {
	calls := 0
	tests := []struct {
		name      string
		boundary  func() byte
		height    func(pqTestTx) int64
		changeEnd bool
	}{
		{name: "requested end block not on chain", boundary: sameChain, height: minedHeight, changeEnd: true},
		{name: "boundary block changes during index read", boundary: func() byte {
			calls++
			if calls > 1 {
				return 1
			}
			return 0
		}, height: minedHeight},
		{name: "indexed transaction moved out of range", boundary: sameChain, height: func(tx pqTestTx) int64 {
			if tx.id == pqPay.id {
				return pqTestTailStart
			}
			return int64(tx.height)
		}},
		{name: "indexed transaction no longer known", boundary: sameChain, height: func(tx pqTestTx) int64 {
			if tx.id == pqPay.id {
				return pqTxGone
			}
			return int64(tx.height)
		}},
		{name: "tail transaction no longer in its block", boundary: sameChain, height: func(tx pqTestTx) int64 {
			// The node reports -1 for a transaction mined only on a side chain.
			if tx.id == pqSpendTail.id {
				return -1
			}
			return int64(tx.height)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer resetGlobals()
			calls = 0
			lwd := pqHistorySetup(t, tt.boundary, tt.height)
			req := pqRequest(20)
			if tt.changeEnd {
				req.Range.End.Hash = pqTestHash(1, pqTestTip)
			}
			stream := &pqHistoryStream{}
			err := lwd.GetPqReceiverHistory(req, stream)
			if status.Code(err) != codes.Aborted {
				t.Fatalf("got %v, want Aborted", err)
			}
		})
	}
}

func TestGetPqReceiverHistoryRejects(t *testing.T) {
	defer resetGlobals()
	lwd := pqHistorySetup(t, sameChain, minedHeight)

	badScheme := pqRequest(20)
	badScheme.Receiver.Scheme = 2
	startHash := pqRequest(20)
	startHash.Range.Start.Hash = pqTestHash(0, 20)
	filtered := pqRequest(20)
	filtered.Range.PoolTypes = []walletrpc.PoolType{walletrpc.PoolType_TRANSPARENT}
	backwards := pqRequest(pqTestTip + 1)
	noHash := pqRequest(20)
	noHash.Range.End.Hash = nil
	for _, req := range []*walletrpc.PqReceiverHistoryRequest{badScheme, startHash, filtered, backwards, noHash} {
		if err := lwd.GetPqReceiverHistory(req, &pqHistoryStream{}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("got %v, want InvalidArgument", err)
		}
	}

	common.SetPQSupport("", false)
	if err := lwd.GetPqReceiverHistory(pqRequest(20), &pqHistoryStream{}); status.Code(err) != codes.Unimplemented {
		t.Fatalf("got %v, want Unimplemented", err)
	}
}
