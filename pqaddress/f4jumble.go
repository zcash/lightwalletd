// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package pqaddress

// F4Jumble (ZIP 316, "Jumbling") is a 4-round unkeyed Feistel construction
// over BLAKE2b. Unified Address encodings apply it to the raw encoding plus
// its 16-byte padding.

const (
	f4MinLen  = 38      // ZIP 316 Revision 2 lower bound
	f4MaxLen  = 4194368 // (2^16 + 1) * 64
	f4HashLen = 64      // l_H
)

// f4H is H_i: BLAKE2b with an outLen-byte digest, personalized by
// "UA_F4Jumble_H" || [i, 0, 0].
func f4H(i byte, u []byte, outLen int) []byte {
	p := [16]byte{'U', 'A', '_', 'F', '4', 'J', 'u', 'm', 'b', 'l', 'e', '_', 'H', i}
	return blake2b(outLen, &p, u)
}

// f4G is G_i: the first outLen bytes of BLAKE2b-512 hashes of u, personalized
// by "UA_F4Jumble_G" || [i] || I2LEOSP16(j) for j = 0, 1, ...
func f4G(i byte, u []byte, outLen int) []byte {
	out := make([]byte, 0, outLen+f4HashLen)
	for j := 0; len(out) < outLen; j++ {
		p := [16]byte{'U', 'A', '_', 'F', '4', 'J', 'u', 'm', 'b', 'l', 'e', '_', 'G', i, byte(j), byte(j >> 8)}
		out = append(out, blake2b(f4HashLen, &p, u)...)
	}
	return out[:outLen]
}

func xorInto(dst, src []byte) {
	for k := range dst {
		dst[k] ^= src[k]
	}
}

// f4Split returns the left and right parts of m, which alias m.
func f4Split(m []byte) (left, right []byte) {
	l := len(m) / 2
	if l > f4HashLen {
		l = f4HashLen
	}
	return m[:l], m[l:]
}

func f4LenOK(n int) bool { return n >= f4MinLen && n <= f4MaxLen }

// f4Jumble returns F4Jumble(m). len(m) must satisfy f4LenOK.
func f4Jumble(m []byte) []byte {
	out := append([]byte(nil), m...)
	a, b := f4Split(out)
	xorInto(b, f4G(0, a, len(b))) // x
	xorInto(a, f4H(0, b, len(a))) // y
	xorInto(b, f4G(1, a, len(b))) // d
	xorInto(a, f4H(1, b, len(a))) // c
	return out
}

// f4JumbleInv returns F4Jumble^-1(m). len(m) must satisfy f4LenOK.
func f4JumbleInv(m []byte) []byte {
	out := append([]byte(nil), m...)
	c, d := f4Split(out)
	xorInto(c, f4H(1, d, len(c))) // y
	xorInto(d, f4G(1, c, len(d))) // x
	xorInto(c, f4H(0, d, len(c))) // a
	xorInto(d, f4G(0, c, len(d))) // b
	return out
}
