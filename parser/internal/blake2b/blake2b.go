// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

// Package blake2b implements unkeyed BLAKE2b (RFC 7693) with the 16-byte
// personalization parameter, which golang.org/x/crypto/blake2b does not
// expose. Zcash transaction digests such as those of ZIP 248 are
// personalized BLAKE2b-256 hashes.
//
// This is a straightforward implementation of RFC 7693, written for clarity
// rather than speed.
package blake2b

import (
	"encoding/binary"
	"hash"
	"math/bits"
)

const (
	// BlockSize is the block size of BLAKE2b in bytes.
	BlockSize = 128
	// Size256 is the size of a BLAKE2b-256 digest in bytes.
	Size256 = 32
)

// iv is the initialization vector of RFC 7693 section 2.6.
var iv = [8]uint64{
	0x6a09e667f3bcc908, 0xbb67ae8584caa73b, 0x3c6ef372fe94f82b, 0xa54ff53a5f1d36f1,
	0x510e527fade682d1, 0x9b05688c2b3e6c1f, 0x1f83d9abfb41bd6b, 0x5be0cd19137e2179,
}

// sigma is the message schedule of RFC 7693 section 2.7. Rounds 10 and 11
// reuse rows 0 and 1.
var sigma = [10][16]byte{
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
}

type digest struct {
	h    [8]uint64
	t    uint64 // bytes compressed so far; the high word of the counter is always 0
	buf  [BlockSize]byte
	n    int // number of bytes buffered in buf
	size int

	personalization [16]byte
}

// New256 returns a hash.Hash computing unkeyed BLAKE2b-256 with no salt and
// the given personalization. It panics if personalization is not 16 bytes.
func New256(personalization []byte) hash.Hash {
	return newDigest(Size256, personalization)
}

func newDigest(size int, personalization []byte) *digest {
	if len(personalization) != 16 {
		panic("blake2b: personalization must be 16 bytes")
	}
	d := &digest{size: size}
	copy(d.personalization[:], personalization)
	d.Reset()
	return d
}

func (d *digest) Size() int      { return d.size }
func (d *digest) BlockSize() int { return BlockSize }

// Reset sets h to the initialization vector XORed with the parameter block:
// the digest length, a zero key length, fanout and depth 1, a zero salt, and
// the personalization in the last 16 bytes.
func (d *digest) Reset() {
	d.h = iv
	d.h[0] ^= 0x01010000 | uint64(d.size)
	d.h[6] ^= binary.LittleEndian.Uint64(d.personalization[:8])
	d.h[7] ^= binary.LittleEndian.Uint64(d.personalization[8:])
	d.t, d.n = 0, 0
}

func (d *digest) Write(p []byte) (int, error) {
	written := len(p)
	for len(p) > 0 {
		// The last block is compressed with the final-block flag set, so a
		// full buffer is compressed only once more input arrives.
		if d.n == BlockSize {
			d.t += BlockSize
			d.compress(false)
			d.n = 0
		}
		copied := copy(d.buf[d.n:], p)
		d.n += copied
		p = p[copied:]
	}
	return written, nil
}

// Sum appends the digest to b. It does not change the underlying hash state.
func (d *digest) Sum(b []byte) []byte {
	final := *d
	clear(final.buf[final.n:])
	final.t += uint64(final.n)
	final.compress(true)
	var out [64]byte
	for i, v := range final.h {
		binary.LittleEndian.PutUint64(out[8*i:], v)
	}
	return append(b, out[:d.size]...)
}

// compress is the compression function F of RFC 7693 section 3.2, applied to
// the buffered block.
func (d *digest) compress(last bool) {
	var m [16]uint64
	for i := range m {
		m[i] = binary.LittleEndian.Uint64(d.buf[8*i:])
	}
	var v [16]uint64
	copy(v[:8], d.h[:])
	copy(v[8:], iv[:])
	v[12] ^= d.t
	if last {
		v[14] = ^v[14]
	}
	for i := range 12 {
		s := &sigma[i%10]
		g(&v, 0, 4, 8, 12, m[s[0]], m[s[1]])
		g(&v, 1, 5, 9, 13, m[s[2]], m[s[3]])
		g(&v, 2, 6, 10, 14, m[s[4]], m[s[5]])
		g(&v, 3, 7, 11, 15, m[s[6]], m[s[7]])
		g(&v, 0, 5, 10, 15, m[s[8]], m[s[9]])
		g(&v, 1, 6, 11, 12, m[s[10]], m[s[11]])
		g(&v, 2, 7, 8, 13, m[s[12]], m[s[13]])
		g(&v, 3, 4, 9, 14, m[s[14]], m[s[15]])
	}
	for i := range d.h {
		d.h[i] ^= v[i] ^ v[i+8]
	}
}

// g is the mixing function G of RFC 7693 section 3.1.
func g(v *[16]uint64, a, b, c, d int, x, y uint64) {
	v[a] += v[b] + x
	v[d] = bits.RotateLeft64(v[d]^v[a], -32)
	v[c] += v[d]
	v[b] = bits.RotateLeft64(v[b]^v[c], -24)
	v[a] += v[b] + y
	v[d] = bits.RotateLeft64(v[d]^v[a], -16)
	v[c] += v[d]
	v[b] = bits.RotateLeft64(v[b]^v[c], -63)
}
