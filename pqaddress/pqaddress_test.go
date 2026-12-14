// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package pqaddress

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	xblake2b "golang.org/x/crypto/blake2b"
)

// BLAKE2b with an all-zero personalization is plain RFC 7693 BLAKE2b.
func TestBlake2bMatchesXCrypto(t *testing.T) {
	var zero [16]byte
	for _, msgLen := range []int{0, 1, 63, 127, 128, 129, 255, 256, 257, 1000} {
		msg := make([]byte, msgLen)
		for i := range msg {
			msg[i] = byte(i * 7)
		}
		for outLen := 1; outLen <= 64; outLen++ {
			h, err := xblake2b.New(outLen, nil)
			if err != nil {
				t.Fatal(err)
			}
			h.Write(msg)
			if got, want := blake2b(outLen, &zero, msg), h.Sum(nil); !bytes.Equal(got, want) {
				t.Fatalf("blake2b(%d, %d bytes) = %x, want %x", outLen, msgLen, got, want)
			}
		}
	}
}

// The upstream F4Jumble vectors exercise the personalizations, including
// G's block counter past 255.
func TestF4JumbleVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/f4jumble_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Vectors []struct{ Normal, Jumbled string }
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range file.Vectors {
		normal, _ := hex.DecodeString(v.Normal)
		jumbled, _ := hex.DecodeString(v.Jumbled)
		if got := f4Jumble(normal); !bytes.Equal(got, jumbled) {
			t.Errorf("f4Jumble(%d bytes) mismatch", len(normal))
		}
		if got := f4JumbleInv(jumbled); !bytes.Equal(got, normal) {
			t.Errorf("f4JumbleInv(%d bytes) mismatch", len(normal))
		}
	}
}

func vectorLock() Lock {
	l := Lock{Format: 0, Scheme: 1}
	for i := range l.Commitment {
		l.Commitment[i] = byte(0x20 + i)
	}
	return l
}

func pqItem(c []byte) []byte {
	payload := append([]byte{1}, c...)
	return append([]byte{0x04, byte(len(payload))}, payload...)
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	lock := vectorLock()
	for _, tc := range []struct {
		hrp string
		len int
	}{{HRPMainnet, 91}, {HRPTestnet, 95}, {HRPRegtest, 98}} {
		s := Encode(tc.hrp, lock)
		if len(s) != tc.len || !strings.HasPrefix(s, tc.hrp+"1") {
			t.Errorf("Encode(%q) = %q (%d chars), want %d chars", tc.hrp, s, len(s), tc.len)
		}
		for _, in := range []string{s, strings.ToUpper(s)} {
			hrp, got, err := Decode(in)
			if err != nil || hrp != tc.hrp || got != lock {
				t.Errorf("Decode(%q) = %q, %v, %v", in, hrp, got, err)
			}
		}
		if _, err := Parse(s, tc.hrp); err != nil {
			t.Errorf("Parse(%q, %q): %v", s, tc.hrp, err)
		}
	}
	var wrong *WrongNetworkError
	if _, err := Parse(Encode(HRPTestnet, lock), HRPMainnet); !errors.As(err, &wrong) {
		t.Errorf("wrong network: %v", err)
	}
}

// Expiry and unknown SHOULD-understand items are accepted, and the lock is
// the same as for the canonical string.
func TestDecodeIgnoresAllowedMetadata(t *testing.T) {
	lock := vectorLock()
	c := lock.Commitment[:]
	for name, items := range map[string][]byte{
		"expiry height":          append(pqItem(c), 0xE0, 4, 1, 2, 3, 4),
		"expiry time":            append(pqItem(c), 0xE1, 8, 1, 2, 3, 4, 5, 6, 7, 8),
		"both expiries":          append(append(pqItem(c), 0xE0, 4, 1, 2, 3, 4), 0xE1, 8, 1, 2, 3, 4, 5, 6, 7, 8),
		"SHOULD-understand item": append(pqItem(c), 0xC3, 2, 9, 9),
		"SHOULD then expiry":     append(append(pqItem(c), 0xD0, 0), 0xE0, 4, 1, 2, 3, 4),
	} {
		s := encodeUA(HRPMainnet, items)
		hrp, got, err := Decode(s)
		if err != nil || hrp != HRPMainnet || got != lock {
			t.Errorf("%s: Decode = %q, %v, %v", name, hrp, got, err)
		}
		if Encode(hrp, got) == s {
			t.Errorf("%s: canonical string kept the metadata", name)
		}
	}
}

func TestDecodeRejects(t *testing.T) {
	lock := vectorLock()
	c := lock.Commitment[:]
	good := Encode(HRPMainnet, vectorLock())
	data := strings.TrimPrefix(good, "tu1")
	p2pkh := append([]byte{0x00, 20}, make([]byte, 20)...)
	orchard := append([]byte{0x03, 43}, make([]byte, 43)...)

	// A plain Bech32 checksum: re-encode the same data with constant 1.
	words := make([]byte, 0, len(data))
	for i := 0; i < len(data)-checksumLen; i++ {
		words = append(words, byte(strings.IndexByte(charset, data[i])))
	}
	chk := polymod(append(append(hrpExpand("tu"), words...), make([]byte, checksumLen)...)) ^ 1
	var bech32 strings.Builder
	bech32.WriteString("tu1")
	for _, w := range words {
		bech32.WriteByte(charset[w])
	}
	for i := 0; i < checksumLen; i++ {
		bech32.WriteByte(charset[(chk>>(5*(checksumLen-1-i)))&31])
	}

	// A 56-byte payload ends in 2 padding bits; set one.
	withExpiry := encodeUA(HRPMainnet, append(pqItem(c), 0xE0, 4, 1, 2, 3, 4))
	nonZeroPad := flipPaddingBit(t, withExpiry)

	cases := map[string]string{
		"mixed case":                  "tu1" + strings.ToUpper(data[:1]) + data[1:],
		"bad checksum":                good[:len(good)-1] + string(charset[(strings.IndexByte(charset, good[len(good)-1])+1)%32]),
		"plain Bech32 checksum":       bech32.String(),
		"non-zero padding bits":       nonZeroPad,
		"leading space":               " " + good,
		"trailing space":              good + " ",
		"over the length cap":         encodeUA(HRPMainnet, append(pqItem(c), append([]byte{0xC3, 200}, make([]byte, 200)...)...)),
		"old tpq string":              "tpq1qpyqsjygeyy5nzw2pf9g4jctfw9ucrzv3nxs6nvdec8yark0pa8clsffmksu",
		"zu prefix":                   encodeUA("zu", pqItem(c)),
		"Revision 0 u prefix":         encodeUA("u", pqItem(c)),
		"wrong HRP in padding":        bech32mEncode("tu", f4Jumble(append(pqItem(c), hrpPadding("zu")...))),
		"PQ plus P2PKH":               encodeUA(HRPMainnet, append(append([]byte(nil), p2pkh...), pqItem(c)...)),
		"Orchard plus PQ":             encodeUA(HRPMainnet, append(append([]byte(nil), orchard...), pqItem(c)...)),
		"PQ plus an unknown receiver": encodeUA(HRPMainnet, append(pqItem(c), 0x05, 2, 1, 2)),
		"unknown receiver only":       encodeUA(HRPMainnet, append([]byte{0x05, 32}, c...)),
		"P2PKH only":                  encodeUA(HRPMainnet, p2pkh),
		"two PQ receivers":            encodeUA(HRPMainnet, append(pqItem(c), pqItem(c)...)),
		"items out of order":          encodeUA(HRPMainnet, append([]byte{0xE0, 4, 1, 2, 3, 4}, pqItem(c)...)),
		"duplicate expiry":            encodeUA(HRPMainnet, append(pqItem(c), 0xE0, 4, 1, 2, 3, 4, 0xE0, 4, 1, 2, 3, 4)),
		"short expiry height":         encodeUA(HRPMainnet, append(pqItem(c), 0xE0, 3, 1, 2, 3)),
		"long expiry time":            encodeUA(HRPMainnet, append(pqItem(c), 0xE1, 9, 1, 2, 3, 4, 5, 6, 7, 8, 9)),
		"unknown MUST-understand":     encodeUA(HRPMainnet, append(pqItem(c), 0xE2, 0)),
		"MUST-understand 0xFC":        encodeUA(HRPMainnet, append(pqItem(c), 0xFC, 1, 0)),
		"metadata only":               encodeUA(HRPMainnet, append([]byte{0xC3, 30}, make([]byte, 30)...)),
		"32-byte bare commitment":     encodeUA(HRPMainnet, append([]byte{0x04, 32}, c...)),
		"34-byte format-prefixed":     encodeUA(HRPMainnet, append([]byte{0x04, 34, 0, 1}, c...)),
		"non-minimal typecode":        encodeUA(HRPMainnet, append([]byte{0xfd, 0x04, 0x00, 33, 1}, c...)),
		"non-minimal length":          encodeUA(HRPMainnet, append([]byte{0x04, 0xfd, 33, 0, 1}, c...)),
		"truncated item":              encodeUA(HRPMainnet, append(pqItem(c), 0xC3, 9, 1)),
		"too short for F4Jumble":      bech32mEncode("tu", make([]byte, 37)),
	}
	for name, s := range cases {
		if _, _, err := Decode(s); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: Decode(%q) = %v, want ErrInvalid", name, s, err)
		}
	}
}

// flipPaddingBit returns s with the lowest data bit before the checksum set,
// and the checksum recomputed. That bit is padding when the payload length is
// not a multiple of 5 bytes.
func flipPaddingBit(t *testing.T, s string) string {
	sep := strings.LastIndexByte(s, '1')
	hrp, data := s[:sep], s[sep+1:]
	words := make([]byte, 0, len(data))
	for i := 0; i < len(data)-checksumLen; i++ {
		words = append(words, byte(strings.IndexByte(charset, data[i])))
	}
	if words[len(words)-1]&1 != 0 {
		t.Fatal("padding bit already set")
	}
	words[len(words)-1] |= 1
	chk := polymod(append(append(hrpExpand(hrp), words...), make([]byte, checksumLen)...)) ^ bech32mConst
	var sb strings.Builder
	sb.WriteString(hrp + "1")
	for _, w := range words {
		sb.WriteByte(charset[w])
	}
	for i := 0; i < checksumLen; i++ {
		sb.WriteByte(charset[(chk>>(5*(checksumLen-1-i)))&31])
	}
	return sb.String()
}

// lookupVectors is Common's shared vector file for PQ lookup strings,
// scripts/pq_ua_lookup_vectors.json on zakura-core/common evan/pq-address.
type lookupVectors struct {
	MaxLookupLength int               `json:"max_lookup_length"`
	Probe           map[string]string `json:"probe"`
	Cases           []struct {
		Name           string `json:"name"`
		Network        string `json:"network"`
		Address        string `json:"address"`
		UAValid        bool   `json:"ua_valid"`
		LookupEligible bool   `json:"lookup_eligible"`
		Canonical      string `json:"canonical"`
		Format         uint8  `json:"format"`
		Scheme         uint8  `json:"scheme"`
		CommitmentHex  string `json:"commitment_hex"`
	} `json:"cases"`
}

func loadLookupVectors(t *testing.T) lookupVectors {
	raw, err := os.ReadFile("testdata/pq_ua_lookup_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v lookupVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Cases) == 0 {
		t.Fatal("no vectors")
	}
	return v
}

var vectorHRP = map[string]string{"main": HRPMainnet, "test": HRPTestnet, "regtest": HRPRegtest}

func TestSharedLookupVectors(t *testing.T) {
	v := loadLookupVectors(t)
	if v.MaxLookupLength != MaxLen {
		t.Errorf("max_lookup_length = %d, want %d", v.MaxLookupLength, MaxLen)
	}
	sawMixed := false
	for _, c := range v.Cases {
		hrp, ok := vectorHRP[c.Network]
		if !ok {
			t.Fatalf("%s: unknown network %q", c.Name, c.Network)
		}
		valid := isValidPaymentUA(c.Address, c.Network)
		if valid != c.UAValid {
			t.Errorf("%s/%s: payment UA validity = %v, want %v", c.Name, c.Network, valid, c.UAValid)
		}
		if c.Name == "orchard_and_pq" {
			sawMixed = true
			if !c.UAValid || c.LookupEligible {
				t.Fatal("orchard_and_pq must be a valid payment address and ineligible for lookup")
			}
		}
		lock, err := Parse(c.Address, hrp)
		if !c.LookupEligible {
			if err == nil {
				t.Errorf("%s/%s: Parse accepted %q", c.Name, c.Network, c.Address)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s/%s: Parse(%q): %v", c.Name, c.Network, c.Address, err)
			continue
		}
		if lock.Format != c.Format || lock.Scheme != c.Scheme ||
			hex.EncodeToString(lock.Commitment[:]) != c.CommitmentHex {
			t.Errorf("%s/%s: lock %+v", c.Name, c.Network, lock)
		}
		if got := Encode(hrp, lock); got != c.Canonical {
			t.Errorf("%s/%s: canonical %q, want %q", c.Name, c.Network, got, c.Canonical)
		}
	}
	if !sawMixed {
		t.Fatal("shared vectors missing orchard_and_pq")
	}
	for network, want := range v.Probe {
		if got := Encode(vectorHRP[network], Lock{Format: 0, Scheme: 1}); got != want {
			t.Errorf("probe %s = %q, want %q", network, got, want)
		}
	}
}

// isValidPaymentUA checks ZIP 316 payment-address validity (including the Bonsai
// companion allowlist) independently of single-receiver PQ lookup eligibility.
func isValidPaymentUA(s, network string) bool {
	hrp, raw, err := bech32mDecode(s)
	if err != nil {
		return false
	}
	ti, ok := vectorHRP[network]
	if !ok {
		return false
	}
	suffix := strings.TrimPrefix(ti, "tu")
	isR0 := hrp == "u"+suffix
	isZU := hrp == "zu"+suffix
	if !isR0 && !isZU && hrp != ti {
		return false
	}
	if !f4LenOK(len(raw)) {
		return false
	}
	raw = f4JumbleInv(raw)
	b, pad := raw[:len(raw)-paddingLen], raw[len(raw)-paddingLen:]
	if string(pad) != string(hrpPadding(hrp)) {
		return false
	}
	prev := int64(-1)
	var dataTypecodes []uint64
	hasTransparent := false
	onlyTransparent := true
	hasP2PKH, hasP2SH, hasBonsai := false, false, false
	for len(b) > 0 {
		tc, n := readCompactSize(b)
		if n == 0 {
			return false
		}
		b = b[n:]
		l, n := readCompactSize(b)
		if n == 0 || l > uint64(len(b)-n) {
			return false
		}
		b = b[n+int(l):]
		if int64(tc) <= prev {
			return false
		}
		prev = int64(tc)
		switch {
		case tc >= metadataMin && tc <= metadataMax:
			if isR0 && tc >= mustUnderstand {
				return false
			}
			switch tc {
			case expiryHeight:
				if l != 4 {
					return false
				}
			case expiryTime:
				if l != 8 {
					return false
				}
			default:
				if tc >= mustUnderstand {
					return false
				}
			}
		default:
			dataTypecodes = append(dataTypecodes, tc)
			switch tc {
			case 0x00: // P2PKH
				if l != 20 {
					return false
				}
				hasP2PKH = true
				hasTransparent = true
			case 0x01: // P2SH
				if l != 20 {
					return false
				}
				hasP2SH = true
				hasTransparent = true
			case 0x02, 0x03: // Sapling, Orchard
				if l != 43 {
					return false
				}
				onlyTransparent = false
			case pqTypecode: // PQ receiver (scheme || commitment)
				// Typecode 0x04 is defined for Revision 2 only, not Revision 0.
				if isR0 || l != pqReceiverLen {
					return false
				}
				hasBonsai = true
				hasTransparent = true
			default:
				onlyTransparent = false
			}
		}
	}
	if len(dataTypecodes) == 0 {
		return false
	}
	if hasP2PKH && hasP2SH {
		return false
	}
	if isR0 && onlyTransparent {
		return false
	}
	if isZU && hasTransparent {
		return false
	}
	if hasBonsai {
		for _, tc := range dataTypecodes {
			// Known receivers disallowed beside PQ: P2PKH, P2SH, Sapling.
			// Orchard (0x03) and unknown receivers (ignored per ZIP 316) are valid.
			if tc == 0x00 || tc == 0x01 || tc == 0x02 {
				return false
			}
		}
	}
	return true
}

var allHRPs = []string{HRPMainnet, HRPTestnet, HRPRegtest}

// bip350Charset is the Bech32 data-part alphabet of BIP 173 and BIP 350.
const bip350Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// sharedCanonical returns the canonical string of the eligible shared vector
// case name on each network, keyed by human-readable part.
func sharedCanonical(t *testing.T, v lookupVectors, name string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, c := range v.Cases {
		if c.Name == name && c.LookupEligible {
			out[vectorHRP[c.Network]] = c.Canonical
		}
	}
	if len(out) != len(allHRPs) {
		t.Fatalf("shared vectors hold %s on %d networks, want %d", name, len(out), len(allHRPs))
	}
	return out
}

// indexer-testing-1: the Bech32m checksum (BIP 350) detects every
// substitution of one character in a string shorter than 1,023 characters,
// so each substituted canonical address must fail with ErrInvalid.
func TestDecodeRejectsEverySingleSubstitution(t *testing.T) {
	tried := 0
	for hrp, s := range sharedCanonical(t, loadLookupVectors(t), "pq_only") {
		// Paired control: the unchanged string decodes on its network.
		if got, _, err := Decode(s); err != nil || got != hrp {
			t.Fatalf("control: Decode(%q) = %q, %v", s, got, err)
		}
		dataStart := len(hrp) + 1
		if s[:dataStart] != hrp+"1" {
			t.Fatalf("%q does not start with %q", s, hrp+"1")
		}
		for i := dataStart; i < len(s); i++ {
			for _, c := range []byte(bip350Charset) {
				if c == s[i] {
					continue
				}
				mutated := s[:i] + string(c) + s[i+1:]
				tried++
				if _, _, err := Decode(mutated); !errors.Is(err, ErrInvalid) {
					t.Errorf("Decode(%q) (position %d) = %v, want ErrInvalid", mutated, i, err)
				}
			}
		}
	}
	// Each canonical string has 88 data characters (91, 95 and 98 characters
	// in all), and each character has 31 substitutes.
	if tried != 3*88*31 {
		t.Fatalf("tried %d substitutions, want %d", tried, 3*88*31)
	}
}

// indexer-testing-5: testdata/SHA256SUMS names the Common commit the lookup
// vectors come from and pins the file's SHA-256. A resync from Common updates
// both lines.
func TestLookupVectorsMatchPinnedCommonFile(t *testing.T) {
	const (
		vectorFile = "pq_ua_lookup_vectors.json"
		commonPath = "crates/zcash_address/src/kind/unified/pq_ua_lookup_vectors.json"
	)
	sums, err := os.ReadFile("testdata/SHA256SUMS")
	if err != nil {
		t.Fatal(err)
	}
	var source []string
	pinned := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(sums)), "\n") {
		if rest, ok := strings.CutPrefix(line, "# source: "); ok {
			source = strings.Fields(rest)
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		sum, name, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("malformed SHA256SUMS line %q", line)
		}
		pinned[name] = sum
	}
	if len(source) != 3 || source[0] != "zakura-core/common" || source[2] != commonPath {
		t.Errorf("source line %q, want \"zakura-core/common <commit> %s\"", source, commonPath)
	} else if commit, err := hex.DecodeString(source[1]); err != nil || len(commit) != 20 {
		t.Errorf("source commit %q is not a full commit hash", source[1])
	}
	data, err := os.ReadFile("testdata/" + vectorFile)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got, want := hex.EncodeToString(sum[:]), pinned[vectorFile]; got != want {
		t.Errorf("SHA-256 of %s = %s, SHA256SUMS records %q", vectorFile, got, want)
	}
}
