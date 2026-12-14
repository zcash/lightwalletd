// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package frontend

import (
	"encoding/binary"
	"math/bits"
	"strings"
	"testing"

	"github.com/zcash/lightwalletd/pqaddress"
)

var frontendBlake2bIV = [8]uint64{
	0x6a09e667f3bcc908, 0xbb67ae8584caa73b, 0x3c6ef372fe94f82b, 0xa54ff53a5f1d36f1,
	0x510e527fade682d1, 0x9b05688c2b3e6c1f, 0x1f83d9abfb41bd6b, 0x5be0cd19137e2179,
}

var frontendBlake2bSigma = [12][16]byte{
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
	{11, 8, 12, 0, 5, 2, 15, 13, 10, 14, 3, 6, 7, 1, 9, 4},
	{7, 9, 3, 1, 13, 12, 11, 14, 2, 6, 5, 10, 4, 0, 15, 8},
	{9, 0, 5, 7, 2, 4, 10, 15, 14, 1, 11, 12, 6, 8, 3, 13},
	{2, 12, 6, 10, 0, 11, 8, 3, 4, 13, 7, 5, 15, 14, 1, 9},
	{12, 5, 1, 15, 14, 13, 4, 10, 0, 7, 6, 3, 9, 2, 8, 11},
	{13, 11, 7, 14, 12, 1, 3, 9, 5, 0, 15, 4, 8, 6, 2, 10},
	{6, 15, 14, 9, 11, 3, 0, 8, 12, 2, 13, 7, 1, 4, 10, 5},
	{10, 2, 8, 4, 7, 6, 1, 5, 15, 11, 9, 14, 3, 12, 13, 0},
	{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15},
	{14, 10, 4, 8, 9, 15, 13, 6, 1, 12, 0, 2, 11, 7, 5, 3},
}

func frontendBlake2b(outLen int, personal *[16]byte, msg []byte) []byte {
	var h [8]uint64
	copy(h[:], frontendBlake2bIV[:])
	h[0] ^= uint64(outLen) | 1<<16 | 1<<24
	h[6] ^= binary.LittleEndian.Uint64(personal[0:8])
	h[7] ^= binary.LittleEndian.Uint64(personal[8:16])

	var block [128]byte
	var counter uint64
	for len(msg) > 128 {
		counter += 128
		frontendBlake2bCompress(&h, msg[:128], counter, false)
		msg = msg[128:]
	}
	counter += uint64(len(msg))
	copy(block[:], msg)
	frontendBlake2bCompress(&h, block[:], counter, true)

	out := make([]byte, 64)
	for i, v := range h {
		binary.LittleEndian.PutUint64(out[8*i:], v)
	}
	return out[:outLen]
}

func frontendBlake2bCompress(h *[8]uint64, block []byte, counter uint64, last bool) {
	var m [16]uint64
	for i := range m {
		m[i] = binary.LittleEndian.Uint64(block[8*i:])
	}
	var v [16]uint64
	copy(v[:8], h[:])
	copy(v[8:], frontendBlake2bIV[:])
	v[12] ^= counter
	if last {
		v[14] = ^v[14]
	}
	g := func(a, b, c, d int, x, y uint64) {
		v[a] += v[b] + x
		v[d] = bits.RotateLeft64(v[d]^v[a], -32)
		v[c] += v[d]
		v[b] = bits.RotateLeft64(v[b]^v[c], -24)
		v[a] += v[b] + y
		v[d] = bits.RotateLeft64(v[d]^v[a], -16)
		v[c] += v[d]
		v[b] = bits.RotateLeft64(v[b]^v[c], -63)
	}
	for _, s := range frontendBlake2bSigma {
		g(0, 4, 8, 12, m[s[0]], m[s[1]])
		g(1, 5, 9, 13, m[s[2]], m[s[3]])
		g(2, 6, 10, 14, m[s[4]], m[s[5]])
		g(3, 7, 11, 15, m[s[6]], m[s[7]])
		g(0, 5, 10, 15, m[s[8]], m[s[9]])
		g(1, 6, 11, 12, m[s[10]], m[s[11]])
		g(2, 7, 8, 13, m[s[12]], m[s[13]])
		g(3, 4, 9, 14, m[s[14]], m[s[15]])
	}
	for i := range h {
		h[i] ^= v[i] ^ v[i+8]
	}
}

func frontendF4Jumble(m []byte) []byte {
	const hashLen = 64
	out := append([]byte(nil), m...)
	l := len(out) / 2
	if l > hashLen {
		l = hashLen
	}
	a, b := out[:l], out[l:]

	xorInto := func(dst, src []byte) {
		for k := range dst {
			dst[k] ^= src[k]
		}
	}
	f4H := func(i byte, u []byte, outLen int) []byte {
		p := [16]byte{'U', 'A', '_', 'F', '4', 'J', 'u', 'm', 'b', 'l', 'e', '_', 'H', i}
		return frontendBlake2b(outLen, &p, u)
	}
	f4G := func(i byte, u []byte, outLen int) []byte {
		gOut := make([]byte, 0, outLen+hashLen)
		for j := 0; len(gOut) < outLen; j++ {
			p := [16]byte{'U', 'A', '_', 'F', '4', 'J', 'u', 'm', 'b', 'l', 'e', '_', 'G', i, byte(j), byte(j >> 8)}
			gOut = append(gOut, frontendBlake2b(hashLen, &p, u)...)
		}
		return gOut[:outLen]
	}

	xorInto(b, f4G(0, a, len(b)))
	xorInto(a, f4H(0, b, len(a)))
	xorInto(b, f4G(1, a, len(b)))
	xorInto(a, f4H(1, b, len(a)))
	return out
}

func frontendBech32mEncode(hrp string, data []byte) string {
	const (
		charset      = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
		bech32mConst = 0x2bc830a3
		checksumLen  = 6
	)
	polymod := func(values []byte) uint32 {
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
	hrpExpand := func(s string) []byte {
		out := make([]byte, 0, 2*len(s)+1)
		for i := 0; i < len(s); i++ {
			out = append(out, s[i]>>5)
		}
		out = append(out, 0)
		for i := 0; i < len(s); i++ {
			out = append(out, s[i]&31)
		}
		return out
	}

	var words []byte
	var acc, bitsAcc uint32
	for _, b := range data {
		acc = acc<<8 | uint32(b)
		bitsAcc += 8
		for bitsAcc >= 5 {
			bitsAcc -= 5
			words = append(words, byte(acc>>bitsAcc)&31)
		}
	}
	if bitsAcc > 0 {
		words = append(words, byte(acc<<(5-bitsAcc))&31)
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

// encodeFrontendPQWithExpiry builds a ZIP 316 Revision 2 PQ address carrying
// an Address Expiry Height (0xE0) metadata item alongside the PQ receiver (0x04).
func encodeFrontendPQWithExpiry(hrp string, lock pqaddress.Lock, height uint32, uppercase bool) string {
	var raw []byte
	raw = append(raw, 0x04, 33, lock.Scheme)
	raw = append(raw, lock.Commitment[:]...)
	raw = append(raw, 0xE0, 4)
	raw = binary.LittleEndian.AppendUint32(raw, height)
	var pad [16]byte
	copy(pad[:], hrp)
	raw = append(raw, pad[:]...)
	s := frontendBech32mEncode(hrp, frontendF4Jumble(raw))
	if uppercase {
		return strings.ToUpper(s)
	}
	return s
}

func TestEncodeFrontendPQWithExpiryMatchesVector(t *testing.T) {
	var commitment [32]byte
	copy(commitment[:], vectorCommitment())
	lock := pqaddress.Lock{Format: 0, Scheme: 1, Commitment: commitment}
	got := encodeFrontendPQWithExpiry(pqaddress.HRPRegtest, lock, 3_000_000, false)
	if got != pqAddrRegtestExpiry {
		t.Fatalf("encodeFrontendPQWithExpiry mismatch:\ngot:  %s\nwant: %s", got, pqAddrRegtestExpiry)
	}
}
