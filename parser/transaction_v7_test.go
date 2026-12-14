// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package parser

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/zcash/lightwalletd/hash32"
)

// Registered effect-less ZIP 248 bundle type used in test fixtures.
const bundleTypeNSM = 6

type v7TestDelta struct {
	bundleType, variant int
	value               int64
}

type v7TestBundle struct {
	bundleType, variant int
	data                []byte
}

type v7TestLockboxDeposit struct {
	lockboxID int
	value     uint64
}

type v7TestMinerSignal struct {
	code    byte
	support byte
}

func appendCompactSize(b []byte, n int) []byte {
	switch {
	case n < 253:
		return append(b, byte(n))
	case n <= 0xFFFF:
		return binary.LittleEndian.AppendUint16(append(b, 253), uint16(n))
	default:
		return binary.LittleEndian.AppendUint32(append(b, 254), uint32(n))
	}
}

// buildV7Tx encodes a ZIP 248 v7 transaction (16-byte common header followed
// by mValuePoolDeltas, mEffectBundles, and mAuthBundles). It intentionally
// omits validation so tests can construct malformed transactions.
func buildV7Tx(branchID uint32, deltas []v7TestDelta, effects, auths []v7TestBundle) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 1<<31|ZIP248_TX_VERSION)
	b = binary.LittleEndian.AppendUint32(b, ZIP248_VERSION_GROUP_ID)
	b = binary.LittleEndian.AppendUint32(b, branchID)
	b = binary.LittleEndian.AppendUint32(b, 100) // nExpiryHeight
	b = appendCompactSize(b, len(deltas))
	for _, d := range deltas {
		b = appendCompactSize(appendCompactSize(b, d.bundleType), d.variant)
		b = binary.LittleEndian.AppendUint64(b, uint64(d.value))
	}
	for _, m := range [][]v7TestBundle{effects, auths} {
		b = appendCompactSize(b, len(m))
		for _, e := range m {
			b = appendCompactSize(appendCompactSize(b, e.bundleType), e.variant)
			b = append(appendCompactSize(b, len(e.data)), e.data...)
		}
	}
	return b
}

func appendV7Inputs(b []byte, ins []txIn) []byte {
	b = appendCompactSize(b, len(ins))
	for _, in := range ins {
		b = append(b, hash32.ToSlice(in.PrevTxHash)...)
		b = binary.LittleEndian.AppendUint32(b, in.PrevTxOutIndex)
		b = binary.LittleEndian.AppendUint32(b, 0xFFFFFFFF) // nSequence
	}
	return b
}

// v7TransparentEffectsWithPQ encodes ZIP 248 Transparent Effecting Data with
// post-quantum inputs and outputs (ZIP 273), including the trailing 4-byte
// lock_time iff len(ins)+len(pqIns) > 0.
func v7TransparentEffectsWithPQ(ins []txIn, outs []txOut, pqIns []txIn, pqOuts []pqTxOut, lockTime uint32) []byte {
	b := appendV7Inputs(nil, ins)
	b = appendCompactSize(b, len(outs))
	for _, o := range outs {
		b = binary.LittleEndian.AppendUint64(b, o.Value)
		b = append(appendCompactSize(b, len(o.Script)), o.Script...)
	}
	b = appendV7Inputs(b, pqIns)
	b = appendCompactSize(b, len(pqOuts))
	for _, o := range pqOuts {
		b = binary.LittleEndian.AppendUint64(b, o.Value)
		b = append(b, o.Format, o.Scheme)
		b = append(b, o.Commitment...)
	}
	if len(ins)+len(pqIns) > 0 {
		b = binary.LittleEndian.AppendUint32(b, lockTime)
	}
	return b
}

// v7TransparentEffects encodes a legacy-only v7 transparent bundle
// (empty PQ input and output lists).
func v7TransparentEffects(ins []txIn, outs []txOut, lockTime uint32) []byte {
	return v7TransparentEffectsWithPQ(ins, outs, nil, nil, lockTime)
}

// v7CoinbaseEffects encodes ZIP 248 Coinbase Effecting Data, including
// mLockboxDeposits, coinbaseData, vMinerSignals, and pollDigest (iff signals
// are present).
func v7CoinbaseEffects(
	height uint32,
	subsidy uint64,
	deposits []v7TestLockboxDeposit,
	coinbaseData []byte,
	signals []v7TestMinerSignal,
	pollDigest []byte,
) []byte {
	b := binary.LittleEndian.AppendUint32(nil, height)
	b = binary.LittleEndian.AppendUint64(b, subsidy)
	b = appendCompactSize(b, len(deposits))
	for _, d := range deposits {
		b = appendCompactSize(b, d.lockboxID)
		b = binary.LittleEndian.AppendUint64(b, d.value)
	}
	b = append(appendCompactSize(b, len(coinbaseData)), coinbaseData...)
	b = appendCompactSize(b, len(signals))
	for _, sig := range signals {
		b = append(b, sig.code, sig.support)
	}
	if len(signals) > 0 {
		b = append(b, pollDigest...)
	}
	return b
}

func v7SaplingEffects(spends, outputs int) []byte {
	b := appendCompactSize(nil, spends)
	for i := 0; i < spends; i++ {
		b = append(b, bytes.Repeat([]byte{byte(0x10 + i)}, 32)...) // cv
		b = append(b, bytes.Repeat([]byte{byte(0x20 + i)}, 32)...) // nullifier
		b = append(b, bytes.Repeat([]byte{byte(0x30 + i)}, 32)...) // rk
	}
	b = appendCompactSize(b, outputs)
	for i := 0; i < outputs; i++ {
		b = append(b, bytes.Repeat([]byte{byte(0x40 + i)}, 32)...)  // cv
		b = append(b, bytes.Repeat([]byte{byte(0x50 + i)}, 32)...)  // cmu
		b = append(b, bytes.Repeat([]byte{byte(0x60 + i)}, 32)...)  // ephemeralKey
		b = append(b, bytes.Repeat([]byte{byte(0x70 + i)}, 580)...) // encCiphertext
		b = append(b, bytes.Repeat([]byte{byte(0x80 + i)}, 80)...)  // outCiphertext
	}
	return b
}

func v7OrchardEffects(actions int, flags byte) []byte {
	b := appendCompactSize(nil, actions)
	for i := 0; i < actions; i++ {
		b = append(b, bytes.Repeat([]byte{byte(0x11 + i)}, 32)...)  // cv
		b = append(b, bytes.Repeat([]byte{byte(0x22 + i)}, 32)...)  // nullifier
		b = append(b, bytes.Repeat([]byte{byte(0x33 + i)}, 32)...)  // rk
		b = append(b, bytes.Repeat([]byte{byte(0x44 + i)}, 32)...)  // cmx
		b = append(b, bytes.Repeat([]byte{byte(0x55 + i)}, 32)...)  // ephemeralKey
		b = append(b, bytes.Repeat([]byte{byte(0x66 + i)}, 580)...) // encCiphertext
		b = append(b, bytes.Repeat([]byte{byte(0x77 + i)}, 80)...)  // outCiphertext
	}
	if actions > 0 {
		b = append(b, flags)
	}
	return b
}

func fillHash32(b byte) hash32.T {
	return hash32.FromSlice(bytes.Repeat([]byte{b}, 32))
}

func parseV7Tx(t testing.TB, raw []byte) *Transaction {
	t.Helper()
	tx := NewTransaction()
	rest, err := tx.ParseFromSlice(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(rest) != 0 {
		t.Fatalf("expected 0 trailing bytes, got %d", len(rest))
	}
	if !bytes.Equal(tx.Bytes(), raw) {
		t.Fatal("rawBytes does not match parsed transaction bytes")
	}
	return tx
}

func expectV7Error(t *testing.T, raw []byte, want string) {
	t.Helper()
	_, err := NewTransaction().ParseFromSlice(raw)
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not contain %q", err, want)
	}
}

const (
	v7TestBranchID   uint32 = 0xFFFFFFFE
	v7SampleLockTime uint32 = 2_999_990
	v7SampleHeight   uint32 = 3_500_000
	v7SampleSubsidy  uint64 = 156_250_000
)

var (
	v7SampleIn   = []txIn{{PrevTxHash: fillHash32(0x01), PrevTxOutIndex: 2}}
	v7SampleOut  = []txOut{{Value: 300, Script: []byte{0x51}}, {Value: 200, Script: []byte{0x52, 0x53}}}
	v7SampleAuth = []byte{0x01, 0x00, 0x01, 0x51}
)

type v7ReferenceVectorFile struct {
	Source  string `json:"source"`
	Vectors []struct {
		Name              string `json:"name"`
		ConsensusBranchID string `json:"consensusBranchId"`
		Coinbase          bool   `json:"coinbase"`
		TxInCount         int    `json:"txInCount"`
		TxOutCount        int    `json:"txOutCount"`
		PqInCount         int    `json:"pqInCount"`
		PqOutCount        int    `json:"pqOutCount"`
		SaplingSpends     int    `json:"saplingSpends"`
		SaplingOutputs    int    `json:"saplingOutputs"`
		OrchardActions    int    `json:"orchardActions"`
		IronwoodActions   int    `json:"ironwoodActions"`
		Tx                string `json:"tx"`
	} `json:"vectors"`
	StockZip248OutputsOnly struct {
		Source string `json:"source"`
		Tx     string `json:"tx"`
	} `json:"stockZip248OutputsOnly"`
}

func loadV7ReferenceVectors(t testing.TB) v7ReferenceVectorFile {
	t.Helper()
	data, err := os.ReadFile("../testdata/tx_v7.json")
	if err != nil {
		t.Fatal(err)
	}
	var f v7ReferenceVectorFile
	if err := json.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) == 0 {
		t.Fatal("testdata/tx_v7.json has no vectors")
	}
	return f
}

func TestZip248V7ReferenceVectors(t *testing.T) {
	file := loadV7ReferenceVectors(t)
	for _, v := range file.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			raw, err := hex.DecodeString(v.Tx)
			if err != nil {
				t.Fatal(err)
			}
			wantBranch, err := strconv.ParseUint(v.ConsensusBranchID, 0, 32)
			if err != nil {
				t.Fatal(err)
			}
			tx := parseV7Tx(t, raw)
			if !tx.isZip248V7() {
				t.Fatal("expected isZip248V7() to be true")
			}
			if tx.consensusBranchID != uint32(wantBranch) {
				t.Errorf("consensusBranchID: have 0x%08X, want 0x%08X", tx.consensusBranchID, wantBranch)
			}
			if tx.isCoinbase() != v.Coinbase {
				t.Errorf("isCoinbase: have %v, want %v", tx.isCoinbase(), v.Coinbase)
			}
			if len(tx.pqInputs) != v.PqInCount {
				t.Errorf("pqInputs: have %d, want %d", len(tx.pqInputs), v.PqInCount)
			}
			if len(tx.pqOutputs) != v.PqOutCount {
				t.Errorf("pqOutputs: have %d, want %d", len(tx.pqOutputs), v.PqOutCount)
			}
			if v.Name == "pq_mixed" {
				wantPQIns := []txIn{
					{PrevTxHash: fillHash32(0x02), PrevTxOutIndex: 5},
					{PrevTxHash: fillHash32(0x03), PrevTxOutIndex: 1},
				}
				for i, want := range wantPQIns {
					if i >= len(tx.pqInputs) {
						break
					}
					got := tx.pqInputs[i]
					if got.PrevTxHash != want.PrevTxHash || got.PrevTxOutIndex != want.PrevTxOutIndex {
						t.Errorf("pqInputs[%d]: have %+v, want %+v", i, got, want)
					}
				}
				wantPQOuts := []pqTxOut{
					{Value: 400, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{0x11}, 32)},
					{Value: 600, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{0x22}, 32)},
				}
				for i, want := range wantPQOuts {
					if i >= len(tx.pqOutputs) {
						break
					}
					got := tx.pqOutputs[i]
					if got.Value != want.Value || got.Format != want.Format || got.Scheme != want.Scheme || !bytes.Equal(got.Commitment, want.Commitment) {
						t.Errorf("pqOutputs[%d]: have {Value:%d Format:%d Scheme:%d Commitment:%x}, want {Value:%d Format:%d Scheme:%d Commitment:%x}",
							i, got.Value, got.Format, got.Scheme, got.Commitment,
							want.Value, want.Format, want.Scheme, want.Commitment)
					}
				}
			}
			compact := tx.ToCompact(0)
			if v.Coinbase && compact.Fee != 0 {
				t.Errorf("coinbase compact fee: have %d, want 0", compact.Fee)
			}
			if len(compact.Vin) != v.TxInCount {
				t.Errorf("vin: have %d, want %d", len(compact.Vin), v.TxInCount)
			}
			if len(compact.Vout) != v.TxOutCount {
				t.Errorf("vout: have %d, want %d", len(compact.Vout), v.TxOutCount)
			}
			if len(compact.Spends) != v.SaplingSpends {
				t.Errorf("sapling spends: have %d, want %d", len(compact.Spends), v.SaplingSpends)
			}
			if len(compact.Outputs) != v.SaplingOutputs {
				t.Errorf("sapling outputs: have %d, want %d", len(compact.Outputs), v.SaplingOutputs)
			}
			if len(compact.Actions) != v.OrchardActions {
				t.Errorf("orchard actions: have %d, want %d", len(compact.Actions), v.OrchardActions)
			}
			if len(compact.IronwoodActions) != v.IronwoodActions {
				t.Errorf("ironwood actions: have %d, want %d", len(compact.IronwoodActions), v.IronwoodActions)
			}
		})
	}

	// Explicit wire-compatibility boundary: an unamended ZIP 248 outputs-only
	// transparent bundle lacks pq_in_count and pq_out_count and must fail.
	t.Run("rejects_unamended_zip248_outputs_only", func(t *testing.T) {
		raw, err := hex.DecodeString(file.StockZip248OutputsOnly.Tx)
		if err != nil {
			t.Fatal(err)
		}
		expectV7Error(t, raw, "could not read pq_in_count")
	})
}

func TestZip248V7FullTransactionAndCompact(t *testing.T) {
	raw := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{
			{bundleTypeTransparent, 0, 1000},
			{bundleTypeSapling, 0, -200},
			{bundleTypeOrchard, 0, -300},
			{bundleTypeIronwood, 0, -400},
			{bundleTypeFee, 0, -100},
		},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut, v7SampleLockTime)},
			{bundleTypeSapling, 0, v7SaplingEffects(1, 2)},
			{bundleTypeOrchard, 0, v7OrchardEffects(1, 0x03)},
			{bundleTypeIronwood, 0, v7OrchardEffects(2, 0x07)},
		},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7SampleAuth},
			{bundleTypeSapling, 0, []byte{0xaa, 0xbb}},
			{bundleTypeOrchard, 0, []byte{0xcc}},
			{bundleTypeIronwood, 0, []byte{0xdd, 0xee, 0xff}},
		},
	)
	trailing := []byte{0xde, 0xad}
	tx := NewTransaction()
	rest, err := tx.ParseFromSlice(append(append([]byte{}, raw...), trailing...))
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if !bytes.Equal(rest, trailing) {
		t.Fatalf("trailing bytes mismatch: have %x, want %x", rest, trailing)
	}
	if !bytes.Equal(tx.Bytes(), raw) {
		t.Fatal("rawBytes does not match consumed bytes")
	}
	if !tx.isZip248V7() {
		t.Fatal("expected isZip248V7() to be true")
	}
	if tx.consensusBranchID != v7TestBranchID {
		t.Fatalf("consensusBranchID: have 0x%08X, want 0x%08X", tx.consensusBranchID, v7TestBranchID)
	}
	if tx.SaplingOutputsCount() != 2 || tx.OrchardActionsCount() != 1 || tx.IronwoodActionsCount() != 2 {
		t.Fatalf("unexpected shielded counts: sapling=%d orchard=%d ironwood=%d",
			tx.SaplingOutputsCount(), tx.OrchardActionsCount(), tx.IronwoodActionsCount())
	}

	compact := tx.ToCompact(3)
	if compact.Index != 3 {
		t.Fatalf("compact index: have %d, want 3", compact.Index)
	}
	if len(compact.Vin) != 1 || !bytes.Equal(compact.Vin[0].PrevoutTxid, hash32.ToSlice(v7SampleIn[0].PrevTxHash)) ||
		compact.Vin[0].PrevoutIndex != v7SampleIn[0].PrevTxOutIndex {
		t.Fatalf("unexpected compact vin: %+v", compact.Vin)
	}
	if len(compact.Vout) != 2 || compact.Vout[0].Value != 300 || !bytes.Equal(compact.Vout[0].ScriptPubKey, []byte{0x51}) {
		t.Fatalf("unexpected compact vout: %+v", compact.Vout)
	}
	if len(compact.Spends) != 1 || !bytes.Equal(compact.Spends[0].Nf, bytes.Repeat([]byte{0x20}, 32)) {
		t.Fatalf("unexpected compact sapling spends: %+v", compact.Spends)
	}
	if len(compact.Outputs) != 2 || len(compact.Outputs[0].Ciphertext) != 52 ||
		!bytes.Equal(compact.Outputs[0].Cmu, bytes.Repeat([]byte{0x50}, 32)) {
		t.Fatalf("unexpected compact sapling outputs: %+v", compact.Outputs)
	}
	if len(compact.Actions) != 1 || len(compact.Actions[0].Ciphertext) != 52 ||
		!bytes.Equal(compact.Actions[0].Nullifier, bytes.Repeat([]byte{0x22}, 32)) {
		t.Fatalf("unexpected compact orchard actions: %+v", compact.Actions)
	}
	if len(compact.IronwoodActions) != 2 || len(compact.IronwoodActions[1].Ciphertext) != 52 ||
		!bytes.Equal(compact.IronwoodActions[1].Cmx, bytes.Repeat([]byte{0x45}, 32)) {
		t.Fatalf("unexpected compact ironwood actions: %+v", compact.IronwoodActions)
	}
}

func TestZip248V7AcceptsOtherConsensusBranchID(t *testing.T) {
	const futureBranchID uint32 = 0x4C89A1F3
	raw := buildV7Tx(
		futureBranchID,
		nil,
		[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut, 0)}},
		nil,
	)
	tx := parseV7Tx(t, raw)
	if tx.consensusBranchID != futureBranchID {
		t.Fatalf("consensusBranchID: have 0x%08X, want 0x%08X", tx.consensusBranchID, futureBranchID)
	}
}

func TestZip248V7ReceiverReuseClearsPriorState(t *testing.T) {
	// Reusing a Transaction receiver across two ParseFromSlice calls must not
	// leak bundles or coinbase state from the first transaction.
	first := buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{
			{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)},
			{bundleTypeSapling, 0, v7SaplingEffects(1, 1)},
			{bundleTypeOrchard, 0, v7OrchardEffects(1, 0x03)},
			{bundleTypeIronwood, 0, v7OrchardEffects(1, 0x07)},
		},
		nil,
	)
	second := buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut[:1], v7SampleLockTime)},
		},
		nil,
	)

	tx := NewTransaction()
	if _, err := tx.ParseFromSlice(first); err != nil {
		t.Fatalf("parse first: %v", err)
	}
	if _, err := tx.ParseFromSlice(second); err != nil {
		t.Fatalf("parse second: %v", err)
	}
	if tx.isCoinbase() || tx.hasCoinbaseBundle || tx.coinbaseHeight != 0 {
		t.Fatalf("stale coinbase state after reuse: has=%v height=%d", tx.hasCoinbaseBundle, tx.coinbaseHeight)
	}
	c := tx.ToCompact(0)
	if len(c.Spends)+len(c.Outputs)+len(c.Actions)+len(c.IronwoodActions) != 0 {
		t.Fatalf("stale shielded data after reuse: %+v", c)
	}
	if len(c.Vin) != 1 || len(c.Vout) != 1 {
		t.Fatalf("unexpected transparent fields after reuse: vin=%d vout=%d", len(c.Vin), len(c.Vout))
	}

	// Reusing a Block receiver must reset its cached height.
	blockA := append(append(minimalBlockHeader(), 0x01), buildV7Tx(
		v7TestBranchID, nil,
		[]v7TestBundle{{bundleTypeCoinbase, 0, v7CoinbaseEffects(100, v7SampleSubsidy, nil, nil, nil, nil)}},
		nil,
	)...)
	blockB := append(append(minimalBlockHeader(), 0x01), buildV7Tx(
		v7TestBranchID, nil,
		[]v7TestBundle{{bundleTypeCoinbase, 0, v7CoinbaseEffects(200, v7SampleSubsidy, nil, nil, nil, nil)}},
		nil,
	)...)
	b := NewBlock()
	if _, err := b.ParseFromSlice(blockA); err != nil {
		t.Fatal(err)
	}
	if h := b.GetHeight(); h != 100 {
		t.Fatalf("block A height: have %d, want 100", h)
	}
	if _, err := b.ParseFromSlice(blockB); err != nil {
		t.Fatal(err)
	}
	if h := b.GetHeight(); h != 200 {
		t.Fatalf("block B height after reuse: have %d, want 200", h)
	}
}

func TestZip248V7TransparentLockTimePresence(t *testing.T) {
	// Inputs-only: lock_time MUST be present.
	inputsOnly := v7TransparentEffects(v7SampleIn, nil, v7SampleLockTime)
	tx := parseV7Tx(t, buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, inputsOnly}}, nil))
	if len(tx.transparentInputs) != 1 || len(tx.transparentOutputs) != 0 {
		t.Fatalf("unexpected counts: in=%d out=%d", len(tx.transparentInputs), len(tx.transparentOutputs))
	}
	// Dropping lock_time from an inputs-only bundle must fail.
	expectV7Error(t,
		buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, inputsOnly[:len(inputsOnly)-4]}}, nil),
		"could not skip lock_time",
	)

	// Outputs-only: lock_time MUST be omitted.
	outputsOnly := v7TransparentEffects(nil, v7SampleOut, 0)
	tx = parseV7Tx(t, buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, outputsOnly}}, nil))
	if len(tx.transparentInputs) != 0 || len(tx.transparentOutputs) != 2 {
		t.Fatalf("unexpected counts: in=%d out=%d", len(tx.transparentInputs), len(tx.transparentOutputs))
	}
	// Appending a lock_time to an outputs-only bundle must fail as trailing bytes.
	withExtraLockTime := binary.LittleEndian.AppendUint32(append([]byte{}, outputsOnly...), 0)
	expectV7Error(t,
		buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, withExtraLockTime}}, nil),
		"trailing bytes in v7 transparent bundle",
	)
}

func TestZip248V7CoinbaseVariants(t *testing.T) {
	pollDigest := bytes.Repeat([]byte{0xab}, 16)
	cases := []struct {
		name     string
		height   uint32
		deposits []v7TestLockboxDeposit
		data     []byte
		signals  []v7TestMinerSignal
	}{
		{
			name:   "minimal coinbase at height 1",
			height: 1,
		},
		{
			name:   "single lockbox deposit and coinbase data",
			height: v7SampleHeight,
			deposits: []v7TestLockboxDeposit{
				{lockboxID: 0, value: 18_750_000},
			},
			data: []byte("mined by test pool"),
		},
		{
			name:   "multiple lockbox deposits including multi-byte id, coinbase data, and miner signals",
			height: math.MaxUint32,
			deposits: []v7TestLockboxDeposit{
				{lockboxID: 0, value: 10_000_000},
				{lockboxID: 1, value: 5_000_000},
				{lockboxID: 300, value: 1},
			},
			data: bytes.Repeat([]byte{'z'}, 94),
			signals: []v7TestMinerSignal{
				{code: 0, support: 1},
				{code: 42, support: 2},
				{code: 255, support: 0},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cb := v7CoinbaseEffects(tc.height, v7SampleSubsidy, tc.deposits, tc.data, tc.signals, pollDigest)
			raw := buildV7Tx(
				v7TestBranchID,
				[]v7TestDelta{{bundleTypeTransparent, 0, -1000}, {bundleTypeCoinbase, 0, 1000}},
				[]v7TestBundle{
					{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut[:1], 0)},
					{bundleTypeCoinbase, 0, cb},
				},
				nil,
			)
			tx := parseV7Tx(t, raw)
			if !tx.isCoinbase() || !tx.hasCoinbaseBundle || tx.coinbaseHeight != tc.height {
				t.Fatalf("have (coinbase=%v, has=%v, height=%d), want (true, true, %d)",
					tx.isCoinbase(), tx.hasCoinbaseBundle, tx.coinbaseHeight, tc.height)
			}
		})
	}
}

func TestZip248V7CoinbaseReferencePayloads(t *testing.T) {
	// Coinbase effecting bundle payloads pinned verbatim from
	// zakura-core/common@93ac1cef (after #807 mLockboxDeposits and #823
	// 0x8787_A320). Full transactions in common#823 also include draft PQ
	// transparent fields, so these tests wrap each reference coinbase payload
	// in a pure ZIP 248 v7 transaction.
	cases := []struct {
		name       string
		payloadHex string
		wantHeight uint32
	}{
		{
			name:       "common#807 empty deposits coinbase",
			payloadHex: "c1c62d00902f500900000000000000",
			wantHeight: 3_000_001,
		},
		{
			name: "common#807 multi-deposit coinbase with data and miner signals",
			payloadHex: "c0c62d00902f5009000000000200301a1e01000000000108af2f0000000000" +
				"222f7a616b7572613a312e392e302f205a495020323438207465737420766563746f72" +
				"0301020700c8ff5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a5a",
			wantHeight: 3_000_000,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := hex.DecodeString(tc.payloadHex)
			if err != nil {
				t.Fatalf("decode payload hex: %v", err)
			}
			raw := buildV7Tx(
				v7TestBranchID,
				[]v7TestDelta{{bundleTypeTransparent, 0, -1000}, {bundleTypeCoinbase, 0, 1000}},
				[]v7TestBundle{
					{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut[:1], 0)},
					{bundleTypeCoinbase, 0, payload},
				},
				nil,
			)
			tx := parseV7Tx(t, raw)
			if !tx.isCoinbase() || !tx.hasCoinbaseBundle || tx.coinbaseHeight != tc.wantHeight {
				t.Fatalf("have (coinbase=%v, has=%v, height=%d), want (true, true, %d)",
					tx.isCoinbase(), tx.hasCoinbaseBundle, tx.coinbaseHeight, tc.wantHeight)
			}
		})
	}
}

func TestZip248V7SkipsUnknownAndOpaqueBundles(t *testing.T) {
	opaque := []byte{0xde, 0xad, 0xbe, 0xef}
	raw := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{
			{bundleTypeTransparent, 0, -1000},
			{bundleTypeFee, 0, 500},
			{bundleTypeNSM, 0, 100},
			{7, 0, 100},
			{8, 3, 200},
			{1000, 0, 100},
		},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut, 0)},
			{bundleTypeFee, 0, opaque},
			{bundleTypeNSM, 0, opaque},
			{7, 0, opaque},
			{8, 3, opaque},
			{1000, 0, bytes.Repeat([]byte{0xff}, 300)},
		},
		[]v7TestBundle{
			{7, 0, opaque},
			{8, 3, opaque},
		},
	)
	tx := parseV7Tx(t, raw)
	if len(tx.transparentOutputs) != len(v7SampleOut) {
		t.Fatalf("transparent outputs: have %d, want %d", len(tx.transparentOutputs), len(v7SampleOut))
	}
}

func TestZip248V7RejectsMalformedTransactions(t *testing.T) {
	trOut := v7TransparentEffects(nil, v7SampleOut, 0)
	pollDigest := bytes.Repeat([]byte{0x11}, 16)

	badVersionGroup := buildV7Tx(v7TestBranchID, nil, nil, nil)
	binary.LittleEndian.PutUint32(badVersionGroup[4:8], 0x12345678)

	// Non-canonical CompactSize (0xfd 0x07 0x00 for value 7) as bundleType.
	nonCanonicalBundleType := append(
		buildV7Tx(v7TestBranchID, nil, nil, nil)[:17], // header + 0 deltas
		0x01,             // nEffectBundles = 1
		0xfd, 0x07, 0x00, // non-canonical bundleType = 7
		0x00, 0x00, // variant = 0, len = 0
		0x00, // nAuthBundles = 0
	)

	for _, tc := range []struct {
		name    string
		raw     []byte
		wantErr string
	}{
		{
			name:    "unknown version group ID",
			raw:     badVersionGroup,
			wantErr: "unknown transaction format",
		},
		{
			name:    "non-canonical CompactSize for bundleType",
			raw:     nonCanonicalBundleType,
			wantErr: "could not read mEffectBundles bundle identifier",
		},
		{
			name:    "unordered mValuePoolDeltas",
			raw:     buildV7Tx(v7TestBranchID, []v7TestDelta{{bundleTypeFee, 0, 1}, {bundleTypeTransparent, 0, -1}}, nil, nil),
			wantErr: "not in strictly increasing order",
		},
		{
			name:    "duplicate mValuePoolDeltas bundle type",
			raw:     buildV7Tx(v7TestBranchID, []v7TestDelta{{bundleTypeFee, 0, 1}, {bundleTypeFee, 0, 2}}, nil, nil),
			wantErr: "not in strictly increasing order",
		},
		{
			name:    "zero value pool delta",
			raw:     buildV7Tx(v7TestBranchID, []v7TestDelta{{bundleTypeFee, 0, 0}}, nil, nil),
			wantErr: "zero value",
		},
		{
			name:    "unordered mEffectBundles",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeSapling, 0, v7SaplingEffects(1, 0)}, {bundleTypeTransparent, 0, trOut}}, nil),
			wantErr: "not in strictly increasing order",
		},
		{
			name:    "duplicate mEffectBundles bundle type",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{9, 0, nil}, {9, 0, nil}}, nil),
			wantErr: "not in strictly increasing order",
		},
		{
			name:    "unordered mAuthBundles",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{8, 0, nil}, {9, 0, nil}}, []v7TestBundle{{9, 0, nil}, {8, 0, nil}}),
			wantErr: "not in strictly increasing order",
		},
		{
			name:    "inconsistent variant between deltas and effects",
			raw:     buildV7Tx(v7TestBranchID, []v7TestDelta{{9, 1, 5}}, []v7TestBundle{{9, 2, nil}}, nil),
			wantErr: "uses variants",
		},
		{
			name:    "inconsistent variant between deltas and auths",
			raw:     buildV7Tx(v7TestBranchID, []v7TestDelta{{9, 1, 5}}, []v7TestBundle{{9, 1, nil}}, []v7TestBundle{{9, 2, nil}}),
			wantErr: "uses variants",
		},
		{
			name:    "inconsistent variant between effects and auths",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{9, 1, nil}}, []v7TestBundle{{9, 2, nil}}),
			wantErr: "uses variants",
		},
		{
			name:    "authorizing bundle without effecting bundle",
			raw:     buildV7Tx(v7TestBranchID, nil, nil, []v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}}),
			wantErr: "has no effecting bundle",
		},
		{
			name:    "coinbase in mAuthBundles without coinbase effect",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, trOut}}, []v7TestBundle{{bundleTypeCoinbase, 0, []byte{0x00}}}),
			wantErr: "has no effecting bundle",
		},
		{
			name:    "unsupported transparent variant",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 1, trOut}}, nil),
			wantErr: "transparent bundle variant 1 is not supported",
		},
		{
			name:    "unsupported coinbase variant",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeCoinbase, 1, v7CoinbaseEffects(1, 1000, nil, nil, nil, nil)}}, nil),
			wantErr: "coinbase bundle variant 1 is not supported",
		},
		{
			name:    "unsupported Sapling variant",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeSapling, 1, v7SaplingEffects(1, 0)}}, nil),
			wantErr: "Sapling bundle variant 1 is not supported",
		},
		{
			name:    "unsupported Orchard variant",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeOrchard, 1, v7OrchardEffects(1, 0)}}, nil),
			wantErr: "Orchard bundle variant 1 is not supported",
		},
		{
			name:    "unsupported Ironwood variant",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeIronwood, 1, v7OrchardEffects(1, 0)}}, nil),
			wantErr: "Ironwood bundle variant 1 is not supported",
		},
		{
			name:    "empty transparent bundle",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, []byte{0x00, 0x00, 0x00, 0x00}}}, nil),
			wantErr: "empty v7 transparent bundle",
		},
		{
			name:    "transparent bundle missing pq_in_count",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, trOut[:len(trOut)-2]}}, nil),
			wantErr: "could not read pq_in_count",
		},
		{
			name:    "transparent bundle missing pq_out_count",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, []byte{0x00, 0x00, 0x00}}}, nil),
			wantErr: "could not read pq_out_count",
		},
		{
			name:    "empty Sapling bundle",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeSapling, 0, []byte{0x00, 0x00}}}, nil),
			wantErr: "empty v7 Sapling bundle",
		},
		{
			name:    "empty Orchard bundle",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeOrchard, 0, []byte{0x00}}}, nil),
			wantErr: "empty v7 Orchard bundle",
		},
		{
			name:    "empty Ironwood bundle",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeIronwood, 0, []byte{0x00}}}, nil),
			wantErr: "empty v7 Ironwood bundle",
		},
		{
			name:    "trailing bytes in Sapling bundle",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeSapling, 0, append(v7SaplingEffects(1, 0), 0x00)}}, nil),
			wantErr: "trailing bytes in v7 Sapling bundle",
		},
		{
			name:    "trailing bytes in Orchard bundle",
			raw:     buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeOrchard, 0, append(v7OrchardEffects(1, 0), 0x00)}}, nil),
			wantErr: "trailing bytes in v7 Orchard bundle",
		},
		{
			name: "coinbase duplicate lockboxId",
			raw: buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{
				bundleTypeCoinbase, 0,
				v7CoinbaseEffects(1, 1000, []v7TestLockboxDeposit{{0, 10}, {0, 20}}, nil, nil, nil),
			}}, nil),
			wantErr: "mLockboxDeposits lockboxId 0 is not in strictly increasing order",
		},
		{
			name: "coinbase descending lockboxId",
			raw: buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{
				bundleTypeCoinbase, 0,
				v7CoinbaseEffects(1, 1000, []v7TestLockboxDeposit{{2, 10}, {1, 20}}, nil, nil, nil),
			}}, nil),
			wantErr: "mLockboxDeposits lockboxId 1 is not in strictly increasing order",
		},
		{
			name: "coinbase zero lockbox deposit value",
			raw: buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{
				bundleTypeCoinbase, 0,
				v7CoinbaseEffects(1, 1000, []v7TestLockboxDeposit{{0, 0}}, nil, nil, nil),
			}}, nil),
			wantErr: "mLockboxDeposits has a zero value for lockboxId 0",
		},
		{
			name: "coinbase missing pollDigest when signals present",
			raw: buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{
				bundleTypeCoinbase, 0,
				v7CoinbaseEffects(1, 1000, nil, nil, []v7TestMinerSignal{{1, 1}}, nil),
			}}, nil),
			wantErr: "could not skip pollDigest",
		},
		{
			name: "coinbase unexpected pollDigest when no signals",
			raw: buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{
				bundleTypeCoinbase, 0,
				append(v7CoinbaseEffects(1, 1000, nil, nil, nil, nil), pollDigest...),
			}}, nil),
			wantErr: "trailing bytes in v7 coinbase bundle",
		},
		{
			name:    "bundle payload longer than transaction",
			raw:     append(buildV7Tx(v7TestBranchID, nil, nil, nil)[:17], 0x01, 0x09, 0x00, 0x05, 0xaa),
			wantErr: "could not read mEffectBundles payload",
		},
	} {
		t.Run(tc.name, func(t *testing.T) { expectV7Error(t, tc.raw, tc.wantErr) })
	}
}

func TestZip248V7RejectsOversizedCounts(t *testing.T) {
	huge := appendCompactSize(nil, 0x02000000)
	header := buildV7Tx(v7TestBranchID, nil, nil, nil)[:16]
	coinbasePrefix := binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(nil, 1), 1000)

	for _, tc := range []struct {
		name    string
		raw     []byte
		wantErr string
	}{
		{"mValuePoolDeltas", append(append([]byte{}, header...), huge...), "mValuePoolDeltas 33554432"},
		{"mEffectBundles", append(append(append([]byte{}, header...), 0x00), huge...), "mEffectBundles 33554432"},
		{"mAuthBundles", append(append(append([]byte{}, header...), 0x00, 0x00), huge...), "mAuthBundles 33554432"},
		{
			"transparent inputs",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, append(append([]byte{}, huge...), 0x00, 0x00, 0x00)}}, nil),
			"tx_in_count 33554432",
		},
		{
			"transparent outputs",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, append(append([]byte{0x00}, huge...), 0x00, 0x00)}}, nil),
			"tx_out_count 33554432",
		},
		{
			"PQ inputs",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, append(append([]byte{0x00, 0x00}, huge...), 0x00)}}, nil),
			"pq_in_count 33554432",
		},
		{
			"PQ outputs",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, append([]byte{0x00, 0x00, 0x00}, huge...)}}, nil),
			"pq_out_count 33554432",
		},
		{
			"lockbox deposits",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeCoinbase, 0, append(append([]byte{}, coinbasePrefix...), huge...)}}, nil),
			"nLockboxDeposits 33554432",
		},
		{
			"miner signals",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeCoinbase, 0, append(append(append([]byte{}, coinbasePrefix...), 0x00, 0x00), 0x10)}}, nil),
			"nMinerSignals 16 requires at least 32 bytes, but only 0 remain",
		},
		{
			"Sapling spends",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeSapling, 0, huge}}, nil),
			"nSpendsSapling 33554432",
		},
		{
			"Sapling outputs",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeSapling, 0, append([]byte{0x00}, huge...)}}, nil),
			"nOutputsSapling 33554432",
		},
		{
			"Orchard actions",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeOrchard, 0, huge}}, nil),
			"nActionsOrchard 33554432",
		},
		{
			"Ironwood actions",
			buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeIronwood, 0, huge}}, nil),
			"nActionsIronwood 33554432",
		},
	} {
		t.Run(tc.name, func(t *testing.T) { expectV7Error(t, tc.raw, tc.wantErr) })
	}
}

// Mirrors TestBoundsChecksAcceptMinimallySizedElements for v7 structures:
// feed minimally sized elements to ensure no minV7* bound is over-tightened.
func TestZip248V7BoundsChecksAcceptMinimallySizedElements(t *testing.T) {
	// Minimally sized spend tx: 10-byte delta, 40-byte input + 9-byte output +
	// 4-byte lock_time, and 3-byte opaque bundle entries.
	spendRaw := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{9, 0, 1}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(
				[]txIn{{PrevTxHash: fillHash32(0x00), PrevTxOutIndex: 0}},
				[]txOut{{Value: 0, Script: nil}},
				[]txIn{{PrevTxHash: fillHash32(0x01), PrevTxOutIndex: 0}},
				[]pqTxOut{{Value: 0, Format: 0, Scheme: 1, Commitment: make([]byte, 32)}},
				0,
			)},
			{9, 0, nil}, // 3-byte BundleData entry (type=9, variant=0, len=0)
		},
		[]v7TestBundle{{9, 0, nil}},
	)
	spendTx := parseV7Tx(t, spendRaw)
	if len(spendTx.transparentInputs) != 1 || len(spendTx.transparentOutputs) != 1 {
		t.Fatalf("unexpected spend parse result: in=%d out=%d",
			len(spendTx.transparentInputs), len(spendTx.transparentOutputs))
	}

	// Minimally sized coinbase tx: 9-byte lockbox deposit and 2-byte miner
	// signal (+ 16-byte pollDigest).
	coinbaseRaw := buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{
			{bundleTypeCoinbase, 0, v7CoinbaseEffects(
				1, 1,
				[]v7TestLockboxDeposit{{lockboxID: 0, value: 1}},
				nil,
				[]v7TestMinerSignal{{code: 0, support: 0}},
				make([]byte, 16),
			)},
		},
		nil,
	)
	cbTx := parseV7Tx(t, coinbaseRaw)
	if !cbTx.isCoinbase() || cbTx.coinbaseHeight != 1 {
		t.Fatalf("unexpected coinbase parse result: coinbase=%v height=%d", cbTx.isCoinbase(), cbTx.coinbaseHeight)
	}
}

func TestZip248V7CoinbaseBlockAndCompact(t *testing.T) {
	coinbase := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, -1000}, {bundleTypeCoinbase, 0, 1000}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut[:1], 0)},
			{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, []v7TestLockboxDeposit{{0, 100}}, nil, nil, nil)},
		},
		nil,
	)
	spend := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, 100}, {bundleTypeFee, 0, -100}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut, v7SampleLockTime)},
		},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}},
	)

	raw := append(minimalBlockHeader(), 0x02)
	raw = append(raw, coinbase...)
	raw = append(raw, spend...)

	block := NewBlock()
	rest, err := block.ParseFromSlice(raw)
	if err != nil {
		t.Fatalf("block parse failed: %v", err)
	}
	if len(rest) != 0 {
		t.Fatalf("expected 0 trailing bytes, got %d", len(rest))
	}
	if got := block.GetHeight(); got != int(v7SampleHeight) {
		t.Fatalf("GetHeight: have %d, want %d", got, v7SampleHeight)
	}
	cb := block.ToCompact()
	if cb.Height != uint64(v7SampleHeight) || len(cb.Vtx) != 2 {
		t.Fatalf("compact block mismatch: height=%d vtx=%d", cb.Height, len(cb.Vtx))
	}
	if len(cb.Vtx[0].Vin) != 0 || len(cb.Vtx[0].Vout) != 1 {
		t.Fatalf("unexpected coinbase compact tx: vin=%d vout=%d", len(cb.Vtx[0].Vin), len(cb.Vtx[0].Vout))
	}
	if cb.Vtx[1].Index != 1 || len(cb.Vtx[1].Vin) != 1 || len(cb.Vtx[1].Vout) != 2 {
		t.Fatalf("unexpected non-coinbase compact tx: index=%d vin=%d vout=%d",
			cb.Vtx[1].Index, len(cb.Vtx[1].Vin), len(cb.Vtx[1].Vout))
	}
}

func TestZip248V7BlockCoinbasePositionRules(t *testing.T) {
	withInput := buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut, 0)}},
		nil,
	)
	outputsOnly := buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut, 0)}},
		nil,
	)
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"transparent input without coinbase bundle", withInput},
		{"outputs only without coinbase bundle", outputsOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			blockData := append(append(minimalBlockHeader(), 0x01), tc.raw...)
			_, err := NewBlock().ParseFromSlice(blockData)
			if err == nil || !strings.Contains(err.Error(), "v7 coinbase has no coinbase bundle") {
				t.Fatalf("got %v, want missing-coinbase-bundle error", err)
			}
			// Direct GetHeight on a v7 block without coinbase bundle must return -1.
			b := NewBlock()
			b.vtx = []*Transaction{parseV7Tx(t, tc.raw)}
			if h := b.GetHeight(); h != -1 {
				t.Fatalf("GetHeight: have %d, want -1", h)
			}
		})
	}

	// A v7 coinbase bundle at transaction index > 0 must be rejected.
	coinbase := buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)}},
		nil,
	)
	twoCoinbases := append(minimalBlockHeader(), 0x02)
	twoCoinbases = append(twoCoinbases, coinbase...)
	twoCoinbases = append(twoCoinbases, coinbase...)
	_, err := NewBlock().ParseFromSlice(twoCoinbases)
	if err == nil || !strings.Contains(err.Error(), "non-coinbase transaction 1 has a v7 coinbase bundle") {
		t.Fatalf("got %v, want non-coinbase-transaction error", err)
	}
}

func v7SampleTransactions() [][]byte {
	return [][]byte{
		buildV7Tx(
			v7TestBranchID,
			[]v7TestDelta{{bundleTypeTransparent, 0, -1000}, {bundleTypeCoinbase, 0, 1000}},
			[]v7TestBundle{
				{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut[:1], 0)},
				{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy,
					[]v7TestLockboxDeposit{{0, 100}, {1, 200}}, []byte("cb"),
					[]v7TestMinerSignal{{1, 2}}, bytes.Repeat([]byte{0xaa}, 16))},
			},
			nil,
		),
		buildV7Tx(
			v7TestBranchID,
			[]v7TestDelta{
				{bundleTypeTransparent, 0, 500},
				{bundleTypeSapling, 0, -100},
				{bundleTypeOrchard, 0, -200},
				{bundleTypeIronwood, 0, -100},
				{bundleTypeFee, 0, -100},
			},
			[]v7TestBundle{
				{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut, v7SampleLockTime)},
				{bundleTypeSapling, 0, v7SaplingEffects(1, 1)},
				{bundleTypeOrchard, 0, v7OrchardEffects(1, 0x03)},
				{bundleTypeIronwood, 0, v7OrchardEffects(1, 0x07)},
			},
			[]v7TestBundle{
				{bundleTypeTransparent, 0, v7SampleAuth},
				{bundleTypeSapling, 0, []byte{0x01}},
				{bundleTypeOrchard, 0, []byte{0x02}},
				{bundleTypeIronwood, 0, []byte{0x03}},
			},
		),
	}
}

func TestZip248V7Truncation(t *testing.T) {
	for _, raw := range v7SampleTransactions() {
		for n := 0; n < len(raw); n++ {
			if _, err := NewTransaction().ParseFromSlice(raw[:n]); err == nil {
				t.Fatalf("%d-byte prefix of %d-byte v7 transaction unexpectedly parsed", n, len(raw))
			}
		}
	}
}

func TestZip248V7ByteMutations(t *testing.T) {
	// Mutate the compact coinbase and transparent sample across every byte
	// position to ensure malformed inputs never panic.
	samples := [][]byte{
		v7SampleTransactions()[0],
		buildV7Tx(
			v7TestBranchID,
			[]v7TestDelta{{bundleTypeTransparent, 0, 100}, {bundleTypeFee, 0, -100}},
			[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut, v7SampleLockTime)}},
			[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}},
		),
	}
	for _, raw := range samples {
		for i := range raw {
			for _, b := range []byte{0x00, 0x01, 0x07, 0xfc, 0xfd, 0xfe, 0xff, raw[i] ^ 0x80} {
				mutated := append([]byte{}, raw...)
				mutated[i] = b
				_, _ = NewTransaction().ParseFromSlice(mutated)
			}
		}
	}
}

func FuzzZip248V7Transaction(f *testing.F) {
	for _, raw := range v7SampleTransactions() {
		f.Add(raw)
	}
	for _, v := range loadV7ReferenceVectors(f).Vectors {
		if raw, err := hex.DecodeString(v.Tx); err == nil {
			f.Add(raw)
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		tx := NewTransaction()
		if _, err := tx.ParseFromSlice(raw); err == nil {
			tx.ToCompact(1)
		}
	})
}

func v7FeeTx(feeDelta int64) []byte {
	return buildV7Tx(0x42e13092, // NU8 consensus branch ID (ZIP 280)
		[]v7TestDelta{{bundleTypeTransparent, 0, -feeDelta}, {bundleTypeFee, 0, feeDelta}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut, v7SampleLockTime)}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}})
}

func TestZip248V7CompactFeeIsNegatedFeeDelta(t *testing.T) {
	for _, fee := range []int64{1, 10_000, math.MaxUint32} {
		tx := parseV7Tx(t, v7FeeTx(-fee))
		for _, index := range []int{0, 1} {
			if got := tx.ToCompact(index).Fee; got != uint32(fee) {
				t.Errorf("fee delta %d at index %d: compact Fee = %d, want %d", -fee, index, got, fee)
			}
		}
	}
	// Absent fee bundle leaves Fee unset (0).
	noFee := buildV7Tx(0x42e13092, nil,
		[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut, 0)}}, nil)
	if got := parseV7Tx(t, noFee).ToCompact(1).Fee; got != 0 {
		t.Errorf("absent fee bundle: compact Fee = %d, want 0", got)
	}
	// A coinbase's fee delta records fees collected by the block, not paid.
	const fees = 30_000
	coinbase := buildV7Tx(0x42e13092,
		[]v7TestDelta{
			{bundleTypeTransparent, 0, -int64(v7SampleSubsidy) - fees},
			{bundleTypeCoinbase, 0, int64(v7SampleSubsidy)},
			{bundleTypeFee, 0, fees},
		},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut[:1], 0)},
			{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)},
		}, nil)
	if got := parseV7Tx(t, coinbase).ToCompact(0).Fee; got != 0 {
		t.Errorf("coinbase: compact Fee = %d, want 0", got)
	}
}

func TestZip248V7CompactFeeOutOfRangeAndVariant(t *testing.T) {
	for _, delta := range []int64{
		-(1 << 32) - 7,
		-(1 << 40) - 1_000,
		-math.MaxInt64,
		100,
	} {
		if got := parseV7Tx(t, v7FeeTx(delta)).ToCompact(1).Fee; got != 0 {
			t.Errorf("fee delta %d: compact Fee = %d, want 0", delta, got)
		}
	}
	badVariant := buildV7Tx(0x42e13092,
		[]v7TestDelta{{bundleTypeTransparent, 0, 100}, {bundleTypeFee, 1, -100}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(v7SampleIn, v7SampleOut, v7SampleLockTime)}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}})
	expectV7Error(t, badVariant, "fee bundle variant 1 is not supported")
}

var (
	v7SamplePQIn = []txIn{
		{PrevTxHash: fillHash32(0x02), PrevTxOutIndex: 5},
		{PrevTxHash: fillHash32(0x03), PrevTxOutIndex: 1},
	}
	v7SamplePQOut = []pqTxOut{
		{Value: 400, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{0x11}, 32)},
		{Value: 600, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{0x22}, 32)},
	}
)

func TestZip248V7PQTransparentLists(t *testing.T) {
	// Mixed legacy + PQ inputs and outputs.
	mixedPayload := v7TransparentEffectsWithPQ(v7SampleIn, v7SampleOut, v7SamplePQIn, v7SamplePQOut, v7SampleLockTime)
	mixed := parseV7Tx(t, buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, 100}, {bundleTypeFee, 0, -100}},
		[]v7TestBundle{{bundleTypeTransparent, 0, mixedPayload}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}},
	))
	if len(mixed.transparentInputs) != 1 || len(mixed.transparentOutputs) != 2 ||
		len(mixed.pqInputs) != 2 || len(mixed.pqOutputs) != 2 {
		t.Fatalf("unexpected mixed counts: in=%d out=%d pqIn=%d pqOut=%d",
			len(mixed.transparentInputs), len(mixed.transparentOutputs),
			len(mixed.pqInputs), len(mixed.pqOutputs))
	}
	if mixed.pqInputs[0].PrevTxHash != v7SamplePQIn[0].PrevTxHash || mixed.pqInputs[0].PrevTxOutIndex != 5 {
		t.Fatalf("unexpected pqInputs[0]: %+v", mixed.pqInputs[0])
	}
	if mixed.pqOutputs[1].Value != 600 || mixed.pqOutputs[1].Format != 0 || mixed.pqOutputs[1].Scheme != 1 ||
		!bytes.Equal(mixed.pqOutputs[1].Commitment, v7SamplePQOut[1].Commitment) {
		t.Fatalf("unexpected pqOutputs[1]: %+v", mixed.pqOutputs[1])
	}
	// PQ inputs go only to PqVin (never Vin); PQ outputs are numbered n + j.
	compact := mixed.ToCompact(1)
	if len(compact.Vin) != 1 || len(compact.Vout) != 2 || len(compact.PqVin) != 2 || len(compact.PqVout) != 2 {
		t.Fatalf("unexpected mixed compact transparent counts: vin=%d vout=%d pqVin=%d pqVout=%d",
			len(compact.Vin), len(compact.Vout), len(compact.PqVin), len(compact.PqVout))
	}
	if compact.PqVout[0].Index != 2 || compact.PqVout[1].Index != 3 {
		t.Fatalf("unexpected mixed PqVout indices: %d, %d", compact.PqVout[0].Index, compact.PqVout[1].Index)
	}

	// PQ-only spend (tx_in_count == 0, pq_in_count > 0): lock_time MUST be present.
	pqSpendPayload := v7TransparentEffectsWithPQ(nil, nil, v7SamplePQIn, v7SamplePQOut, v7SampleLockTime)
	pqSpend := parseV7Tx(t, buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{{bundleTypeTransparent, 0, pqSpendPayload}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}},
	))
	if len(pqSpend.pqInputs) != 2 || len(pqSpend.pqOutputs) != 2 {
		t.Fatalf("unexpected PQ-only counts: pqIn=%d pqOut=%d", len(pqSpend.pqInputs), len(pqSpend.pqOutputs))
	}
	if c := pqSpend.ToCompact(1); len(c.Vin) != 0 || len(c.Vout) != 0 || len(c.PqVin) != 2 || len(c.PqVout) != 2 ||
		c.PqVout[0].Index != 0 || c.PqVout[1].Index != 1 {
		t.Fatalf("unexpected PQ-only compact fields: vin=%d vout=%d pqVin=%d pqVout=%d",
			len(c.Vin), len(c.Vout), len(c.PqVin), len(c.PqVout))
	}
	// Dropping lock_time from a PQ-only spend must fail.
	expectV7Error(t,
		buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, pqSpendPayload[:len(pqSpendPayload)-4]}}, nil),
		"could not skip lock_time",
	)

	// PQ-outputs-only (no legacy or PQ inputs): lock_time MUST be omitted.
	pqOutOnlyPayload := v7TransparentEffectsWithPQ(nil, nil, nil, v7SamplePQOut, 0)
	pqOutOnly := parseV7Tx(t, buildV7Tx(
		v7TestBranchID,
		nil,
		[]v7TestBundle{{bundleTypeTransparent, 0, pqOutOnlyPayload}},
		nil,
	))
	if len(pqOutOnly.pqOutputs) != 2 {
		t.Fatalf("expected 2 PQ outputs, got %d", len(pqOutOnly.pqOutputs))
	}
	withExtraLockTime := binary.LittleEndian.AppendUint32(append([]byte{}, pqOutOnlyPayload...), 0)
	expectV7Error(t,
		buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, withExtraLockTime}}, nil),
		"trailing bytes in v7 transparent bundle",
	)
	// Truncated PQ output must fail before allocation via the remaining-byte check.
	expectV7Error(t,
		buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, pqOutOnlyPayload[:len(pqOutOnlyPayload)-1]}}, nil),
		"pq_out_count 2 requires at least 84 bytes, but only 83 remain",
	)
}

func TestZip248V7CompactBlockWithPQCoinbase(t *testing.T) {
	pqCoinbase := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, -400}, {bundleTypeCoinbase, 0, 400}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(nil, nil, nil, v7SamplePQOut[:1], 0)},
			{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)},
		},
		nil,
	)
	mixed := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, 100}, {bundleTypeFee, 0, -100}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(v7SampleIn, v7SampleOut, v7SamplePQIn, v7SamplePQOut, v7SampleLockTime)},
		},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}},
	)
	raw := append(minimalBlockHeader(), 0x02)
	raw = append(raw, pqCoinbase...)
	raw = append(raw, mixed...)

	block := NewBlock()
	rest, err := block.ParseFromSlice(raw)
	if err != nil {
		t.Fatalf("block parse failed: %v", err)
	}
	if len(rest) != 0 {
		t.Fatalf("expected 0 trailing bytes, got %d", len(rest))
	}
	if block.GetHeight() != int(v7SampleHeight) {
		t.Fatalf("height %d, want %d", block.GetHeight(), v7SampleHeight)
	}
	cb := block.ToCompact()
	if cb.Height != uint64(v7SampleHeight) || len(cb.Vtx) != 2 {
		t.Fatalf("unexpected compact block: height=%d vtx=%d", cb.Height, len(cb.Vtx))
	}
	// The coinbase pays a PQ output at index 0 and spends nothing.
	if c := cb.Vtx[0]; len(c.Vin) != 0 || len(c.PqVin) != 0 || len(c.PqVout) != 1 ||
		c.PqVout[0].Index != 0 || c.PqVout[0].Value != 400 {
		t.Errorf("coinbase compact tx %v", c)
	}
	if c := cb.Vtx[1]; c.Index != 1 || len(c.Vin) != 1 || len(c.Vout) != 2 || len(c.PqVin) != 2 ||
		len(c.PqVout) != 2 || c.PqVout[0].Index != 2 || c.PqVout[1].Index != 3 {
		t.Errorf("PQ compact tx %v", c)
	}
}

type v7PropertyCase struct {
	name string
	raw  []byte
}

// v7PropertyCorpus returns every committed v7 vector and every synthetic v7
// sample of this file.
func v7PropertyCorpus(t testing.TB) []v7PropertyCase {
	t.Helper()
	var out []v7PropertyCase
	for _, v := range loadV7ReferenceVectors(t).Vectors {
		raw, err := hex.DecodeString(v.Tx)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, v7PropertyCase{"vector " + v.Name, raw})
	}
	samples := v7SampleTransactions()
	mixed := v7TransparentEffectsWithPQ(v7SampleIn, v7SampleOut, v7SamplePQIn, v7SamplePQOut, v7SampleLockTime)
	pqSpend := v7TransparentEffectsWithPQ(nil, nil, v7SamplePQIn, v7SamplePQOut, v7SampleLockTime)
	pqOutputs := v7TransparentEffectsWithPQ(nil, nil, nil, v7SamplePQOut, 0)
	return append(out,
		v7PropertyCase{"coinbase sample", samples[0]},
		v7PropertyCase{"all-pools sample", samples[1]},
		v7PropertyCase{"mixed legacy and PQ", buildV7Tx(v7TestBranchID,
			[]v7TestDelta{{bundleTypeTransparent, 0, 100}, {bundleTypeFee, 0, -100}},
			[]v7TestBundle{{bundleTypeTransparent, 0, mixed}},
			[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}})},
		v7PropertyCase{"PQ-only spend", buildV7Tx(v7TestBranchID, nil,
			[]v7TestBundle{{bundleTypeTransparent, 0, pqSpend}},
			[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}})},
		v7PropertyCase{"PQ outputs only", buildV7Tx(v7TestBranchID, nil,
			[]v7TestBundle{{bundleTypeTransparent, 0, pqOutputs}}, nil)},
		v7PropertyCase{"PQ coinbase", buildV7Tx(v7TestBranchID,
			[]v7TestDelta{{bundleTypeTransparent, 0, -400}, {bundleTypeCoinbase, 0, 400}},
			[]v7TestBundle{
				{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(nil, nil, nil, v7SamplePQOut[:1], 0)},
				{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)},
			}, nil)},
	)
}

// indexer-testing-10: pq_out_count and pq_in_count are CompactSize values
// (P:251), read in their 1-byte form up to 252 and their 3-byte form from
// 253; PQ output indices continue from the legacy outputs without a gap.
func TestZip248V7PQCountCompactSizeBoundary(t *testing.T) {
	for _, tc := range []struct {
		n    int
		wire []byte // the hand-encoded CompactSize count
	}{
		{252, []byte{0xfc}},
		{253, []byte{0xfd, 0xfd, 0x00}},
		{254, []byte{0xfd, 0xfe, 0x00}},
	} {
		outs := make([]pqTxOut, tc.n)
		for j := range outs {
			outs[j] = pqTxOut{Value: uint64(1000 + j), Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{byte(j)}, 32)}
		}
		payload := v7TransparentEffectsWithPQ(nil, v7SampleOut, nil, outs, 0)
		// tx_in_count, tx_out_count, two legacy outputs of 10 and 11 bytes,
		// pq_in_count, then pq_out_count.
		const countAt = 1 + 1 + 10 + 11 + 1
		if !bytes.Equal(payload[countAt:countAt+len(tc.wire)], tc.wire) {
			t.Fatalf("%d outputs: count bytes %x, want %x", tc.n, payload[countAt:countAt+len(tc.wire)], tc.wire)
		}
		tx := parseV7Tx(t, buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, payload}}, nil))
		c := tx.ToCompact(1)
		if len(c.Vout) != 2 || len(c.PqVout) != tc.n {
			t.Fatalf("%d outputs: vout %d, pqVout %d", tc.n, len(c.Vout), len(c.PqVout))
		}
		for j, o := range c.PqVout {
			if o.Index != uint32(2+j) || o.Value != uint64(1000+j) || !bytes.Equal(o.Commitment, outs[j].Commitment) {
				t.Fatalf("%d outputs: PqVout[%d] = index %d, value %d", tc.n, j, o.Index, o.Value)
			}
		}
	}

	ins := make([]txIn, 253)
	for i := range ins {
		ins[i] = txIn{PrevTxHash: fillHash32(byte(i)), PrevTxOutIndex: uint32(i)}
	}
	payload := v7TransparentEffectsWithPQ(nil, nil, ins, nil, v7SampleLockTime)
	// tx_in_count, tx_out_count, then pq_in_count.
	if !bytes.Equal(payload[2:5], []byte{0xfd, 0xfd, 0x00}) {
		t.Fatalf("pq_in_count bytes %x, want fd fd 00", payload[2:5])
	}
	c := parseV7Tx(t, buildV7Tx(v7TestBranchID, nil,
		[]v7TestBundle{{bundleTypeTransparent, 0, payload}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}})).ToCompact(1)
	if len(c.Vin) != 0 || len(c.PqVin) != 253 {
		t.Fatalf("vin %d, pqVin %d; want 0, 253", len(c.Vin), len(c.PqVin))
	}
	for i, in := range c.PqVin {
		if !bytes.Equal(in.PrevoutTxid, hash32.ToSlice(ins[i].PrevTxHash)) || in.PrevoutIndex != uint32(i) {
			t.Fatalf("PqVin[%d] = %x:%d", i, in.PrevoutTxid, in.PrevoutIndex)
		}
	}
}

// The version-group-id family: indexer-testing-12 and indexer-testing-13.

// indexer-testing-12: the ZIP 248 version group ID is the first four bytes of
// SHA-256("zip248"), read big-endian (zcash/zips#1519 proposes it). The wire
// carries it little-endian.
func TestZip248VersionGroupIDIsDerivedFromItsName(t *testing.T) {
	sum := sha256.Sum256([]byte("zip248"))
	derived := binary.BigEndian.Uint32(sum[:4])
	if derived != 0x8787A320 {
		t.Errorf("SHA-256(\"zip248\") starts 0x%08X, hand value 0x8787A320", derived)
	}
	if ZIP248_VERSION_GROUP_ID != derived {
		t.Errorf("ZIP248_VERSION_GROUP_ID = 0x%08X, want 0x%08X", ZIP248_VERSION_GROUP_ID, derived)
	}
	header := []byte{0x07, 0x00, 0x00, 0x80, 0x20, 0xa3, 0x87, 0x87}
	built := buildV7Tx(v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut, 0)}}, nil)
	if !bytes.Equal(built[:8], header) {
		t.Errorf("v7 header bytes %x, want %x", built[:8], header)
	}
	parseV7Tx(t, built)
	for _, c := range v7PropertyCorpus(t) {
		if !bytes.Equal(c.raw[:8], header) {
			t.Errorf("%s: header bytes %x, want %x", c.name, c.raw[:8], header)
		}
	}
}

// indexer-testing-13: one assigned group ID (D-10). The retired placeholder
// 0xFFFFFFF7 is not it, so a transaction or block that carries it is rejected.
func TestZip248RejectsPlaceholderVersionGroupID(t *testing.T) {
	placeholder := []byte{0xf7, 0xff, 0xff, 0xff}
	coinbase := buildV7Tx(v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, -400}, {bundleTypeCoinbase, 0, 400}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(nil, nil, nil, v7SamplePQOut[:1], 0)},
			{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)},
		}, nil)
	withPlaceholder := func(raw []byte) []byte {
		out := append([]byte{}, raw...)
		copy(out[4:8], placeholder)
		return out
	}
	block := func(tx []byte) []byte { return append(append(minimalBlockHeader(), 0x01), tx...) }

	// Paired controls: the assigned ID parses as a transaction and a block.
	parseV7Tx(t, coinbase)
	if _, err := NewBlock().ParseFromSlice(block(coinbase)); err != nil {
		t.Fatalf("control block: %v", err)
	}

	for _, c := range v7PropertyCorpus(t) {
		expectV7Error(t, withPlaceholder(c.raw), "unknown transaction format")
	}
	_, err := NewBlock().ParseFromSlice(block(withPlaceholder(coinbase)))
	if err == nil || !strings.Contains(err.Error(), "unknown transaction format") {
		t.Fatalf("block with group 0xFFFFFFF7: %v, want unknown transaction format", err)
	}
}

// indexer-testing-16 (PQ-only spend): a PQ-only spend has no legacy input, and
// its compact fee is still its negated fee delta.
func TestZip248V7PQOnlySpendCompactFee(t *testing.T) {
	pqSpend := buildV7Tx(0x42e13092,
		[]v7TestDelta{{bundleTypeTransparent, 0, 2_500}, {bundleTypeFee, 0, -2_500}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(nil, nil, v7SamplePQIn, v7SamplePQOut, v7SampleLockTime)}},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}})
	if got := parseV7Tx(t, pqSpend).ToCompact(1).Fee; got != 2_500 {
		t.Errorf("PQ-only spend: compact Fee = %d, want 2500", got)
	}
}
