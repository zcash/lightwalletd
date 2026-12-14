// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package parser

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/walletrpc"
)

const defaultPQParserSeed int64 = 0x50515f763701

func pqParserCases(t *testing.T, defaultN int) int {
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

func pqParserSeed(t *testing.T, salt int64) (int64, int64) {
	t.Helper()
	base := defaultPQParserSeed
	if raw := os.Getenv("PROPTEST_SEED"); raw != "" {
		s, err := strconv.ParseInt(raw, 0, 64)
		if err != nil {
			t.Fatalf("invalid PROPTEST_SEED=%q: %v", raw, err)
		}
		base = s
	}
	return base, base ^ salt
}

func assertV7ErrContains(t *testing.T, baseSeed int64, iter int, label string, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Fatalf("PROPTEST_SEED=%#x iter=%d (%s): got err=%v, want substring %q",
			baseSeed, iter, label, err, substr)
	}
}

type generatedV7Case struct {
	branchID      uint32
	hasCoinbase   bool
	coinbaseHt    uint32
	legacyIns     []txIn
	legacyOuts    []txOut
	pqIns         []txIn
	pqOuts        []pqTxOut
	saplingSpends int
	saplingOuts   int
	orchardActs   int
	ironwoodActs  int
	withUnknown   bool
	deltas        []v7TestDelta
	effects       []v7TestBundle
	auths         []v7TestBundle
}

func genHash32(rng *rand.Rand) hash32.T {
	var b [32]byte
	for i := range b {
		b[i] = byte(rng.Intn(256))
	}
	return hash32.FromSlice(b[:])
}

func genGeneratedV7Case(rng *rand.Rand, forceTransparent bool) generatedV7Case {
	hasCoinbase := !forceTransparent && rng.Intn(4) == 0
	nLegIn := rng.Intn(4)
	nPQIn := rng.Intn(4)
	if hasCoinbase {
		nLegIn = 0
		nPQIn = 0
	}
	nLegOut := rng.Intn(4)
	nPQOut := rng.Intn(4)
	if forceTransparent && nLegIn+nLegOut+nPQIn+nPQOut == 0 {
		nPQOut = 1
	}

	legIns := make([]txIn, nLegIn)
	for i := range legIns {
		legIns[i] = txIn{
			PrevTxHash:     genHash32(rng),
			PrevTxOutIndex: uint32(rng.Intn(8)),
			ScriptSig:      []byte{0x51, byte(rng.Intn(256))},
		}
	}
	legOuts := make([]txOut, nLegOut)
	for i := range legOuts {
		scriptLen := 1 + rng.Intn(8)
		script := make([]byte, scriptLen)
		for j := range script {
			script[j] = byte(rng.Intn(256))
		}
		legOuts[i] = txOut{
			Value:  uint64(1 + rng.Intn(1_000_000)),
			Script: script,
		}
	}
	pqIns := make([]txIn, nPQIn)
	for i := range pqIns {
		pqIns[i] = txIn{
			PrevTxHash:     genHash32(rng),
			PrevTxOutIndex: uint32(rng.Intn(8)),
		}
	}
	pqOuts := make([]pqTxOut, nPQOut)
	for i := range pqOuts {
		c := make([]byte, 32)
		for j := range c {
			c[j] = byte(rng.Intn(256))
		}
		format := uint8(0)
		scheme := uint8(1)
		if rng.Intn(5) == 0 {
			format = uint8(rng.Intn(4))
			scheme = uint8(rng.Intn(256))
		}
		pqOuts[i] = pqTxOut{
			Value:      uint64(1 + rng.Intn(1_000_000)),
			Format:     format,
			Scheme:     scheme,
			Commitment: c,
		}
	}

	sapSpends := rng.Intn(3)
	sapOuts := rng.Intn(3)
	if hasCoinbase {
		sapSpends = 0
	}
	orchActs := rng.Intn(3)
	ironActs := rng.Intn(3)
	withUnknown := rng.Intn(3) == 0
	cbHt := uint32(3_500_000 + rng.Intn(10_000))

	var deltas []v7TestDelta
	var effects []v7TestBundle
	var auths []v7TestBundle

	if len(legIns)+len(legOuts)+len(pqIns)+len(pqOuts) > 0 {
		lockTime := uint32(0)
		if len(legIns)+len(pqIns) > 0 {
			lockTime = uint32(2_000_000 + rng.Intn(500))
		}
		deltas = append(deltas, v7TestDelta{bundleTypeTransparent, 0, -5000})
		effects = append(effects, v7TestBundle{
			bundleTypeTransparent,
			0,
			v7TransparentEffectsWithPQ(legIns, legOuts, pqIns, pqOuts, lockTime),
		})
		if len(legIns)+len(pqIns) > 0 {
			auths = append(auths, v7TestBundle{bundleTypeTransparent, 0, append([]byte(nil), v7SampleAuth...)})
		}
	}
	if hasCoinbase {
		deltas = append(deltas, v7TestDelta{bundleTypeCoinbase, 0, 5000})
		effects = append(effects, v7TestBundle{
			bundleTypeCoinbase,
			0,
			v7CoinbaseEffects(cbHt, v7SampleSubsidy, nil, []byte{0x01, 0x02}, nil, nil),
		})
	}
	if sapSpends+sapOuts > 0 {
		deltas = append(deltas, v7TestDelta{bundleTypeSapling, 0, -200})
		effects = append(effects, v7TestBundle{bundleTypeSapling, 0, v7SaplingEffects(sapSpends, sapOuts)})
		auths = append(auths, v7TestBundle{bundleTypeSapling, 0, []byte{0xaa}})
	}
	if orchActs > 0 {
		deltas = append(deltas, v7TestDelta{bundleTypeOrchard, 0, 300})
		effects = append(effects, v7TestBundle{bundleTypeOrchard, 0, v7OrchardEffects(orchActs, 0x03)})
		auths = append(auths, v7TestBundle{bundleTypeOrchard, 0, []byte{0xbb}})
	}
	if ironActs > 0 {
		deltas = append(deltas, v7TestDelta{bundleTypeIronwood, 0, 400})
		effects = append(effects, v7TestBundle{bundleTypeIronwood, 0, v7OrchardEffects(ironActs, 0x07)})
		auths = append(auths, v7TestBundle{bundleTypeIronwood, 0, []byte{0xcc}})
	}
	deltas = append(deltas, v7TestDelta{bundleTypeFee, 0, -2500})
	if withUnknown {
		deltas = append(deltas, v7TestDelta{bundleTypeNSM + 3, 2, 1})
		effects = append(effects, v7TestBundle{bundleTypeNSM + 3, 2, []byte{0xde, 0xad, 0xbe, 0xef}})
		auths = append(auths, v7TestBundle{bundleTypeNSM + 3, 2, []byte{0x01}})
	}

	return generatedV7Case{
		branchID:      v7TestBranchID,
		hasCoinbase:   hasCoinbase,
		coinbaseHt:    cbHt,
		legacyIns:     legIns,
		legacyOuts:    legOuts,
		pqIns:         pqIns,
		pqOuts:        pqOuts,
		saplingSpends: sapSpends,
		saplingOuts:   sapOuts,
		orchardActs:   orchActs,
		ironwoodActs:  ironActs,
		withUnknown:   withUnknown,
		deltas:        deltas,
		effects:       effects,
		auths:         auths,
	}
}

func checkCompactOracle(
	c *walletrpc.CompactTx,
	g generatedV7Case,
	txIdx int,
	forceZeroBasedPQIdx bool,
	forceSaplingMismatch bool,
) error {
	if c.Index != uint64(txIdx) {
		return fmt.Errorf("compact index=%d, want %d", c.Index, txIdx)
	}
	if len(c.Vin) != len(g.legacyIns) {
		return fmt.Errorf("compact Vin len=%d, want %d", len(c.Vin), len(g.legacyIns))
	}
	for i, in := range g.legacyIns {
		if !bytes.Equal(c.Vin[i].PrevoutTxid, hash32.ToSlice(in.PrevTxHash)) ||
			c.Vin[i].PrevoutIndex != in.PrevTxOutIndex {
			return fmt.Errorf("compact Vin[%d] mismatch", i)
		}
	}
	if len(c.Vout) != len(g.legacyOuts) {
		return fmt.Errorf("compact Vout len=%d, want %d", len(c.Vout), len(g.legacyOuts))
	}
	for i, out := range g.legacyOuts {
		if c.Vout[i].Value != out.Value || !bytes.Equal(c.Vout[i].ScriptPubKey, out.Script) {
			return fmt.Errorf("compact Vout[%d] mismatch", i)
		}
	}
	if len(c.PqVin) != len(g.pqIns) {
		return fmt.Errorf("compact PqVin len=%d, want %d", len(c.PqVin), len(g.pqIns))
	}
	for i, in := range g.pqIns {
		if !bytes.Equal(c.PqVin[i].PrevoutTxid, hash32.ToSlice(in.PrevTxHash)) ||
			c.PqVin[i].PrevoutIndex != in.PrevTxOutIndex {
			return fmt.Errorf("compact PqVin[%d] mismatch", i)
		}
	}
	if len(c.PqVout) != len(g.pqOuts) {
		return fmt.Errorf("compact PqVout len=%d, want %d", len(c.PqVout), len(g.pqOuts))
	}
	for j, out := range g.pqOuts {
		wantIdx := uint32(len(g.legacyOuts) + j)
		if forceZeroBasedPQIdx {
			wantIdx = uint32(j)
		}
		got := c.PqVout[j]
		if got.Index != wantIdx || got.Value != out.Value ||
			got.Format != uint32(out.Format) || got.Scheme != uint32(out.Scheme) ||
			!bytes.Equal(got.Commitment, out.Commitment) {
			return fmt.Errorf("compact PqVout[%d] mismatch: got idx=%d want idx=%d", j, got.Index, wantIdx)
		}
	}
	wantSpends := g.saplingSpends
	if forceSaplingMismatch {
		wantSpends++
	}
	if len(c.Spends) != wantSpends || len(c.Outputs) != g.saplingOuts ||
		len(c.Actions) != g.orchardActs || len(c.IronwoodActions) != g.ironwoodActs {
		return fmt.Errorf("shielded counts mismatch: spends=%d/%d outs=%d/%d orch=%d/%d iron=%d/%d",
			len(c.Spends), wantSpends, len(c.Outputs), g.saplingOuts,
			len(c.Actions), g.orchardActs, len(c.IronwoodActions), g.ironwoodActs)
	}
	return nil
}

func TestPropV7PQParsingAndOutpointIndex(t *testing.T) {
	baseSeed, seed := pqParserSeed(t, 1)
	rng := rand.New(rand.NewSource(seed))
	cases := pqParserCases(t, 128)

	for iter := 0; iter < cases; iter++ {
		g := genGeneratedV7Case(rng, false)
		raw := buildV7Tx(g.branchID, g.deltas, g.effects, g.auths)

		// Exact slice parsing and trailing-slice preservation.
		tx := NewTransaction()
		rest, err := tx.ParseFromSlice(raw)
		if err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: parse failed: %v", baseSeed, iter, err)
		}
		if len(rest) != 0 {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: expected 0 trailing bytes, got %d", baseSeed, iter, len(rest))
		}
		if tx.isCoinbase() != g.hasCoinbase {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: isCoinbase=%v, want %v", baseSeed, iter, tx.isCoinbase(), g.hasCoinbase)
		}
		if g.hasCoinbase && tx.coinbaseHeight != g.coinbaseHt {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: coinbaseHeight=%d, want %d", baseSeed, iter, tx.coinbaseHeight, g.coinbaseHt)
		}

		trailing := []byte{0xca, 0xfe}
		txWithTrail := NewTransaction()
		rest, err = txWithTrail.ParseFromSlice(append(append([]byte(nil), raw...), trailing...))
		if err != nil || !bytes.Equal(rest, trailing) {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: trailing slice mismatch: rest=%x err=%v", baseSeed, iter, rest, err)
		}

		idx := iter % 7
		compact := tx.ToCompact(idx)
		if err := checkCompactOracle(compact, g, idx, false, false); err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: %v", baseSeed, iter, err)
		}

		// Differential invariance (`parse-6`): adding legacy+PQ transparent bundle does not
		// change Sapling/Orchard/Ironwood compact entries relative to a shielded-only twin.
		var shieldOnlyEffects, shieldOnlyAuths []v7TestBundle
		for _, eb := range g.effects {
			if eb.bundleType != bundleTypeTransparent {
				shieldOnlyEffects = append(shieldOnlyEffects, eb)
			}
		}
		for _, ab := range g.auths {
			if ab.bundleType != bundleTypeTransparent {
				shieldOnlyAuths = append(shieldOnlyAuths, ab)
			}
		}
		shieldOnlyRaw := buildV7Tx(g.branchID, nil, shieldOnlyEffects, shieldOnlyAuths)
		shieldOnlyTx := NewTransaction()
		if _, err := shieldOnlyTx.ParseFromSlice(shieldOnlyRaw); err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: shield-only twin parse failed: %v", baseSeed, iter, err)
		}
		sc := shieldOnlyTx.ToCompact(idx)
		if len(compact.Spends) != len(sc.Spends) || len(compact.Outputs) != len(sc.Outputs) ||
			len(compact.Actions) != len(sc.Actions) || len(compact.IronwoodActions) != len(sc.IronwoodActions) {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: PQ bundle perturbed shielded compact counts", baseSeed, iter)
		}
		for k := range sc.Spends {
			if !bytes.Equal(compact.Spends[k].Nf, sc.Spends[k].Nf) {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: Sapling spend[%d] Nf altered by PQ bundle", baseSeed, iter, k)
			}
		}
		for k := range sc.Outputs {
			if !bytes.Equal(compact.Outputs[k].Cmu, sc.Outputs[k].Cmu) ||
				!bytes.Equal(compact.Outputs[k].EphemeralKey, sc.Outputs[k].EphemeralKey) ||
				!bytes.Equal(compact.Outputs[k].Ciphertext, sc.Outputs[k].Ciphertext) {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: Sapling output[%d] altered by PQ bundle", baseSeed, iter, k)
			}
		}
		for k := range sc.Actions {
			if !bytes.Equal(compact.Actions[k].Nullifier, sc.Actions[k].Nullifier) ||
				!bytes.Equal(compact.Actions[k].Cmx, sc.Actions[k].Cmx) ||
				!bytes.Equal(compact.Actions[k].EphemeralKey, sc.Actions[k].EphemeralKey) ||
				!bytes.Equal(compact.Actions[k].Ciphertext, sc.Actions[k].Ciphertext) {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: Orchard action[%d] altered by PQ bundle", baseSeed, iter, k)
			}
		}
		for k := range sc.IronwoodActions {
			if !bytes.Equal(compact.IronwoodActions[k].Nullifier, sc.IronwoodActions[k].Nullifier) ||
				!bytes.Equal(compact.IronwoodActions[k].Cmx, sc.IronwoodActions[k].Cmx) ||
				!bytes.Equal(compact.IronwoodActions[k].EphemeralKey, sc.IronwoodActions[k].EphemeralKey) ||
				!bytes.Equal(compact.IronwoodActions[k].Ciphertext, sc.IronwoodActions[k].Ciphertext) {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d: Ironwood action[%d] altered by PQ bundle", baseSeed, iter, k)
			}
		}
	}

	// Verify Block.ParseFromSlice retains PQ-only transactions alongside coinbase.
	cbRaw := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, -400}, {bundleTypeCoinbase, 0, 400}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(nil, nil, nil, v7SamplePQOut[:1], 0)},
			{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)},
		},
		nil,
	)
	pqOnlySpendRaw := buildV7Tx(
		v7TestBranchID,
		[]v7TestDelta{{bundleTypeTransparent, 0, 100}, {bundleTypeFee, 0, -100}},
		[]v7TestBundle{
			{bundleTypeTransparent, 0, v7TransparentEffectsWithPQ(nil, nil, v7SamplePQIn[:1], v7SamplePQOut[:1], v7SampleLockTime)},
		},
		[]v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}},
	)
	blkRaw := append(minimalBlockHeader(), 0x02)
	blkRaw = append(blkRaw, cbRaw...)
	blkRaw = append(blkRaw, pqOnlySpendRaw...)
	blk := NewBlock()
	if rest, err := blk.ParseFromSlice(blkRaw); err != nil || len(rest) != 0 {
		t.Fatalf("block parse failed: err=%v rest=%d", err, len(rest))
	}
	compactBlk := blk.ToCompact()
	if len(compactBlk.Vtx) != 2 || len(compactBlk.Vtx[1].PqVin) != 1 || len(compactBlk.Vtx[1].PqVout) != 1 {
		t.Fatalf("PQ-only v7 tx missing from CompactBlock: %+v", compactBlk.Vtx)
	}
}

func TestPropV7PQMalformedMutationsRejected(t *testing.T) {
	baseSeed, seed := pqParserSeed(t, 2)
	rng := rand.New(rand.NewSource(seed))
	cases := pqParserCases(t, 128)

	for iter := 0; iter < cases; iter++ {
		g := genGeneratedV7Case(rng, true)
		valid := buildV7Tx(g.branchID, g.deltas, g.effects, g.auths)

		// Mutation 0: unknown overwintered version or corrupted version group ID.
		badHdr := append([]byte(nil), valid...)
		if iter%2 == 0 {
			binary.LittleEndian.PutUint32(badHdr[0:4], (1<<31)|(ZIP248_TX_VERSION+1))
		} else {
			binary.LittleEndian.PutUint32(badHdr[4:8], ZIP248_VERSION_GROUP_ID^uint32(iter+1))
		}
		_, err := NewTransaction().ParseFromSlice(badHdr)
		assertV7ErrContains(t, baseSeed, iter, "bad_header_or_group", err, "unknown transaction format")

		// Mutation 1: duplicate or descending delta type.
		badDeltas := append([]v7TestDelta(nil), g.deltas...)
		if iter%2 == 0 {
			badDeltas = append(badDeltas, v7TestDelta{bundleTypeFee, 0, 1})
		} else {
			badDeltas = []v7TestDelta{{bundleTypeFee, 0, 1}, {bundleTypeTransparent, 0, -1}}
		}
		_, err = NewTransaction().ParseFromSlice(buildV7Tx(g.branchID, badDeltas, g.effects, g.auths))
		assertV7ErrContains(t, baseSeed, iter, "delta_order", err, "strictly increasing order")

		// Mutation 2: zero delta.
		zeroDelta := append([]v7TestDelta(nil), g.deltas...)
		zeroDelta[0].value = 0
		_, err = NewTransaction().ParseFromSlice(buildV7Tx(g.branchID, zeroDelta, g.effects, g.auths))
		assertV7ErrContains(t, baseSeed, iter, "zero_delta", err, "zero value")

		// Mutation 3: mismatched variant between maps or auth without effect.
		// Place mutated entries after bundleTypeNSM+3 so unknown bundles never preempt ordering checks.
		highType := bundleTypeNSM + 10
		badVarDeltas := append([]v7TestDelta(nil), g.deltas...)
		badVarEffects := append([]v7TestBundle(nil), g.effects...)
		badVarDeltas = append(badVarDeltas, v7TestDelta{highType, 1, 7})
		badVarEffects = append(badVarEffects, v7TestBundle{highType, 2, []byte{0x01}})
		_, err = NewTransaction().ParseFromSlice(buildV7Tx(g.branchID, badVarDeltas, badVarEffects, nil))
		assertV7ErrContains(t, baseSeed, iter, "cross_map_variant", err, "uses variants")

		extraAuth := append(append([]v7TestBundle(nil), g.auths...), v7TestBundle{highType + 1, 0, []byte{0x01}})
		_, err = NewTransaction().ParseFromSlice(buildV7Tx(g.branchID, g.deltas, g.effects, extraAuth))
		assertV7ErrContains(t, baseSeed, iter, "auth_without_effect", err, "has no effecting bundle")

		// Mutation 4: unsupported transparent bundle variant (!= 0) with matching variant across all maps.
		badVariantDeltas := append([]v7TestDelta(nil), g.deltas...)
		badVariantDeltas[0].variant = 1
		badVariantEffects := append([]v7TestBundle(nil), g.effects...)
		badVariantEffects[0].variant = 1
		badVariantAuths := append([]v7TestBundle(nil), g.auths...)
		if len(badVariantAuths) > 0 && badVariantAuths[0].bundleType == bundleTypeTransparent {
			badVariantAuths[0].variant = 1
		}
		_, err = NewTransaction().ParseFromSlice(buildV7Tx(g.branchID, badVariantDeltas, badVariantEffects, badVariantAuths))
		assertV7ErrContains(t, baseSeed, iter, "unsupported_transparent_variant", err, "transparent bundle variant 1 is not supported")

		// Mutation 5: random prefix truncation of valid serialized tx.
		cut := 1 + rng.Intn(len(valid)-1)
		if _, err := NewTransaction().ParseFromSlice(valid[:cut]); err == nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: expected truncated slice failure (cut=%d/%d)", baseSeed, iter, cut, len(valid))
		}
	}

	// Deterministic edge-case frame mutations (run once).
	pqOnly := v7TransparentEffectsWithPQ(nil, nil, v7SamplePQIn[:1], v7SamplePQOut[:1], v7SampleLockTime)
	_, err := NewTransaction().ParseFromSlice(buildV7Tx(
		v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, pqOnly[:len(pqOnly)-4]}}, nil,
	))
	assertV7ErrContains(t, baseSeed, -1, "missing_lock_time", err, "could not skip lock_time")

	pqOutOnly := v7TransparentEffectsWithPQ(nil, nil, nil, v7SamplePQOut[:1], 0)
	withExtraLock := binary.LittleEndian.AppendUint32(append([]byte(nil), pqOutOnly...), 0)
	_, err = NewTransaction().ParseFromSlice(buildV7Tx(
		v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, withExtraLock}}, nil,
	))
	assertV7ErrContains(t, baseSeed, -1, "unexpected_lock_time", err, "trailing bytes in v7 transparent bundle")

	_, err = NewTransaction().ParseFromSlice(buildV7Tx(
		v7TestBranchID, nil, []v7TestBundle{{bundleTypeTransparent, 0, pqOutOnly[:len(pqOutOnly)-1]}}, nil,
	))
	assertV7ErrContains(t, baseSeed, -1, "truncated_pq_output", err, "requires at least 42 bytes")

	nonCanonHeader := buildV7Tx(v7TestBranchID, nil, nil, nil)
	nonCanon := append(append([]byte(nil), nonCanonHeader[:16]...), 0x00, 0x01, 0xfd, 0x07, 0x00, 0x00, 0x00, 0x00)
	_, err = NewTransaction().ParseFromSlice(nonCanon)
	assertV7ErrContains(t, baseSeed, -1, "non_canonical_compactsize", err, "could not read")

	_, err = NewTransaction().ParseFromSlice(buildV7Tx(
		v7TestBranchID, []v7TestDelta{{bundleTypeFee, 1, -100}}, nil, nil,
	))
	assertV7ErrContains(t, baseSeed, -1, "unsupported_fee_variant", err, "fee bundle variant 1 is not supported")

	for _, tc := range []struct {
		bt   int
		name string
		data []byte
	}{
		{bundleTypeSapling, "Sapling", v7SaplingEffects(1, 0)},
		{bundleTypeOrchard, "Orchard", v7OrchardEffects(1, 0x03)},
		{bundleTypeIronwood, "Ironwood", v7OrchardEffects(1, 0x07)},
	} {
		_, err := NewTransaction().ParseFromSlice(buildV7Tx(
			v7TestBranchID,
			[]v7TestDelta{{tc.bt, 1, 1}},
			[]v7TestBundle{{tc.bt, 1, tc.data}},
			[]v7TestBundle{{tc.bt, 1, []byte{0x01}}},
		))
		assertV7ErrContains(t, baseSeed, -1, "unsupported_"+tc.name+"_variant", err, tc.name+" bundle variant 1 is not supported")
	}
}

func TestNegV7PQOutpointAndPoolControls(t *testing.T) {
	_, seed := pqParserSeed(t, 3)
	rng := rand.New(rand.NewSource(seed))
	g := genGeneratedV7Case(rng, true)
	g.saplingSpends = 0
	g.saplingOuts = 0
	g.orchardActs = 0
	g.ironwoodActs = 0
	g.legacyOuts = []txOut{{Value: 100, Script: []byte{0x51}}}
	g.pqOuts = []pqTxOut{{Value: 200, Format: 0, Scheme: 1, Commitment: bytes.Repeat([]byte{0x33}, 32)}}
	g.effects = []v7TestBundle{{
		bundleTypeTransparent, 0,
		v7TransparentEffectsWithPQ(g.legacyIns, g.legacyOuts, g.pqIns, g.pqOuts, 100),
	}}
	g.auths = nil
	if len(g.legacyIns)+len(g.pqIns) > 0 {
		g.auths = []v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}}
	}
	tx := NewTransaction()
	raw := buildV7Tx(g.branchID, nil, g.effects, g.auths)
	if _, err := tx.ParseFromSlice(raw); err != nil {
		t.Fatalf("unexpected parse error in negative control setup: %v", err)
	}
	c := tx.ToCompact(0)

	// Unforced oracle must pass first so negative controls actually isolate their faults.
	if err := checkCompactOracle(c, g, 0, false, false); err != nil {
		t.Fatalf("baseline compact oracle unexpectedly failed: %v", err)
	}
	// Zero-based PQ output index must be caught against n + j.
	if err := checkCompactOracle(c, g, 0, true, false); err == nil {
		t.Fatal("negative control expected zero-based PQ outpoint index check to fail")
	}
	// Corrupted shielded count check must be caught.
	if err := checkCompactOracle(c, g, 0, false, true); err == nil {
		t.Fatal("negative control expected shielded count mismatch check to fail")
	}
}

func FuzzParseV7Transaction(f *testing.F) {
	for _, s := range v7SampleTransactions() {
		f.Add(s)
	}
	rng := rand.New(rand.NewSource(defaultPQParserSeed))
	for i := 0; i < 8; i++ {
		g := genGeneratedV7Case(rng, false)
		f.Add(buildV7Tx(g.branchID, g.deltas, g.effects, g.auths))
	}
	if hexSample, err := hex.DecodeString("0700008020a38787feffffff64000000000000"); err == nil {
		f.Add(hexSample)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		tx := NewTransaction()
		rest, err := tx.ParseFromSlice(data)
		if err != nil {
			return
		}
		if len(rest) > len(data) {
			t.Fatalf("rest len %d > input len %d", len(rest), len(data))
		}
		consumed := data[:len(data)-len(rest)]
		if !bytes.Equal(tx.Bytes(), consumed) {
			t.Fatalf("tx.Bytes() len=%d does not match consumed prefix len=%d", len(tx.Bytes()), len(consumed))
		}
		c := tx.ToCompact(7)
		if c.Index != 7 {
			t.Fatalf("CompactTx.Index = %d, want 7", c.Index)
		}
		if len(c.Vout) != len(tx.transparentOutputs) || len(c.PqVout) != len(tx.pqOutputs) {
			t.Fatalf("output count mismatch: compact (%d,%d) vs tx (%d,%d)",
				len(c.Vout), len(c.PqVout), len(tx.transparentOutputs), len(tx.pqOutputs))
		}
		for j, pq := range c.PqVout {
			if pq.Index != uint32(len(c.Vout)+j) {
				t.Fatalf("PqVout[%d].Index = %d, want %d", j, pq.Index, len(c.Vout)+j)
			}
			if len(pq.Commitment) != 32 {
				t.Fatalf("PqVout[%d].Commitment len = %d, want 32", j, len(pq.Commitment))
			}
		}
		if tx.isCoinbase() && (c.Fee != 0 || len(c.Vin) != 0) {
			t.Fatalf("coinbase invariant violated: fee=%d vin=%d", c.Fee, len(c.Vin))
		}
	})
}

func TestParse8V7FeeFromBundle5(t *testing.T) {
	tpEffects := v7TransparentEffectsWithPQ(v7SampleIn, nil, nil, v7SamplePQOut[:1], v7SampleLockTime)
	cbEffects := []v7TestBundle{
		{bundleTypeTransparent, 0, v7TransparentEffects(nil, v7SampleOut[:1], 0)},
		{bundleTypeCoinbase, 0, v7CoinbaseEffects(v7SampleHeight, v7SampleSubsidy, nil, nil, nil, nil)},
	}
	cases := []struct {
		name     string
		coinbase bool
		feeDelta *int64
		wantFee  uint32
	}{
		{name: "non_coinbase_negative_fee", feeDelta: int64Ptr(-2500), wantFee: 2500},
		{name: "non_coinbase_absent_fee_bundle", feeDelta: nil, wantFee: 0},
		{name: "non_coinbase_positive_delta", feeDelta: int64Ptr(2500), wantFee: 0},
		{name: "non_coinbase_max_uint32_fee", feeDelta: int64Ptr(-int64(math.MaxUint32)), wantFee: math.MaxUint32},
		{name: "non_coinbase_overflow_uint32_fee", feeDelta: int64Ptr(-int64(math.MaxUint32) - 1), wantFee: 0},
		{name: "non_coinbase_min_int64", feeDelta: int64Ptr(math.MinInt64), wantFee: 0},
		// Collected fee bundle deltas on coinbase transactions yield CompactTx.Fee == 0 regardless of sign.
		{name: "coinbase_positive_fee_delta", coinbase: true, feeDelta: int64Ptr(2500), wantFee: 0},
		{name: "coinbase_negative_fee_delta", coinbase: true, feeDelta: int64Ptr(-2500), wantFee: 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var deltas []v7TestDelta
			var effects, auths []v7TestBundle
			if tc.coinbase {
				deltas = append(deltas, v7TestDelta{bundleTypeTransparent, 0, -2500}, v7TestDelta{bundleTypeCoinbase, 0, 5000})
				effects = cbEffects
			} else {
				deltas = append(deltas, v7TestDelta{bundleTypeTransparent, 0, 2500})
				effects = []v7TestBundle{{bundleTypeTransparent, 0, tpEffects}}
				auths = []v7TestBundle{{bundleTypeTransparent, 0, v7SampleAuth}}
			}
			if tc.feeDelta != nil {
				deltas = append(deltas, v7TestDelta{bundleTypeFee, 0, *tc.feeDelta})
			}
			tx := parseV7Tx(t, buildV7Tx(v7TestBranchID, deltas, effects, auths))
			if got := tx.ToCompact(0).Fee; got != tc.wantFee {
				t.Fatalf("CompactTx.Fee = %d, want %d", got, tc.wantFee)
			}
		})
	}
}

func int64Ptr(v int64) *int64 { return &v }
