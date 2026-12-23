// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package hash32

import (
	"bytes"
	"testing"
)

func TestSliceLength(t *testing.T) {
	for _, n := range []int{0, 31, 33} {
		if _, err := FromSlice(make([]byte, n)); err == nil {
			t.Errorf("FromSlice accepted %d bytes", n)
		}
		if _, err := ReverseSlice(make([]byte, n)); err == nil {
			t.Errorf("ReverseSlice accepted %d bytes", n)
		}
	}

	in, reversed := make([]byte, 32), make([]byte, 32)
	for i := range in {
		in[i], reversed[31-i] = byte(i), byte(i)
	}
	if got, err := FromSlice(in); err != nil || !bytes.Equal(got[:], in) {
		t.Errorf("FromSlice: got %x, %v", got, err)
	}
	if got, err := ReverseSlice(in); err != nil || !bytes.Equal(got, reversed) {
		t.Errorf("ReverseSlice: got %x, %v", got, err)
	}
}
