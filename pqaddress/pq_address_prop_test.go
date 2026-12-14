// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package pqaddress

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
)

const defaultPQAddrSeed int64 = 0x50515f6164647202

func pqAddrCases(t *testing.T, defaultN int) int {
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

func pqAddrSeed(t *testing.T, salt int64) (int64, int64) {
	t.Helper()
	base := defaultPQAddrSeed
	if raw := os.Getenv("PROPTEST_SEED"); raw != "" {
		s, err := strconv.ParseInt(raw, 0, 64)
		if err != nil {
			t.Fatalf("invalid PROPTEST_SEED=%q: %v", raw, err)
		}
		base = s
	}
	return base, base ^ salt
}

func testPushCompactSize(b []byte, v uint32) []byte {
	switch {
	case v < 253:
		return append(b, byte(v))
	case v <= 0xffff:
		return binary.LittleEndian.AppendUint16(append(b, 253), uint16(v))
	default:
		return binary.LittleEndian.AppendUint32(append(b, 254), v)
	}
}

type uaTLVItem struct {
	typecode uint32
	value    []byte
}

func testTo5BitWords(data []byte, setNonzeroPadding, extraZeroGroup bool) []byte {
	var words []byte
	var acc, bits uint32
	for _, b := range data {
		acc = (acc << 8) | uint32(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			words = append(words, byte(acc>>bits)&31)
		}
	}
	if bits > 0 {
		last := byte(acc<<(5-bits)) & 31
		if setNonzeroPadding {
			last |= 1
		}
		words = append(words, last)
	}
	if extraZeroGroup {
		words = append(words, 0)
	}
	return words
}

func testEncodeBech32WithConst(hrp string, words []byte, constant uint32) string {
	chk := polymod(append(append(hrpExpand(hrp), words...), make([]byte, checksumLen)...)) ^ constant
	var sb strings.Builder
	sb.WriteString(hrp)
	sb.WriteByte('1')
	for _, w := range words {
		sb.WriteByte(charset[w])
	}
	for i := 0; i < checksumLen; i++ {
		sb.WriteByte(charset[(chk>>(5*(checksumLen-1-i)))&31])
	}
	return sb.String()
}

func testEncodeBech32mWords(hrp string, words []byte) string {
	return testEncodeBech32WithConst(hrp, words, bech32mConst)
}

func testEncodeUABytesWithPad(hrp string, items []uaTLVItem, customPad *[16]byte) []byte {
	var raw []byte
	for _, it := range items {
		raw = testPushCompactSize(raw, it.typecode)
		raw = testPushCompactSize(raw, uint32(len(it.value)))
		raw = append(raw, it.value...)
	}
	var pad [16]byte
	if customPad != nil {
		pad = *customPad
	} else {
		copy(pad[:], hrp)
	}
	raw = append(raw, pad[:]...)
	return f4Jumble(raw)
}

func testEncodeUA(hrp string, items []uaTLVItem) string {
	return testEncodeBech32mWords(hrp, testTo5BitWords(testEncodeUABytesWithPad(hrp, items, nil), false, false))
}

func checkPQAddressOracle(
	hrp, otherHRP string,
	lock Lock,
	items []uaTLVItem,
	uppercase bool,
	forceEchoNonCanonical bool,
) error {
	canonical := Encode(hrp, lock)
	encoded := testEncodeUA(hrp, items)
	if len(encoded) > MaxLen {
		return fmt.Errorf("generated address len=%d exceeds MaxLen=%d", len(encoded), MaxLen)
	}
	if uppercase {
		encoded = strings.ToUpper(encoded)
	}

	gotHRP, gotLock, err := Decode(encoded)
	if err != nil {
		return fmt.Errorf("Decode(%q) failed: %w", encoded, err)
	}
	if gotHRP != hrp || gotLock != lock {
		return fmt.Errorf("Decode mismatch: got (%q, %+v), want (%q, %+v)", gotHRP, gotLock, hrp, lock)
	}
	parsedLock, err := Parse(encoded, hrp)
	if err != nil || parsedLock != lock {
		return fmt.Errorf("Parse(%q, %q) = (%+v, %v), want %+v", encoded, hrp, parsedLock, err, lock)
	}

	reencoded := Encode(gotHRP, gotLock)
	if forceEchoNonCanonical {
		reencoded = encoded
	}
	if reencoded != canonical {
		return fmt.Errorf("canonical mismatch: got %q, want %q", reencoded, canonical)
	}
	// Idempotent re-parse of canonical encoding.
	idemLock, err := Parse(reencoded, hrp)
	if err != nil || idemLock != lock {
		return fmt.Errorf("canonical re-parse failed: err=%v lock=%+v", err, idemLock)
	}

	_, wrongErr := Parse(encoded, otherHRP)
	var wn *WrongNetworkError
	if !errors.As(wrongErr, &wn) || wn.HRP != hrp || wn.Want != otherHRP {
		return fmt.Errorf("expected *WrongNetworkError{HRP:%q, Want:%q}, got %v", hrp, otherHRP, wrongErr)
	}
	return nil
}

func TestPropPQAddressRoundTripAndCanonicalization(t *testing.T) {
	baseSeed, seed := pqAddrSeed(t, 1)
	rng := rand.New(rand.NewSource(seed))
	cases := pqAddrCases(t, 128)
	hrps := []string{HRPMainnet, HRPTestnet, HRPRegtest}

	for iter := 0; iter < cases; iter++ {
		hrp := hrps[iter%len(hrps)]
		otherHRP := hrps[(iter+1)%len(hrps)]
		var commitment [32]byte
		for i := range commitment {
			commitment[i] = byte(rng.Intn(256))
		}
		// Typecode 0x04 carries format 0 with any 1-byte scheme (`addr-5`).
		scheme := byte(1)
		if rng.Intn(5) == 0 {
			scheme = byte(rng.Intn(256))
		}
		lock := Lock{Format: 0, Scheme: scheme, Commitment: commitment}
		if !lock.Defined() {
			t.Fatalf("expected Format=0 Lock to be Defined")
		}
		receiver := append([]byte{scheme}, commitment[:]...)
		items := []uaTLVItem{{typecode: pqTypecode, value: receiver}}

		if rng.Intn(2) == 0 {
			tc := uint32(metadataMin + rng.Intn(0x20)) // 0xC0..0xDF SHOULD-understand
			vLen := rng.Intn(9)
			val := make([]byte, vLen)
			for j := range val {
				val[j] = byte(rng.Intn(256))
			}
			items = append(items, uaTLVItem{typecode: tc, value: val})
		}
		if rng.Intn(2) == 0 {
			h := binary.LittleEndian.AppendUint32(nil, uint32(1+rng.Intn(10_000_000)))
			items = append(items, uaTLVItem{typecode: expiryHeight, value: h})
		}
		if rng.Intn(2) == 0 {
			ts := binary.LittleEndian.AppendUint64(nil, uint64(1_700_000_000+rng.Intn(100_000)))
			items = append(items, uaTLVItem{typecode: expiryTime, value: ts})
		}

		uppercase := rng.Intn(2) == 0
		if err := checkPQAddressOracle(hrp, otherHRP, lock, items, uppercase, false); err != nil {
			t.Fatalf("PROPTEST_SEED=%#x iter=%d: %v", baseSeed, iter, err)
		}
	}

	// Verify HRPForChain normalization.
	if HRPForChain("main") != HRPMainnet || HRPForChain("regtest") != HRPRegtest ||
		HRPForChain("test") != HRPTestnet || HRPForChain("signet") != HRPTestnet {
		t.Fatal("unexpected HRPForChain mapping")
	}
}

func TestPropPQAddressInvalidMutationsRejected(t *testing.T) {
	baseSeed, seed := pqAddrSeed(t, 2)
	rng := rand.New(rand.NewSource(seed))
	cases := pqAddrCases(t, 128)
	hrps := []string{HRPMainnet, HRPTestnet, HRPRegtest}
	r0HRPs := []string{"u", "utest", "uregtest"}

	for iter := 0; iter < cases; iter++ {
		idx := iter % len(hrps)
		hrp := hrps[idx]
		var commitment [32]byte
		for i := range commitment {
			commitment[i] = byte(rng.Intn(256))
		}
		receiver := append([]byte{1}, commitment[:]...)
		canonical := Encode(hrp, Lock{Format: 0, Scheme: 1, Commitment: commitment})

		rawMixed := []byte(canonical)
		rawMixed[0] = byte(strings.ToUpper(canonical[:1])[0])

		badChk := []byte(canonical)
		lastPos := strings.IndexByte(charset, badChk[len(badChk)-1])
		badChk[len(badChk)-1] = charset[(lastPos+1)%len(charset)]

		badHRPPad := [16]byte{}
		copy(badHRPPad[:], "wronghrp")

		nonzeroTailPad := [16]byte{}
		copy(nonzeroTailPad[:], hrp)
		nonzeroTailPad[len(nonzeroTailPad)-1] = 0x01

		truncRaw := make([]byte, 0, 50)
		truncRaw = append(truncRaw, 0xC0, 20)
		truncRaw = append(truncRaw, bytes.Repeat([]byte{0x55}, 20)...)
		truncRaw = append(truncRaw, pqTypecode, pqReceiverLen)
		truncRaw = append(truncRaw, receiver[:10]...) // truncated inside PQ value
		truncRaw = append(truncRaw, hrpPadding(hrp)...)

		mustUnderstandTC := uint32(0xE2 + rng.Intn(0xFC-0xE2+1))
		badExpiryHeight := uaTLVItem{typecode: expiryHeight, value: []byte{1, 2, 3}}
		badExpiryTime := uaTLVItem{typecode: expiryTime, value: make([]byte, 7)}
		validWords := testTo5BitWords(testEncodeUABytesWithPad(hrp, []uaTLVItem{{pqTypecode, receiver}}, nil), false, false)

		badStrings := []struct {
			name string
			addr string
		}{
			{"mixed_case", string(rawMixed)},
			{"bad_checksum", string(badChk)},
			{"bech32_v1_constant", testEncodeBech32WithConst(hrp, validWords, 1)},
			{"leading_whitespace", " " + canonical},
			{"trailing_whitespace", canonical + " "},
			{"nonzero_padding_bits", testEncodeBech32mWords(hrp, testTo5BitWords(testEncodeUABytesWithPad(hrp, []uaTLVItem{{pqTypecode, receiver}}, nil), true, false))},
			{"extra_zero_5bit_group", testEncodeBech32mWords(hrp, testTo5BitWords(testEncodeUABytesWithPad(hrp, []uaTLVItem{{pqTypecode, receiver}}, nil), false, true))},
			{"over_256_chars", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, receiver}, {0xC0, bytes.Repeat([]byte{0xaa}, 130)}})},
			{"wrong_hrp_padding", testEncodeBech32mWords(hrp, testTo5BitWords(testEncodeUABytesWithPad(hrp, []uaTLVItem{{pqTypecode, receiver}}, &badHRPPad), false, false))},
			{"nonzero_tail_hrp_padding", testEncodeBech32mWords(hrp, testTo5BitWords(testEncodeUABytesWithPad(hrp, []uaTLVItem{{pqTypecode, receiver}}, &nonzeroTailPad), false, false))},
			{"too_short_container", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, make([]byte, 10)}})},
			{"metadata_only_ua", testEncodeUA(hrp, []uaTLVItem{{0xC0, bytes.Repeat([]byte{0x44}, 24)}})},
			{"truncated_tlv_payload", testEncodeBech32mWords(hrp, testTo5BitWords(f4Jumble(truncRaw), false, false))},
			{"wrong_pq_len_32", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, make([]byte, 32)}})},
			{"wrong_pq_len_34", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, make([]byte, 34)}})},
			{"companion_orchard", testEncodeUA(hrp, []uaTLVItem{{0x03, bytes.Repeat([]byte{0x22}, 43)}, {pqTypecode, receiver}})},
			{"companion_sapling", testEncodeUA(hrp, []uaTLVItem{{0x02, bytes.Repeat([]byte{0x33}, 43)}, {pqTypecode, receiver}})},
			{"companion_p2pkh", testEncodeUA(hrp, []uaTLVItem{{0x00, bytes.Repeat([]byte{0x11}, 20)}, {pqTypecode, receiver}})},
			{"duplicate_pq_receiver", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, receiver}, {pqTypecode, receiver}})},
			{"must_understand_metadata", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, receiver}, {mustUnderstandTC, []byte{0x00}}})},
			{"bad_expiry_height_len", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, receiver}, badExpiryHeight})},
			{"bad_expiry_time_len", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, receiver}, badExpiryTime})},
			{"duplicate_metadata", testEncodeUA(hrp, []uaTLVItem{{pqTypecode, receiver}, {0xC0, []byte{1}}, {0xC0, []byte{2}}})},
			{"unsorted_items", testEncodeUA(hrp, []uaTLVItem{{expiryHeight, []byte{1, 0, 0, 0}}, {pqTypecode, receiver}})},
			{"non_minimal_compactsize", testEncodeBech32mWords(hrp, testTo5BitWords(f4Jumble(append(append([]byte{253, pqTypecode, 0, pqReceiverLen}, receiver...), hrpPadding(hrp)...)), false, false))},
			{"revision0_hrp", testEncodeUA(r0HRPs[idx], []uaTLVItem{{pqTypecode, receiver}})},
			{"legacy_tpq_prefix", testEncodeBech32mWords("tpq", testTo5BitWords(append([]byte{0, 1}, commitment[:]...), false, false))},
		}

		for _, tc := range badStrings {
			if _, _, err := Decode(tc.addr); !errors.Is(err, ErrInvalid) {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d (%s): expected ErrInvalid for %q, got %v",
					baseSeed, iter, tc.name, tc.addr, err)
			}
			if _, err := Parse(tc.addr, hrp); !errors.Is(err, ErrInvalid) {
				t.Fatalf("PROPTEST_SEED=%#x iter=%d (%s): Parse expected ErrInvalid, got %v",
					baseSeed, iter, tc.name, err)
			}
		}
	}

	// Exact MaxLen (256 valid vs 257 rejected) boundary under HRPMainnet.
	lock := Lock{Format: 0, Scheme: 1, Commitment: [32]byte{0x7a, 0x7b}}
	receiver := append([]byte{lock.Scheme}, lock.Commitment[:]...)
	atLimit := testEncodeUA(HRPMainnet, []uaTLVItem{{pqTypecode, receiver}, {0xC0, bytes.Repeat([]byte{0x11}, 101)}})
	if len(atLimit) != MaxLen {
		t.Fatalf("expected boundary UA len=%d, got %d", MaxLen, len(atLimit))
	}
	if gotHRP, gotLock, err := Decode(atLimit); err != nil || gotHRP != HRPMainnet || gotLock != lock {
		t.Fatalf("Decode at MaxLen=%d failed: hrp=%q lock=%+v err=%v", MaxLen, gotHRP, gotLock, err)
	}
	if gotLock, err := Parse(atLimit, HRPMainnet); err != nil || gotLock != lock {
		t.Fatalf("Parse at MaxLen=%d failed: lock=%+v err=%v", MaxLen, gotLock, err)
	}
	overLimit := testEncodeUA(HRPMainnet, []uaTLVItem{{pqTypecode, receiver}, {0xC0, bytes.Repeat([]byte{0x11}, 102)}})
	if len(overLimit) != MaxLen+1 {
		t.Fatalf("expected boundary over-limit UA len=%d, got %d", MaxLen+1, len(overLimit))
	}
	if _, _, err := Decode(overLimit); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Decode at MaxLen+1 (%d) = %v, want ErrInvalid", len(overLimit), err)
	}
	if _, err := Parse(overLimit, HRPMainnet); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Parse at MaxLen+1 (%d) = %v, want ErrInvalid", len(overLimit), err)
	}
}

func TestNegPQAddressControls(t *testing.T) {
	lock := Lock{Format: 0, Scheme: 1, Commitment: [32]byte{0x22, 0x33}}
	receiver := append([]byte{1}, lock.Commitment[:]...)
	items := []uaTLVItem{
		{pqTypecode, receiver},
		{expiryHeight, []byte{16, 0, 0, 0}},
	}
	// Baseline unforced check must pass before forcing a non-canonical failure.
	if err := checkPQAddressOracle(HRPMainnet, HRPTestnet, lock, items, true, false); err != nil {
		t.Fatalf("baseline oracle unexpectedly failed: %v", err)
	}
	// Uppercase non-canonical echo must fail the oracle check.
	if err := checkPQAddressOracle(HRPMainnet, HRPTestnet, lock, items, true, true); err == nil {
		t.Fatal("negative control expected non-canonical uppercase echo check to fail")
	}
	// Same-HRP mismatch must fail wrong-network enforcement while distinct HRPs pass.
	if err := checkPQAddressOracle(HRPMainnet, HRPTestnet, lock, items, false, false); err != nil {
		t.Fatalf("baseline cross-network oracle unexpectedly failed: %v", err)
	}
	if err := checkPQAddressOracle(HRPMainnet, HRPMainnet, lock, items, false, false); err == nil {
		t.Fatal("negative control expected same-HRP wrong-network check to fail")
	}
}

func FuzzDecodePQAddress(f *testing.F) {
	lock := Lock{Format: 0, Scheme: 1, Commitment: [32]byte{0x11, 0x22, 0x33}}
	for _, hrp := range []string{HRPMainnet, HRPTestnet, HRPRegtest} {
		canon := Encode(hrp, lock)
		f.Add(canon, hrp)
		f.Add(strings.ToUpper(canon), hrp)
		f.Add(testEncodeUA(hrp, []uaTLVItem{{pqTypecode, append([]byte{0x7f}, lock.Commitment[:]...)}, {expiryHeight, []byte{1, 0, 0, 0}}}), hrp)
	}
	f.Add("tu1invalid", HRPMainnet)
	f.Add(strings.Repeat("a", MaxLen+1), HRPMainnet)

	f.Fuzz(func(t *testing.T, addr, hrp string) {
		gotHRP, gotLock, err := Decode(addr)
		if err != nil {
			if pErr := func() error { _, e := Parse(addr, hrp); return e }(); !errors.Is(pErr, ErrInvalid) {
				t.Fatalf("Decode(%q) failed (%v) but Parse(..., %q) returned %v", addr, err, hrp, pErr)
			}
			return
		}
		if len(addr) > MaxLen {
			t.Fatalf("Decode succeeded for len=%d > MaxLen=%d", len(addr), MaxLen)
		}
		if gotHRP != HRPMainnet && gotHRP != HRPTestnet && gotHRP != HRPRegtest {
			t.Fatalf("Decode returned unexpected HRP %q", gotHRP)
		}
		if !gotLock.Defined() {
			t.Fatalf("Decode succeeded with undefined Lock: %+v", gotLock)
		}
		canon := Encode(gotHRP, gotLock)
		if canon != strings.ToLower(canon) || len(canon) > MaxLen {
			t.Fatalf("Encode(%q, %+v) returned non-canonical or oversized %q", gotHRP, gotLock, canon)
		}
		dHRP, dLock, dErr := Decode(canon)
		if dErr != nil || dHRP != gotHRP || dLock != gotLock {
			t.Fatalf("canonical Decode(%q) = (%q, %+v, %v), want (%q, %+v)", canon, dHRP, dLock, dErr, gotHRP, gotLock)
		}
		if parsed, pErr := Parse(addr, gotHRP); pErr != nil || parsed != gotLock {
			t.Fatalf("Parse(%q, %q) = (%+v, %v), want %+v", addr, gotHRP, parsed, pErr, gotLock)
		}
		parsed, pErr := Parse(addr, hrp)
		if hrp == gotHRP {
			if pErr != nil || parsed != gotLock {
				t.Fatalf("Parse(%q, %q) = (%+v, %v), want %+v", addr, hrp, parsed, pErr, gotLock)
			}
		} else {
			var wn *WrongNetworkError
			if !errors.As(pErr, &wn) || wn.HRP != gotHRP || wn.Want != hrp {
				t.Fatalf("Parse(%q, %q) = %v, want *WrongNetworkError{HRP:%q, Want:%q}", addr, hrp, pErr, gotHRP, hrp)
			}
		}
	})
}
