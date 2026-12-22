// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package parser

import (
	"errors"
	"fmt"

	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser/internal/bytestring"
	"github.com/zcash/lightwalletd/walletrpc"
)

// This file implements the ZIP 248 version 7 extensible transaction format
// (including post-quantum transparent lists per ZIP 273, lock_time inside the
// transparent bundle, and mLockboxDeposits inside the coinbase bundle).
//
// A v7 transaction begins with 16 bytes of common header fields (header,
// nVersionGroupId, nConsensusBranchId, nExpiryHeight), followed by three maps
// keyed by bundleType: mValuePoolDeltas, mEffectBundles, and mAuthBundles.
//
// Strictness policy (framing-only, matching parseV5 and parseV6):
//   - The parser enforces ZIP 248's four Parsing Rules (strictly ascending
//     bundleType per map, nonzero ValuePoolDelta values, one bundleVariant per
//     bundleType across all three maps, and an effecting entry for every
//     authorizing entry), coinbase mLockboxDeposits map encoding (strictly
//     ascending lockboxId and nonzero deposit values), exact payload
//     consumption, conditional field presence (transparent lock_time and
//     coinbase pollDigest), remaining-byte allocation bounds, and the < 2^16
//     shielded count limits.
//   - Consensus value rules (such as MAX_MONEY, blockSubsidy sums,
//     coinbaseData length limits, signalCode ordering, and registry ❌
//     membership) are left to the validating full node so minor spec adjustments
//     do not stall block ingestion.
//   - Decoded bundle types (0..4) require variant 0 so wallet-visible compact
//     data is never silently dropped under an unknown variant encoding. Unknown
//     bundle types and all authorizing payloads are skipped opaquely.

// ZIP 248 v7 bundle types decoded into compact blocks or block height.
const (
	bundleTypeTransparent = 0
	bundleTypeCoinbase    = 1
	bundleTypeSapling     = 2
	bundleTypeOrchard     = 3
	bundleTypeIronwood    = 4
	bundleTypeFee         = 5
)

// Cap initial slice pre-allocation for v7 bundle maps so a malformed
// transaction with a large claimed count cannot allocate tens of megabytes
// before early entries fail ordering checks.
const maxV7MapPrealloc = 16

// v7BundleID is a ZIP 248 (bundleType, bundleVariant) pair.
type v7BundleID struct {
	bundleType int
	variant    int
}

// v7BundleData is an entry of mEffectBundles.
type v7BundleData struct {
	id   v7BundleID
	data []byte
}

// pqTxOut is a post-quantum transparent output from the ZIP 273 v7
// transparent bundle (Common 7.0.0).
// Rather than a scriptPubKey, it carries a value, format byte, signature
// scheme byte, and 32-byte commitment to the spending script body.
type pqTxOut struct {
	Value      uint64
	Format     uint8
	Scheme     uint8
	Commitment []byte // 32 bytes
}

func (o *pqTxOut) ParseFromSlice(data []byte) ([]byte, error) {
	s := bytestring.String(data)
	if !s.ReadUint64(&o.Value) {
		return nil, errors.New("could not read PQ output value")
	}
	if !s.ReadByte(&o.Format) {
		return nil, errors.New("could not read PQ output format")
	}
	if !s.ReadByte(&o.Scheme) {
		return nil, errors.New("could not read PQ output scheme")
	}
	if !s.ReadBytes(&o.Commitment, 32) {
		return nil, errors.New("could not read PQ output commitment")
	}
	return []byte(s), nil
}

// ToCompact converts the PQ output at outpoint index `index` to compact form.
func (o *pqTxOut) ToCompact(index uint32) *walletrpc.CompactPqTxOut {
	return &walletrpc.CompactPqTxOut{
		Index:      index,
		Value:      o.Value,
		Format:     uint32(o.Format),
		Scheme:     uint32(o.Scheme),
		Commitment: o.Commitment,
	}
}

func readV7BundleID(s *bytestring.String, id *v7BundleID) bool {
	return s.ReadCompactSize(&id.bundleType) && s.ReadCompactSize(&id.variant)
}

func cappedPrealloc(count int) int {
	if count > maxV7MapPrealloc {
		return maxV7MapPrealloc
	}
	return count
}

// readV7ValuePoolDeltas reads mValuePoolDeltas and checks ZIP 248's ordering
// and nonzero-value rules. It also returns the explicit v7 fee bundle delta
// (bundle type 5, variant 0), if present.
func readV7ValuePoolDeltas(s *bytestring.String) ([]v7BundleID, int64, error) {
	var count int
	if !s.ReadCompactSize(&count) {
		return nil, 0, errors.New("could not read mValuePoolDeltas count")
	}
	if err := rejectCountExceedingRemaining("mValuePoolDeltas", count, len(*s), minV7ValuePoolDeltaBytes); err != nil {
		return nil, 0, err
	}
	ids := make([]v7BundleID, 0, cappedPrealloc(count))
	var feeDelta int64
	for i := 0; i < count; i++ {
		var id v7BundleID
		if !readV7BundleID(s, &id) {
			return nil, 0, errors.New("could not read mValuePoolDeltas bundle identifier")
		}
		if i > 0 && id.bundleType <= ids[i-1].bundleType {
			return nil, 0, fmt.Errorf("mValuePoolDeltas bundle type %d is not in strictly increasing order", id.bundleType)
		}
		var value int64
		if !s.ReadInt64(&value) {
			return nil, 0, errors.New("could not read mValuePoolDeltas value")
		}
		if value == 0 {
			return nil, 0, fmt.Errorf("mValuePoolDeltas has a zero value for bundle type %d", id.bundleType)
		}
		if id.bundleType == bundleTypeFee {
			if id.variant != 0 {
				return nil, 0, fmt.Errorf("fee bundle variant %d is not supported", id.variant)
			}
			feeDelta = value
		}
		ids = append(ids, id)
	}
	return ids, feeDelta, nil
}

// readV7EffectBundles reads mEffectBundles and checks that bundle types appear
// in strictly increasing order.
func readV7EffectBundles(s *bytestring.String) ([]v7BundleData, error) {
	var count int
	if !s.ReadCompactSize(&count) {
		return nil, errors.New("could not read mEffectBundles count")
	}
	if err := rejectCountExceedingRemaining("mEffectBundles", count, len(*s), minV7BundleDataBytes); err != nil {
		return nil, err
	}
	entries := make([]v7BundleData, 0, cappedPrealloc(count))
	for i := 0; i < count; i++ {
		var e v7BundleData
		if !readV7BundleID(s, &e.id) {
			return nil, errors.New("could not read mEffectBundles bundle identifier")
		}
		if i > 0 && e.id.bundleType <= entries[i-1].id.bundleType {
			return nil, fmt.Errorf("mEffectBundles bundle type %d is not in strictly increasing order", e.id.bundleType)
		}
		if !s.ReadCompactLengthPrefixed((*bytestring.String)(&e.data)) {
			return nil, fmt.Errorf("could not read mEffectBundles payload of bundle type %d", e.id.bundleType)
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// readV7AuthBundleIDs reads mAuthBundles, checks strictly increasing bundle
// types, and skips each opaque authorizing payload without retaining it.
func readV7AuthBundleIDs(s *bytestring.String) ([]v7BundleID, error) {
	var count int
	if !s.ReadCompactSize(&count) {
		return nil, errors.New("could not read mAuthBundles count")
	}
	if err := rejectCountExceedingRemaining("mAuthBundles", count, len(*s), minV7BundleDataBytes); err != nil {
		return nil, err
	}
	ids := make([]v7BundleID, 0, cappedPrealloc(count))
	for i := 0; i < count; i++ {
		var id v7BundleID
		if !readV7BundleID(s, &id) {
			return nil, errors.New("could not read mAuthBundles bundle identifier")
		}
		if i > 0 && id.bundleType <= ids[i-1].bundleType {
			return nil, fmt.Errorf("mAuthBundles bundle type %d is not in strictly increasing order", id.bundleType)
		}
		if !s.SkipCompactLengthPrefixed() {
			return nil, fmt.Errorf("could not read mAuthBundles payload of bundle type %d", id.bundleType)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// checkV7Maps enforces ZIP 248's cross-map parsing rules in linear time with
// zero heap allocations, relying on each map's strictly ascending bundleType
// order:
//   - every bundleType uses a single bundleVariant across all three maps;
//   - every mAuthBundles entry has a matching mEffectBundles entry.
func checkV7Maps(deltas []v7BundleID, effects []v7BundleData, auths []v7BundleID) error {
	// Check deltas vs effects variant consistency.
	for i, j := 0, 0; i < len(deltas) && j < len(effects); {
		d, e := deltas[i], effects[j].id
		switch {
		case d.bundleType < e.bundleType:
			i++
		case d.bundleType > e.bundleType:
			j++
		default:
			if d.variant != e.variant {
				return fmt.Errorf("bundle type %d uses variants %d and %d", d.bundleType, d.variant, e.variant)
			}
			i++
			j++
		}
	}
	// Check deltas vs auths variant consistency (covers auths whose bundleType
	// also appears in deltas; missing-effect errors are caught below).
	for i, j := 0, 0; i < len(deltas) && j < len(auths); {
		d, a := deltas[i], auths[j]
		switch {
		case d.bundleType < a.bundleType:
			i++
		case d.bundleType > a.bundleType:
			j++
		default:
			if d.variant != a.variant {
				return fmt.Errorf("bundle type %d uses variants %d and %d", d.bundleType, d.variant, a.variant)
			}
			i++
			j++
		}
	}
	// Check that every auth entry exists in effects with the same variant.
	for i, j := 0, 0; j < len(auths); {
		a := auths[j]
		for i < len(effects) && effects[i].id.bundleType < a.bundleType {
			i++
		}
		if i == len(effects) || effects[i].id.bundleType != a.bundleType {
			return fmt.Errorf("authorizing bundle type %d has no effecting bundle", a.bundleType)
		}
		if effects[i].id.variant != a.variant {
			return fmt.Errorf("bundle type %d uses variants %d and %d", a.bundleType, effects[i].id.variant, a.variant)
		}
		i++
		j++
	}
	return nil
}

// parseV7 parses ZIP 248 version 7 transaction data after nVersionGroupId.
func (tx *Transaction) parseV7(data []byte) ([]byte, error) {
	s := bytestring.String(data)
	if !s.ReadUint32(&tx.consensusBranchID) {
		return nil, errors.New("could not read nConsensusBranchId")
	}
	if tx.nVersionGroupID != ZIP248_VERSION_GROUP_ID {
		// This shouldn't be possible
		return nil, fmt.Errorf("version group ID 0x%08X must be 0x%08X",
			tx.nVersionGroupID, ZIP248_VERSION_GROUP_ID)
	}
	// Like parseV5 and parseV6, do not validate nConsensusBranchId: it
	// identifies the consensus epoch the transaction is mined in and changes
	// at every network upgrade.
	if !s.Skip(4) {
		return nil, errors.New("could not skip nExpiryHeight")
	}

	deltas, feeDelta, err := readV7ValuePoolDeltas(&s)
	if err != nil {
		return nil, err
	}
	tx.v7FeeDelta = feeDelta
	effects, err := readV7EffectBundles(&s)
	if err != nil {
		return nil, err
	}
	auths, err := readV7AuthBundleIDs(&s)
	if err != nil {
		return nil, err
	}
	if err := checkV7Maps(deltas, effects, auths); err != nil {
		return nil, err
	}

	for _, e := range effects {
		if err := tx.parseV7EffectBundle(e); err != nil {
			return nil, err
		}
	}
	return []byte(s), nil
}

// parseV7EffectBundle decodes one mEffectBundles entry. Unknown bundle types
// are skipped opaquely as permitted by ZIP 248. Known bundle types with an
// unrecognized variant are rejected so wallet-relevant data is not silently
// dropped.
func (tx *Transaction) parseV7EffectBundle(e v7BundleData) error {
	var name string
	var decode func(*bytestring.String) error
	switch e.id.bundleType {
	case bundleTypeTransparent:
		name, decode = "transparent", tx.parseV7Transparent
	case bundleTypeCoinbase:
		name, decode = "coinbase", tx.parseV7Coinbase
	case bundleTypeSapling:
		name, decode = "Sapling", tx.parseV7Sapling
	case bundleTypeOrchard:
		name = "Orchard"
		decode = func(s *bytestring.String) (err error) {
			tx.orchardActions, err = parseV7OrchardActionShape(s, name)
			return err
		}
	case bundleTypeIronwood:
		name = "Ironwood"
		decode = func(s *bytestring.String) (err error) {
			tx.ironwoodActions, err = parseV7OrchardActionShape(s, name)
			return err
		}
	default:
		return nil
	}
	if e.id.variant != 0 {
		return fmt.Errorf("%s bundle variant %d is not supported", name, e.id.variant)
	}
	s := bytestring.String(e.data)
	if err := decode(&s); err != nil {
		return fmt.Errorf("error parsing v7 %s bundle: %w", name, err)
	}
	if !s.Empty() {
		return fmt.Errorf("trailing bytes in v7 %s bundle", name)
	}
	return nil
}

// parseV7Inputs reads a CompactSize-counted sequence of v7 transparent inputs
// (prevout_hash || prevout_index || nSequence). Input scripts live in
// mAuthBundles and are not present in effecting data.
func parseV7Inputs(s *bytestring.String, label string) ([]txIn, error) {
	var count int
	if !s.ReadCompactSize(&count) {
		return nil, fmt.Errorf("could not read %s", label)
	}
	if err := rejectCountExceedingRemaining(label, count, len(*s), minV7TxInBytes); err != nil {
		return nil, err
	}
	inputs := make([]txIn, count)
	for i := range inputs {
		in := &inputs[i]
		var hash []byte
		if !s.ReadBytes(&hash, 32) {
			return nil, fmt.Errorf("could not read %s prevout_hash", label)
		}
		prevTxHash, err := hash32.FromSlice(hash)
		if err != nil {
			return nil, fmt.Errorf("could not convert %s prevout_hash: %w", label, err)
		}
		in.PrevTxHash = prevTxHash
		if !s.ReadUint32(&in.PrevTxOutIndex) {
			return nil, fmt.Errorf("could not read %s prevout_index", label)
		}
		if !s.Skip(4) {
			return nil, fmt.Errorf("could not skip %s nSequence", label)
		}
	}
	return inputs, nil
}

// parseV7Transparent decodes Transparent Effecting Data per ZIP 248 and
// ZIP 273 (Common 7.0.0): legacy inputs and outputs, PQ inputs and
// outputs, and lock_time (present iff tx_in_count + pq_in_count > 0).
func (tx *Transaction) parseV7Transparent(s *bytestring.String) error {
	var err error
	tx.transparentInputs, err = parseV7Inputs(s, "tx_in_count")
	if err != nil {
		return err
	}
	var outCount int
	if !s.ReadCompactSize(&outCount) {
		return errors.New("could not read tx_out_count")
	}
	if err := rejectCountExceedingRemaining("tx_out_count", outCount, len(*s), minTxOutWireBytes); err != nil {
		return err
	}
	tx.transparentOutputs = make([]txOut, outCount)
	for i := range tx.transparentOutputs {
		rest, err := tx.transparentOutputs[i].ParseFromSlice([]byte(*s))
		if err != nil {
			return fmt.Errorf("error parsing transparent output: %w", err)
		}
		*s = rest
	}
	if err := tx.parseV7PQLists(s); err != nil {
		return err
	}
	if len(tx.transparentInputs) == 0 && len(tx.transparentOutputs) == 0 &&
		len(tx.pqInputs) == 0 && len(tx.pqOutputs) == 0 {
		return errors.New("an empty v7 transparent bundle must be omitted")
	}
	if len(tx.transparentInputs)+len(tx.pqInputs) > 0 && !s.Skip(4) {
		return errors.New("could not skip lock_time")
	}
	return nil
}

// parseV7PQLists decodes pq_in_effecting and pq_out following legacy outputs
// in the v7 transparent bundle. Both counts are always
// encoded (each as a single zero byte when empty). Format and scheme values
// are validated by consensus nodes rather than lightwalletd.
func (tx *Transaction) parseV7PQLists(s *bytestring.String) error {
	var err error
	tx.pqInputs, err = parseV7Inputs(s, "pq_in_count")
	if err != nil {
		return err
	}
	var pqOutCount int
	if !s.ReadCompactSize(&pqOutCount) {
		return errors.New("could not read pq_out_count")
	}
	if err := rejectCountExceedingRemaining("pq_out_count", pqOutCount, len(*s), minV7PQTxOutBytes); err != nil {
		return err
	}
	tx.pqOutputs = make([]pqTxOut, pqOutCount)
	for i := range tx.pqOutputs {
		rest, err := tx.pqOutputs[i].ParseFromSlice([]byte(*s))
		if err != nil {
			return fmt.Errorf("error parsing PQ output: %w", err)
		}
		*s = rest
	}
	return nil
}

// parseV7Coinbase decodes Coinbase Effecting Data framing per ZIP 248
// (mLockboxDeposits map, coinbaseData, vMinerSignals, and conditional
// pollDigest) and records the block height.
func (tx *Transaction) parseV7Coinbase(s *bytestring.String) error {
	var height uint32
	if !s.ReadUint32(&height) {
		return errors.New("could not read blockHeight")
	}
	if !s.Skip(8) {
		return errors.New("could not skip blockSubsidy")
	}

	var lockboxCount int
	if !s.ReadCompactSize(&lockboxCount) {
		return errors.New("could not read nLockboxDeposits")
	}
	if err := rejectCountExceedingRemaining("nLockboxDeposits", lockboxCount, len(*s), minV7LockboxDepositBytes); err != nil {
		return err
	}
	var prevLockboxID int
	for i := 0; i < lockboxCount; i++ {
		var lockboxID int
		if !s.ReadCompactSize(&lockboxID) {
			return errors.New("could not read lockboxId")
		}
		if i > 0 && lockboxID <= prevLockboxID {
			return fmt.Errorf("mLockboxDeposits lockboxId %d is not in strictly increasing order", lockboxID)
		}
		prevLockboxID = lockboxID
		var deposit uint64
		if !s.ReadUint64(&deposit) {
			return errors.New("could not read lockbox deposit value")
		}
		if deposit == 0 {
			return fmt.Errorf("mLockboxDeposits has a zero value for lockboxId %d", lockboxID)
		}
	}

	if !s.SkipCompactLengthPrefixed() {
		return errors.New("could not skip coinbaseData")
	}

	var signalCount int
	if !s.ReadCompactSize(&signalCount) {
		return errors.New("could not read nMinerSignals")
	}
	if err := rejectCountExceedingRemaining("nMinerSignals", signalCount, len(*s), minV7MinerSignalBytes); err != nil {
		return err
	}
	if !s.Skip(2 * signalCount) {
		return errors.New("could not skip vMinerSignals")
	}
	if signalCount > 0 && !s.Skip(16) {
		return errors.New("could not skip pollDigest")
	}

	tx.hasCoinbaseBundle = true
	tx.coinbaseHeight = height
	return nil
}

// parseV7Sapling decodes Sapling Effecting Data per ZIP 248: spend descriptions
// without anchors/proofs/signatures, and output descriptions without proofs.
func (tx *Transaction) parseV7Sapling(s *bytestring.String) error {
	var spendCount int
	if !s.ReadCompactSize(&spendCount) {
		return errors.New("could not read nSpendsSapling")
	}
	if err := rejectCountExceedingRemaining("nSpendsSapling", spendCount, len(*s), minSaplingV5SpendBytes); err != nil {
		return err
	}
	if spendCount >= (1 << 16) {
		return fmt.Errorf("spendCount (%d) must be less than 2^16", spendCount)
	}
	tx.shieldedSpends = make([]spend, spendCount)
	for i := range tx.shieldedSpends {
		rest, err := tx.shieldedSpends[i].ParseFromSlice([]byte(*s), tx.version)
		if err != nil {
			return fmt.Errorf("error parsing shielded Spend: %w", err)
		}
		*s = rest
	}

	var outputCount int
	if !s.ReadCompactSize(&outputCount) {
		return errors.New("could not read nOutputsSapling")
	}
	if err := rejectCountExceedingRemaining("nOutputsSapling", outputCount, len(*s), minSaplingV5OutputBytes); err != nil {
		return err
	}
	if outputCount >= (1 << 16) {
		return fmt.Errorf("outputCount (%d) must be less than 2^16", outputCount)
	}
	tx.shieldedOutputs = make([]output, outputCount)
	for i := range tx.shieldedOutputs {
		rest, err := tx.shieldedOutputs[i].ParseFromSlice([]byte(*s), tx.version)
		if err != nil {
			return fmt.Errorf("error parsing shielded Output: %w", err)
		}
		*s = rest
	}
	if spendCount+outputCount == 0 {
		return errors.New("an empty v7 Sapling bundle must be omitted")
	}
	return nil
}

// parseV7OrchardActionShape decodes Orchard or Ironwood Effecting Data per
// ZIP 248: a non-empty vector of actions followed by the flags byte.
func parseV7OrchardActionShape(s *bytestring.String, pool string) ([]action, error) {
	var count int
	if !s.ReadCompactSize(&count) {
		return nil, fmt.Errorf("could not read nActions%s", pool)
	}
	if err := rejectCountExceedingRemaining("nActions"+pool, count, len(*s), minOrchardActionBytes); err != nil {
		return nil, err
	}
	if count >= (1 << 16) {
		return nil, fmt.Errorf("actionsCount (%d) must be less than 2^16", count)
	}
	if count == 0 {
		return nil, fmt.Errorf("an empty v7 %s bundle must be omitted", pool)
	}
	actions := make([]action, count)
	for i := range actions {
		rest, err := actions[i].ParseFromSlice([]byte(*s))
		if err != nil {
			return nil, fmt.Errorf("error parsing %s action: %w", pool, err)
		}
		*s = rest
	}
	if !s.Skip(1) {
		return nil, fmt.Errorf("could not skip flags%s", pool)
	}
	return actions, nil
}
