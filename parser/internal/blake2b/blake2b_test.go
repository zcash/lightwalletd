// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package blake2b

import (
	"encoding/hex"
	"testing"
)

func sumHex(d *digest, data []byte) string {
	d.Write(data)
	return hex.EncodeToString(d.Sum(nil))
}

// TestRFC7693 checks the BLAKE2b-512 example of RFC 7693 Appendix A.
func TestRFC7693(t *testing.T) {
	const want = "ba80a53f981c4d0d6a2797b69f12f6e94c212f14685ac4b74b12bb6fdbffa2d1" +
		"7d87c5392aab792dc252d5de4533cc9518d38aa8dbf1925ab92386edd4009923"
	if got := sumHex(newDigest(64, make([]byte, 16)), []byte("abc")); got != want {
		t.Errorf("BLAKE2b-512(\"abc\") = %s, want %s", got, want)
	}
}

// TestPersonalized checks personalized BLAKE2b-256 against Python's
// hashlib.blake2b(data, digest_size=32, person=b"ZTxIdOrcActMHash"), where
// data is the n bytes 0, 1, 2, ... (mod 256). The lengths cover empty input,
// exactly one and two full blocks, and a partial final block.
func TestPersonalized(t *testing.T) {
	for _, tt := range []struct {
		n    int
		want string
	}{
		{0, "5402c4bab24393fa72e5ee4178cd8439c44541d87359262dfe76c1b45e989a4c"},
		{128, "076b0709a8625688fe6a6e99d8b23ff7fbdf660ba0ff0f4bea2b878ca45a2801"},
		{256, "6dbc574e74e0ec6fec724e6de3c2a43b6005dd8fb689a2e86e9b718f50989b46"},
		{300, "566757c630eba61358a55028a43df5e25901aa04c1b8337ae4e6ea1dcd6191c9"},
	} {
		data := make([]byte, tt.n)
		for i := range data {
			data[i] = byte(i)
		}
		// Feed the input in every chunk size up to two blocks, so buffering
		// across block boundaries is exercised.
		for chunk := 1; chunk <= 2*BlockSize; chunk++ {
			h := New256([]byte("ZTxIdOrcActMHash"))
			for rest := data; len(rest) > 0; {
				k := min(chunk, len(rest))
				h.Write(rest[:k])
				rest = rest[k:]
			}
			if got := hex.EncodeToString(h.Sum(nil)); got != tt.want {
				t.Fatalf("%d bytes in chunks of %d: got %s, want %s", tt.n, chunk, got, tt.want)
			}
		}
	}
}

// TestSumDoesNotChangeState checks that more input can be written after Sum,
// and that Reset restores the initial state.
func TestSumDoesNotChangeState(t *testing.T) {
	// ZIP 248 gives this digest of the empty input (S.4b, pq_spent_outputs_digest).
	const empty = "a75ca9c4c29a38765ce37eeae16602daa650c1b1e89c2b08373602761da37aa9"
	h := New256([]byte("ZTxPqSpentOutHsh"))
	if got := hex.EncodeToString(h.Sum(nil)); got != empty {
		t.Fatalf("empty input: got %s, want %s", got, empty)
	}
	h.Write([]byte("abc"))
	once := h.Sum(nil)
	if got := h.Sum(nil); string(got) != string(once) {
		t.Fatal("second Sum differs from the first")
	}
	h.Reset()
	if got := hex.EncodeToString(h.Sum(nil)); got != empty {
		t.Fatalf("after Reset: got %s, want %s", got, empty)
	}
	if h.Size() != Size256 || h.BlockSize() != BlockSize {
		t.Fatalf("Size() = %d, BlockSize() = %d", h.Size(), h.BlockSize())
	}
}

func TestNew256BadPersonalization(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("New256 accepted a 15-byte personalization")
		}
	}()
	New256([]byte("ZTxIdHeadersH_7"))
}
