// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

// Package pqaddress decodes and encodes post-quantum (PQ) addresses.
//
// A PQ address is a ZIP 316 Revision 2 Unified Address whose only data item
// is one PQ receiver: typecode 0x04 (provisional), whose 33 bytes are a
// 1-byte signature scheme followed by the 32-byte commitment of a format 0
// output. Its human-readable part
// (HRP) names the network: "tu" (Mainnet), "tutest" (Testnet and other test
// networks) or "turegtest" (Regtest). Address Expiry items (0xE0, 0xE1) are
// accepted and ignored, because an expired address can still hold coins. Any
// other MUST-understand item (0xE2 to 0xFC) makes the string invalid, and
// other metadata items are ignored, as ZIP 316 requires.
//
// Several strings can name one lock. Encode returns the canonical one:
// lowercase and without metadata items. This matches the lookup rule of
// Zakura's address RPCs; see the plan "Using UA R2 Address" (pqt-ua).
package pqaddress

import (
	"errors"
	"fmt"
	"strings"
)

// The human-readable parts of PQ addresses.
const (
	HRPMainnet = "tu"
	HRPTestnet = "tutest"
	HRPRegtest = "turegtest"
)

const (
	// MaxLen is the longest string Decode accepts. It is checked before any
	// decoding, because ZIP 316 allows encodings of several MiB.
	MaxLen = 256

	pqTypecode     = 0x04
	commitmentLen  = 32
	pqReceiverLen  = 1 + commitmentLen
	paddingLen     = 16
	metadataMin    = 0xC0
	metadataMax    = 0xFC
	mustUnderstand = 0xE0
	expiryHeight   = 0xE0
	expiryTime     = 0xE1
	maxCompactSize = 0x02000000
)

// Lock is what a PQ output is locked to: a parameter set (format, scheme) and
// a 32-byte commitment to its spending script.
type Lock struct {
	Format     uint8
	Scheme     uint8
	Commitment [commitmentLen]byte
}

// Defined reports whether (Format, Scheme) names a parameter set with a PQ
// address. Typecode 0x04 carries format 0 with any 1-byte scheme.
func (l Lock) Defined() bool {
	return l.Format == 0
}

// ErrInvalid is the error for a string that is not a valid PQ address.
// Decode wraps it with the reason.
var ErrInvalid = errors.New("not a valid PQ address")

func invalid(reason string) error { return fmt.Errorf("%w: %s", ErrInvalid, reason) }

// WrongNetworkError is the error for a valid PQ address of another network.
type WrongNetworkError struct {
	HRP  string // the address's human-readable part
	Want string // the served network's human-readable part
}

func (e *WrongNetworkError) Error() string {
	return fmt.Sprintf("PQ address prefix %q is not valid for this network (want %q)", e.HRP, e.Want)
}

// HRPForChain returns the human-readable part of PQ addresses on the chain
// that getblockchaininfo names: "main" or "regtest", or any other test chain.
func HRPForChain(chain string) string {
	switch chain {
	case "main":
		return HRPMainnet
	case "regtest":
		return HRPRegtest
	}
	return HRPTestnet
}

// Decode parses s as a PQ address for any network. It returns the address's
// lowercase human-readable part and its lock. Any other string, including a
// valid Unified Address with another item, gets an error that wraps
// ErrInvalid.
func Decode(s string) (string, Lock, error) {
	if len(s) > MaxLen {
		return "", Lock{}, invalid("too long")
	}
	hrp, raw, err := bech32mDecode(s)
	if err != nil {
		return "", Lock{}, err
	}
	if hrp != HRPMainnet && hrp != HRPTestnet && hrp != HRPRegtest {
		return "", Lock{}, invalid("not a tu address")
	}
	if !f4LenOK(len(raw)) {
		return "", Lock{}, invalid("bad length")
	}
	raw = f4JumbleInv(raw)
	items, pad := raw[:len(raw)-paddingLen], raw[len(raw)-paddingLen:]
	if string(pad) != string(hrpPadding(hrp)) {
		return "", Lock{}, invalid("bad padding")
	}
	receiver, err := parseItems(items)
	if err != nil {
		return "", Lock{}, err
	}
	lock := Lock{Format: 0, Scheme: receiver[0]}
	copy(lock.Commitment[:], receiver[1:])
	return hrp, lock, nil
}

// parseItems applies the lookup rule to the raw items of a Unified Address
// and returns the PQ receiver's 33-byte payload (scheme || commitment).
func parseItems(b []byte) ([]byte, error) {
	var receiver []byte
	data := 0
	prev := int64(-1)
	for len(b) > 0 {
		tc, n := readCompactSize(b)
		if n == 0 {
			return nil, invalid("bad typecode")
		}
		b = b[n:]
		l, n := readCompactSize(b)
		if n == 0 || l > uint64(len(b)-n) {
			return nil, invalid("bad item length")
		}
		value := b[n : n+int(l)]
		b = b[n+int(l):]
		if int64(tc) <= prev {
			return nil, invalid("items out of order or repeated")
		}
		prev = int64(tc)
		switch {
		case tc == expiryHeight && l == 4, tc == expiryTime && l == 8:
			// Address Expiry does not affect a lookup.
		case tc == expiryHeight, tc == expiryTime:
			return nil, invalid("bad expiry item")
		case tc >= mustUnderstand && tc <= metadataMax:
			return nil, invalid("unknown MUST-understand item")
		case tc >= metadataMin && tc <= metadataMax:
			// An unknown SHOULD-understand item is ignored.
		default:
			data++
			if tc != pqTypecode || l != pqReceiverLen {
				return nil, invalid("not a single PQ receiver")
			}
			receiver = value
		}
	}
	if data != 1 {
		return nil, invalid("not a single PQ receiver")
	}
	return receiver, nil
}

// readCompactSize reads a minimally encoded CompactSize no greater than
// 0x02000000 from the start of b. It returns the number of bytes read, or 0
// if b does not start with one.
func readCompactSize(b []byte) (uint64, int) {
	if len(b) == 0 {
		return 0, 0
	}
	var n int
	var min uint64
	switch b[0] {
	case 0xfd:
		n, min = 3, 0xfd
	case 0xfe:
		n, min = 5, 0x10000
	case 0xff:
		n, min = 9, 0x100000000
	default:
		return uint64(b[0]), 1
	}
	if len(b) < n {
		return 0, 0
	}
	var v uint64
	for i := n - 1; i >= 1; i-- {
		v = v<<8 | uint64(b[i])
	}
	if v < min || v > maxCompactSize {
		return 0, 0
	}
	return v, n
}

// Parse decodes s as a PQ address for the network whose human-readable part
// is hrp. A valid address of another network gets a *WrongNetworkError.
func Parse(s, hrp string) (Lock, error) {
	got, lock, err := Decode(s)
	if err != nil {
		return Lock{}, err
	}
	if got != hrp {
		return Lock{}, &WrongNetworkError{HRP: got, Want: hrp}
	}
	return lock, nil
}

// Encode returns the canonical PQ address of lock under the human-readable
// part hrp: lowercase, without metadata items. It panics if lock is not
// Defined.
func Encode(hrp string, lock Lock) string {
	if !lock.Defined() {
		panic("pqaddress: no PQ address for this format and scheme")
	}
	raw := append([]byte{pqTypecode, pqReceiverLen, lock.Scheme}, lock.Commitment[:]...)
	return encodeUA(hrp, raw)
}

// encodeUA returns the Unified Address string of the raw items under hrp.
func encodeUA(hrp string, items []byte) string {
	padded := append(append([]byte(nil), items...), hrpPadding(hrp)...)
	return bech32mEncode(hrp, f4Jumble(padded))
}

// hrpPadding returns hrp padded with zero bytes to 16 bytes.
func hrpPadding(hrp string) []byte {
	p := make([]byte, paddingLen)
	copy(p, hrp)
	return p
}

// Bech32m (BIP 350), without BIP 173's 90-character limit, as ZIP 316 uses it.

const (
	charset      = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	bech32mConst = 0x2bc830a3
	checksumLen  = 6
)

// bech32mDecode returns the lowercase HRP and the data bytes of s. The string
// must be all lowercase or all uppercase, and the padding bits of the data
// must be fewer than 5 and zero.
func bech32mDecode(s string) (string, []byte, error) {
	for i := 0; i < len(s); i++ {
		if s[i] < 33 || s[i] > 126 {
			return "", nil, invalid("bad character")
		}
	}
	lower := strings.ToLower(s)
	if lower != s && strings.ToUpper(s) != s {
		return "", nil, invalid("mixed case")
	}
	sep := strings.LastIndexByte(lower, '1')
	if sep < 1 || len(lower)-sep-1 < checksumLen {
		return "", nil, invalid("no separator")
	}
	hrp, data := lower[:sep], lower[sep+1:]
	words := make([]byte, len(data))
	for i := range data {
		w := strings.IndexByte(charset, data[i])
		if w < 0 {
			return "", nil, invalid("bad character")
		}
		words[i] = byte(w)
	}
	if polymod(append(hrpExpand(hrp), words...)) != bech32mConst {
		return "", nil, invalid("bad checksum")
	}
	var out []byte
	var acc, bits uint32
	for _, w := range words[:len(words)-checksumLen] {
		acc = acc<<5 | uint32(w)
		bits += 5
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(acc>>bits))
		}
	}
	if bits >= 5 || acc&(1<<bits-1) != 0 {
		return "", nil, invalid("bad padding bits")
	}
	return hrp, out, nil
}

// bech32mEncode returns the lowercase Bech32m string of data under hrp.
func bech32mEncode(hrp string, data []byte) string {
	var words []byte
	var acc, bits uint32
	for _, b := range data {
		acc = acc<<8 | uint32(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			words = append(words, byte(acc>>bits)&31)
		}
	}
	if bits > 0 {
		words = append(words, byte(acc<<(5-bits))&31)
	}
	chk := polymod(append(append(hrpExpand(hrp), words...), make([]byte, checksumLen)...)) ^ bech32mConst
	for i := 0; i < checksumLen; i++ {
		words = append(words, byte(chk>>(5*(checksumLen-1-i)))&31)
	}
	var sb strings.Builder
	sb.WriteString(hrp)
	sb.WriteByte('1')
	for _, w := range words {
		sb.WriteByte(charset[w])
	}
	return sb.String()
}

func polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i, g := range gen {
			if (top>>i)&1 != 0 {
				chk ^= g
			}
		}
	}
	return chk
}

func hrpExpand(hrp string) []byte {
	out := make([]byte, 0, 2*len(hrp)+1)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}
