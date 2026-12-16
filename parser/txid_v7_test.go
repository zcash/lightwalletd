// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package parser

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser/internal/bytestring"
)

// testdata/zip_0248_tx.json and testdata/zip_0248.json are copied unchanged
// from test-vectors/json/ in https://github.com/zcash/zcash-test-vectors at
// commit 6a879331667069e13b206aef42d8713fc9011ecf (master; the files were
// last changed in dcd4c78e63ca0973f4028b5e38b11ddb82513876).

// zip248BranchID is the consensus branch ID used by the ZIP 248 test vectors.
const zip248BranchID = 0x42e13092

// loadZIP248Vectors returns the rows of a zcash-test-vectors JSON file,
// without its source and header rows.
func loadZIP248Vectors(t *testing.T, path string) [][]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]json.RawMessage
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) < 3 {
		t.Fatalf("%s has no vectors", path)
	}
	return rows[2:]
}

// vectorString decodes a JSON string field of a test vector row.
func vectorString(t *testing.T, field json.RawMessage) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(field, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// vectorBytes decodes a hex-encoded JSON string field of a test vector row.
func vectorBytes(t *testing.T, field json.RawMessage) []byte {
	t.Helper()
	b, err := hex.DecodeString(vectorString(t, field))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestZIP248TxIDVectors(t *testing.T) {
	rows := loadZIP248Vectors(t, "../testdata/zip_0248_tx.json")
	if len(rows) != 20 {
		t.Fatalf("got %d vectors, want 20", len(rows))
	}
	for _, row := range rows {
		scenario := vectorString(t, row[0])
		tx := parseV7Tx(t, vectorBytes(t, row[2]))
		txid, err := tx.ZIP248TxID()
		if err != nil {
			t.Fatalf("%s: %v", scenario, err)
		}
		// The vectors give the txid in internal byte order, as stored by
		// SetTxID; GetDisplayHashString reverses it.
		if got, want := hash32.Encode(txid), vectorString(t, row[3]); got != want {
			t.Errorf("%s: txid %s, want %s", scenario, got, want)
		}
	}
}

// TestZIP248DigestVectors checks every node of zip_0248.json, each given as a
// personalization and a preimage, against zip248Digest. Coinbase effects
// leaves, whose preimage is the bundle payload, are also checked through
// v7BundleEffectsDigest.
func TestZIP248DigestVectors(t *testing.T) {
	rows := loadZIP248Vectors(t, "../testdata/zip_0248.json")
	for _, row := range rows {
		name := vectorString(t, row[0])
		want := vectorBytes(t, row[1])
		personalization := vectorBytes(t, row[2])
		preimage := vectorBytes(t, row[3])
		if got := zip248Digest(string(personalization), preimage); !bytes.Equal(got, want) {
			t.Errorf("%s: got %x, want %x", name, got, want)
		}
		if strings.HasPrefix(name, "coinbase") && strings.HasSuffix(name, ".effects-leaf") {
			e := v7BundleData{id: v7BundleID{bundleTypeCoinbase, 0}, data: preimage}
			got, err := v7BundleEffectsDigest(e)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s: v7BundleEffectsDigest = %x, %v; want %x", name, got, err, want)
			}
		}
	}
}

// TestZIP248TxIDNodeVectorScenarios rebuilds the transactions of the
// zip_0248.json scenarios whose effecting data the vectors give in full (no
// effecting bundles, or only a coinbase bundle), and checks their txids.
func TestZIP248TxIDNodeVectorScenarios(t *testing.T) {
	nodes := make(map[string][2][]byte) // name -> digest, preimage
	for _, row := range loadZIP248Vectors(t, "../testdata/zip_0248.json") {
		nodes[vectorString(t, row[0])] = [2][]byte{vectorBytes(t, row[1]), vectorBytes(t, row[3])}
	}
	for _, scenario := range []string{"empty", "fee", "coinbase", "coinbase-signals"} {
		var deltas []v7TestDelta
		s := bytestring.String(nodes[scenario+".value-pool-deltas"][1])
		for !s.Empty() {
			var d v7TestDelta
			if !s.ReadCompactSize(&d.bundleType) || !s.ReadCompactSize(&d.variant) || !s.ReadInt64(&d.value) {
				t.Fatalf("%s: bad value-pool-deltas preimage", scenario)
			}
			deltas = append(deltas, d)
		}
		var effects []v7TestBundle
		if leaf, ok := nodes[scenario+".effects-leaf"]; ok {
			effects = []v7TestBundle{{bundleTypeCoinbase, 0, leaf[1]}}
		}
		raw := buildV7Tx(zip248BranchID, deltas, effects, nil)
		if header := nodes[scenario+".header"][1]; !bytes.Equal(raw[:v7CommonFieldsSize], header) {
			t.Fatalf("%s: common fields %x, want %x", scenario, raw[:v7CommonFieldsSize], header)
		}
		txid, err := parseV7Tx(t, raw).ZIP248TxID()
		if err != nil {
			t.Fatalf("%s: %v", scenario, err)
		}
		if want := nodes[scenario+".txid"][0]; !bytes.Equal(txid[:], want) {
			t.Errorf("%s: txid %x, want %x", scenario, txid, want)
		}
	}
}

func TestZIP248TxIDRejectsUnknownEffects(t *testing.T) {
	deltas := []v7TestDelta{{bundleTypeTransparent, 0, -1000}, {bundleTypeFee, 0, 1000}}
	transparent := v7TransparentEffects(nil, []txOut{{Value: 1000, Script: []byte{0x51}}}, 0)
	for _, tt := range []struct {
		name    string
		effects []v7TestBundle
		want    string
	}{
		{
			name:    "unknown bundle type",
			effects: []v7TestBundle{{bundleTypeTransparent, 0, transparent}, {99, 7, []byte{1, 2, 3}}},
			want:    "bundle type 99 variant 7",
		},
		{
			// The parser skips the payload of an unknown type opaquely, even
			// for a registered type that has no effecting data.
			name:    "registered type without effecting data",
			effects: []v7TestBundle{{bundleTypeTransparent, 0, transparent}, {bundleTypeNSM, 0, nil}},
			want:    "bundle type 6 variant 0",
		},
	} {
		tx := parseV7Tx(t, buildV7Tx(zip248BranchID, deltas, tt.effects, nil))
		_, err := tx.ZIP248TxID()
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got error %v, want one mentioning %q", tt.name, err, tt.want)
		}
	}
}

func TestZIP248TxIDRejectsOtherVersions(t *testing.T) {
	rows := loadZIP248Vectors(t, "../testdata/tx_v5.json")
	tx := NewTransaction()
	if _, err := tx.ParseFromSlice(vectorBytes(t, rows[0][0])); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ZIP248TxID(); !errors.Is(err, ErrNotV7) || !strings.Contains(err.Error(), "version 5") {
		t.Fatalf("v5 transaction: got error %v", err)
	}
	if _, err := NewTransaction().ZIP248TxID(); !errors.Is(err, ErrNotV7) {
		t.Fatalf("unparsed transaction: got error %v", err)
	}
}

func TestAppendCompactSize(t *testing.T) {
	for _, tt := range []struct {
		n    int
		want string
	}{
		{0, "00"},
		{252, "fc"},
		{253, "fdfd00"},
		{0xFFFF, "fdffff"},
		{0x10000, "fe00000100"},
		{1 << 25, "fe00000002"}, // the largest value ReadCompactSize accepts
	} {
		got := appendCompactSize(nil, tt.n)
		if hex.EncodeToString(got) != tt.want {
			t.Errorf("appendCompactSize(%d) = %x, want %s", tt.n, got, tt.want)
		}
		s := bytestring.String(got)
		var n int
		if !s.ReadCompactSize(&n) || n != tt.n || !s.Empty() {
			t.Errorf("ReadCompactSize(%x) = %d, want %d", got, n, tt.n)
		}
	}
}
