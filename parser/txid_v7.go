// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package parser

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser/internal/blake2b"
	"github.com/zcash/lightwalletd/parser/internal/bytestring"
)

// This file computes the transaction identifier of a ZIP 248 version 7
// transaction, as specified in "TxId Digest" and in the digest sections of
// "Bundle Definitions" in ZIP 248.
//
// The digests are computed from the encoded transaction (tx.Bytes()) rather
// than from parsed fields: the parser keeps only what compact blocks need,
// and most digests hash fields exactly as they are encoded. ParseFromSlice
// has already accepted the encoding, so the decoding errors below are not
// expected in practice.

// Encoded sizes of the fixed-size elements of v7 effecting data.
const (
	v7TxInEffectingSize    = 40  // TransparentInputEffecting and PqInputEffecting
	v7PQOutputSize         = 42  // PqOutput
	v7SaplingSpendSize     = 96  // SaplingSpendEffecting
	v7SaplingOutputSize    = 756 // SaplingOutput
	v7OrchardActionSize    = 820 // OrchardActionEffecting
	v7CommonFieldsSize     = 16  // header, nVersionGroupId, nConsensusBranchId, nExpiryHeight
	v7ConsensusBranchIDPos = 8   // offset of nConsensusBranchId in the common fields
)

// ErrNotV7 is returned by ZIP248TxID for a transaction that is not a ZIP 248
// version 7 transaction.
var ErrNotV7 = errors.New("not a ZIP 248 v7 transaction")

// ZIP248TxID returns the ZIP 248 transaction identifier (txid_digest) of a v7
// transaction, in the byte order that SetTxID expects (the reverse of the
// display order).
//
// It returns ErrNotV7 if tx is not a v7 transaction. It returns another
// error if mEffectBundles contains a bundle type or variant whose effects
// digest is not implemented here. As "Implications for Wallets" in ZIP 248
// explains, the bundle_effects_digest of such a bundle must be supplied from
// elsewhere; it cannot be derived from the opaque payload.
func (tx *Transaction) ZIP248TxID() (hash32.T, error) {
	if !tx.isZip248V7() {
		return hash32.Nil, fmt.Errorf("%w (version %d)", ErrNotV7, tx.version)
	}
	s := bytestring.String(tx.Bytes())

	// T.1: header_digest commits to the common transaction fields, which are
	// all fixed-size little-endian integers, as encoded.
	var common []byte
	if !s.ReadBytes(&common, v7CommonFieldsSize) {
		return hash32.Nil, errors.New("could not read v7 common transaction fields")
	}

	// T.2: value_pool_deltas_digest commits to the mValuePoolDeltas entries
	// as encoded, without the leading count.
	deltas := s
	var count int
	if !deltas.ReadCompactSize(&count) {
		return hash32.Nil, errors.New("could not read mValuePoolDeltas count")
	}
	if _, _, err := readV7ValuePoolDeltas(&s); err != nil {
		return hash32.Nil, err
	}
	deltas = deltas[:len(deltas)-len(s)]

	// T.3: effects_bundles_digest commits to the bundleType, bundleVariant and
	// bundle_effects_digest of each mEffectBundles entry, in transaction order.
	effects, err := readV7EffectBundles(&s)
	if err != nil {
		return hash32.Nil, err
	}
	effectsBundles := blake2b.New256([]byte("ZTxIdEffBnd_Hash"))
	for _, e := range effects {
		digest, err := v7BundleEffectsDigest(e)
		if err != nil {
			return hash32.Nil, err
		}
		tag := appendCompactSize(nil, e.id.bundleType)
		tag = appendCompactSize(tag, e.id.variant)
		effectsBundles.Write(tag)
		effectsBundles.Write(digest)
	}

	// The txid_digest personalization ends with the 4-byte little-endian
	// consensus branch ID, which is how nConsensusBranchId is encoded.
	branchID := common[v7ConsensusBranchIDPos : v7ConsensusBranchIDPos+4]
	txid := zip248Digest("ZcashTxHash_"+string(branchID),
		zip248Digest("ZTxIdHeadersH_v7", common),
		zip248Digest("ZTxIdVPDeltaHash", deltas),
		effectsBundles.Sum(nil))
	return hash32.FromSlice(txid), nil
}

// v7BundleEffectsDigest returns the bundle_effects_digest of an mEffectBundles
// entry, for the bundle types and variants registered by ZIP 248.
func v7BundleEffectsDigest(e v7BundleData) ([]byte, error) {
	if e.id.variant == 0 {
		switch e.id.bundleType {
		case bundleTypeTransparent:
			return transparentEffectsDigest(e.data)
		case bundleTypeCoinbase:
			// T.3.1 hashes every field of the Coinbase Effecting Data with
			// the same encoding as in the transaction, so its input is the
			// whole payload.
			return zip248Digest("ZTxIdCoinbasHash", e.data), nil
		case bundleTypeSapling:
			return saplingEffectsDigest(e.data)
		case bundleTypeOrchard:
			return orchardEffectsDigest(e.data, orchardDigestPersonalizations)
		case bundleTypeIronwood:
			return orchardEffectsDigest(e.data, ironwoodDigestPersonalizations)
		}
	}
	return nil, fmt.Errorf("the effects digest of v7 bundle type %d variant %d is unknown",
		e.id.bundleType, e.id.variant)
}

// transparentEffectsDigest computes T.3.0 transparent_effects_digest from
// Transparent Effecting Data.
func transparentEffectsDigest(data []byte) ([]byte, error) {
	s := bytestring.String(data)
	errMalformed := errors.New("malformed v7 transparent effecting data")

	// T.3.0a and T.3.0b split each legacy input into its prevout (hash and
	// index) and its nSequence.
	prevouts := blake2b.New256([]byte("ZTxIdPrevoutHash"))
	sequences := blake2b.New256([]byte("ZTxIdSequencHash"))
	var inCount int
	if !s.ReadCompactSize(&inCount) {
		return nil, errMalformed
	}
	for range inCount {
		var in []byte
		if !s.ReadBytes(&in, v7TxInEffectingSize) {
			return nil, errMalformed
		}
		prevouts.Write(in[:36])
		sequences.Write(in[36:])
	}

	// T.3.0c hashes each legacy output's value and length-prefixed
	// scriptPubKey as encoded, so its input is tx_out without the count.
	var outCount int
	if !s.ReadCompactSize(&outCount) {
		return nil, errMalformed
	}
	outputs := s
	for range outCount {
		if !s.Skip(8) || !s.SkipCompactLengthPrefixed() {
			return nil, errMalformed
		}
	}
	outputs = outputs[:len(outputs)-len(s)]

	// T.3.0d hashes pq_in_count, pq_in_effecting, pq_out_count and pq_out
	// exactly as serialized.
	pq := s
	var pqInCount, pqOutCount int
	if !s.ReadCompactSize(&pqInCount) || !s.Skip(pqInCount*v7TxInEffectingSize) ||
		!s.ReadCompactSize(&pqOutCount) || !s.Skip(pqOutCount*v7PQOutputSize) {
		return nil, errMalformed
	}
	pq = pq[:len(pq)-len(s)]

	// T.3.0e: lock_time is present iff tx_in_count + pq_in_count > 0.
	var lockTime []byte
	if inCount+pqInCount > 0 && !s.ReadBytes(&lockTime, 4) {
		return nil, errMalformed
	}
	if !s.Empty() {
		return nil, errMalformed
	}

	return zip248Digest("ZTxIdTranspaH_v7",
		prevouts.Sum(nil),
		sequences.Sum(nil),
		zip248Digest("ZTxIdOutputsHash", outputs),
		zip248Digest("ZTxIdPqTrnspHash", pq),
		lockTime), nil
}

// saplingEffectsDigest computes T.3.2 sapling_effects_digest from Sapling
// Effecting Data.
func saplingEffectsDigest(data []byte) ([]byte, error) {
	s := bytestring.String(data)
	errMalformed := errors.New("malformed v7 Sapling effecting data")

	// T.3.2a: each SaplingSpendEffecting is cv, nullifier, rk.
	spendsDigest := zip248Digest("ZTxIdSSpendsHash")
	var spendCount int
	if !s.ReadCompactSize(&spendCount) {
		return nil, errMalformed
	}
	if spendCount > 0 {
		compact := blake2b.New256([]byte("ZTxIdSSpendCHash"))
		noncompact := blake2b.New256([]byte("ZTxIdSSpendNH_v6"))
		for range spendCount {
			var spend []byte
			if !s.ReadBytes(&spend, v7SaplingSpendSize) {
				return nil, errMalformed
			}
			compact.Write(spend[32:64])    // nullifier
			noncompact.Write(spend[0:32])  // cv
			noncompact.Write(spend[64:96]) // rk
		}
		spendsDigest = zip248Digest("ZTxIdSSpendsHash", compact.Sum(nil), noncompact.Sum(nil))
	}

	// T.3.2b: each SaplingOutput is cv, cmu, ephemeralKey, encCiphertext
	// (580 bytes), outCiphertext (80 bytes).
	outputsDigest := zip248Digest("ZTxIdSOutputHash")
	var outputCount int
	if !s.ReadCompactSize(&outputCount) {
		return nil, errMalformed
	}
	if outputCount > 0 {
		compact := blake2b.New256([]byte("ZTxIdSOutC__Hash"))
		memos := blake2b.New256([]byte("ZTxIdSOutM__Hash"))
		noncompact := blake2b.New256([]byte("ZTxIdSOutN__Hash"))
		for range outputCount {
			var output []byte
			if !s.ReadBytes(&output, v7SaplingOutputSize) {
				return nil, errMalformed
			}
			compact.Write(output[32:148])     // cmu, ephemeralKey, encCiphertext[..52]
			memos.Write(output[148:660])      // encCiphertext[52..564]
			noncompact.Write(output[0:32])    // cv
			noncompact.Write(output[660:756]) // encCiphertext[564..], outCiphertext
		}
		outputsDigest = zip248Digest("ZTxIdSOutputHash", compact.Sum(nil), memos.Sum(nil), noncompact.Sum(nil))
	}
	if !s.Empty() {
		return nil, errMalformed
	}

	return zip248Digest("ZTxIdSaplingH_v7", spendsDigest, outputsDigest), nil
}

// orchardPersonalizations holds the personalizations of an Orchard protocol
// bundle's effects digest and of its three children.
type orchardPersonalizations struct {
	effects, compact, memos, noncompact string
}

var (
	// T.3.3 orchard_effects_digest
	orchardDigestPersonalizations = orchardPersonalizations{
		"ZTxIdOrchardH_v7", "ZTxIdOrcActCHash", "ZTxIdOrcActMHash", "ZTxIdOrcActNHash",
	}
	// T.3.4 ironwood_effects_digest
	ironwoodDigestPersonalizations = orchardPersonalizations{
		"ZTxIdIronwd_Hash", "ZTxIdIrnActCH_v6", "ZTxIdIrnActMH_v6", "ZTxIdIrnActNH_v6",
	}
)

// orchardEffectsDigest computes the effects digest of an Orchard or Ironwood
// bundle (T.3.3 or T.3.4, which differ only in personalizations) from
// Orchard Protocol Effecting Data.
func orchardEffectsDigest(data []byte, p orchardPersonalizations) ([]byte, error) {
	s := bytestring.String(data)
	errMalformed := errors.New("malformed v7 Orchard protocol effecting data")

	// Each OrchardActionEffecting is cv, nullifier, rk, cmx, ephemeralKey,
	// encCiphertext (580 bytes), outCiphertext (80 bytes).
	compact := blake2b.New256([]byte(p.compact))
	memos := blake2b.New256([]byte(p.memos))
	noncompact := blake2b.New256([]byte(p.noncompact))
	var actionCount int
	if !s.ReadCompactSize(&actionCount) {
		return nil, errMalformed
	}
	for range actionCount {
		var action []byte
		if !s.ReadBytes(&action, v7OrchardActionSize) {
			return nil, errMalformed
		}
		compact.Write(action[32:64])      // nullifier
		compact.Write(action[96:212])     // cmx, ephemeralKey, encCiphertext[..52]
		memos.Write(action[212:724])      // encCiphertext[52..564]
		noncompact.Write(action[0:32])    // cv
		noncompact.Write(action[64:96])   // rk
		noncompact.Write(action[724:820]) // encCiphertext[564..], outCiphertext
	}
	var flags []byte
	if !s.ReadBytes(&flags, 1) || !s.Empty() {
		return nil, errMalformed
	}

	return zip248Digest(p.effects, compact.Sum(nil), memos.Sum(nil), noncompact.Sum(nil), flags), nil
}

// zip248Digest returns the BLAKE2b-256 hash, with the given 16-byte
// personalization, of the concatenation of parts. With no parts it is
// BLAKE2b-256(personalization, []), the digest ZIP 248 uses for empty data.
func zip248Digest(personalization string, parts ...[]byte) []byte {
	h := blake2b.New256([]byte(personalization))
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

// appendCompactSize appends the compactSize encoding of n to b. n must be
// nonnegative and less than 2^32.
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
