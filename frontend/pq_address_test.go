// Copyright (c) 2019-present The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package frontend

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/pqaddress"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The canonical PQ addresses of format 0, scheme 1, commitment 0x20..=0x3f,
// under each network's human-readable part. pqAddrRegtestExpiry names the same
// key as pqAddrRegtest with an Address Expiry Height item (height 16).
const (
	pqAddrMainnet       = "tu1yweadkt6xp0s309relwhm44njehv35xdy64edhdmt9kwezxzyl3ecd6xnr3tapsgwqfv8u3j4dserc6h8ctuvh58"
	pqAddrTestnet       = "tutest1t608s4t9qzr0a06wdfgs0z98fn6d25xts7m43dw0dur6h8npwtxjgttq5kaz9rjhsmw5mm39v5x3mtvqpu703tfx"
	pqAddrRegtest       = "turegtest1mhglswmzvy6tezcwhg9ka3gtk4wpz4d2fhncx0fyw0jyg5qcn4ex66te43g332hutsrayxuglaxlg46ry5uyjr6z"
	pqAddrRegtestExpiry = "turegtest1hk7793e4xk9k7vseukkrqc9d46n289gswm2nt3kem5tpy6hvtx3xgqvq9kxprj9rj4asq99e4km3n2pevjsmqgv05gcs5g7ghr"
)

func vectorCommitment() []byte {
	c := make([]byte, 32)
	for i := range c {
		c[i] = byte(0x20 + i)
	}
	return c
}

func TestCheckAddressAcceptsVectorsOnTheirChain(t *testing.T) {
	defer resetGlobals()
	for _, tc := range []struct{ hrp, addr string }{
		{pqaddress.HRPMainnet, pqAddrMainnet},
		{pqaddress.HRPTestnet, pqAddrTestnet},
		{pqaddress.HRPRegtest, pqAddrRegtest},
	} {
		common.SetPQSupport(tc.hrp, true)
		for _, addr := range []string{tc.addr, strings.ToUpper(tc.addr)} {
			got, err := checkAddress(addr)
			if err != nil || got != tc.addr {
				t.Errorf("checkAddress(%q) = %q, %v, want %q", addr, got, err, tc.addr)
			}
		}
		// The t-address rule did not change.
		taddr := "t1234567890123456789012345678901234"
		if got, err := checkAddress(taddr); err != nil || got != taddr {
			t.Errorf("checkAddress(%q) = %q, %v", taddr, got, err)
		}
	}
}

func TestCheckAddressRejectsInvalidPQAddresses(t *testing.T) {
	defer resetGlobals()
	common.SetPQSupport(pqaddress.HRPMainnet, true)
	data := strings.TrimPrefix(pqAddrMainnet, "tu1")
	cases := map[string]string{
		"wrong network testnet": pqAddrTestnet,
		"wrong network regtest": pqAddrRegtest,
		"mixed case":            "tu1" + strings.ToUpper(data[:1]) + data[1:],
		"old tpq string":        "tpq1qpyqsjygeyy5nzw2pf9g4jctfw9ucrzv3nxs6nvdec8yark0pa8clsffmksu",
		"bad checksum":          pqAddrMainnet[:len(pqAddrMainnet)-1] + "q",
		"one character short":   "tu1" + data[1:],
		"unknown HRP":           "tumain1" + data,
		"space after":           pqAddrMainnet + " ",
		"two addresses":         pqAddrMainnet + pqAddrMainnet,
	}
	for name, addr := range cases {
		if _, err := checkAddress(addr); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: checkAddress(%q) = %v, want InvalidArgument", name, addr, err)
		}
	}
	// The t-address rule did not change.
	for i, addr := range addressTests {
		if _, err := checkAddress(addr); err == nil {
			t.Errorf("addressTests[%d]: checkAddress(%q) accepted an invalid address", i, addr)
		}
	}
	// A wrong-network address, or a valid Unified Address that is not a PQ
	// address, is InvalidArgument even without PQ support.
	for _, supported := range []bool{true, false} {
		common.SetPQSupport(pqaddress.HRPMainnet, supported)
		for name, addr := range map[string]string{
			"wrong network": pqAddrTestnet,
			"Revision 0 UA": revision0UA,
		} {
			if _, err := checkAddress(addr); status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s, support %v: %v, want InvalidArgument", name, supported, err)
			}
		}
	}
}

// revision0UA is a valid Revision 0 Unified Address with an Orchard and a PQ
// receiver, from Common's PQ vectors. It is not a PQ address.
const revision0UA = "u16ashwgec6whvt45fhmwnwq8jazvjd8d3253wz0e4p8kd7f62fat5uam27c7f4quth6nqhwpdpyvckxayavv8yt9cffp7vv728py9efv254m0erlvu79rmx35dl9vx6fsdptf45afxvxlx834uwrjuwgg37nl0z"

// An address with metadata items becomes the canonical string.
func TestCheckAddressCanonicalizes(t *testing.T) {
	defer resetGlobals()
	common.SetPQSupport(pqaddress.HRPRegtest, true)
	for _, addr := range []string{pqAddrRegtestExpiry, strings.ToUpper(pqAddrRegtestExpiry)} {
		if got, err := checkAddress(addr); err != nil || got != pqAddrRegtest {
			t.Errorf("checkAddress(%q) = %q, %v, want %q", addr, got, err, pqAddrRegtest)
		}
	}
}

// A node that does not support PQ addresses never sees one: every address
// method answers Unimplemented.
func TestPQAddressUnimplementedWithoutSupport(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	common.SetPQSupport(pqaddress.HRPMainnet, false)
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("a PQ address reached the node:", method)
		return nil, nil
	}

	filter := &walletrpc.TransparentAddressBlockFilter{
		Address: pqAddrMainnet,
		Range:   &walletrpc.BlockRange{Start: &walletrpc.BlockID{Height: 1}, End: &walletrpc.BlockID{Height: 2}},
	}
	utxoArg := &walletrpc.GetAddressUtxosArg{Addresses: []string{pqAddrMainnet}}
	_, utxosErr := lwd.GetAddressUtxos(context.Background(), utxoArg)
	_, balanceErr := lwd.GetTaddressBalance(context.Background(),
		&walletrpc.AddressList{Addresses: []string{pqAddrMainnet}})
	for name, err := range map[string]error{
		"GetAddressUtxos":          utxosErr,
		"GetAddressUtxosStream":    lwd.GetAddressUtxosStream(utxoArg, &utxoStream{}),
		"GetTaddressBalance":       balanceErr,
		"GetTaddressBalanceStream": lwd.GetTaddressBalanceStream(&testtaddrbalance{addrs: []string{pqAddrMainnet}}),
		"GetTaddressTransactions":  lwd.GetTaddressTransactions(filter, &testgettx{}),
		"GetTaddressTxids":         lwd.GetTaddressTxids(filter, &testgettx{}),
	} {
		if status.Code(err) != codes.Unimplemented {
			t.Errorf("%s: %v, want Unimplemented", name, err)
		}
	}
}

type utxoStream struct {
	grpc.ServerStream
	sent []*walletrpc.GetAddressUtxosReply
}

func (s *utxoStream) Context() context.Context { return context.Background() }
func (s *utxoStream) Send(r *walletrpc.GetAddressUtxosReply) error {
	s.sent = append(s.sent, r)
	return nil
}

// The node returns a PQ coin with its PQ address, an empty script and its
// outpoint index n + j. lightwalletd decodes the address into the reply's pq
// field.
func TestGetAddressUtxosPQCoin(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	common.SetPQSupport(pqaddress.HRPRegtest, true)

	taddr := "t1" + strings.Repeat("a", 33)
	const txid = "0788e4dc9973cd9a54e0f4d51ec96f4b8e6a8e0f8a1e1e9e4b2c2a1d0e0f0a0b"
	var forwarded []string
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getaddressutxos" {
			testT.Fatal("unexpected method", method)
		}
		var req common.ZcashdRpcRequestGetaddressutxos
		if err := json.Unmarshal(params[0], &req); err != nil {
			testT.Fatal("could not unmarshal getaddressutxos request")
		}
		forwarded = req.Addresses
		// The node's JSON field names, as getaddressutxos returns them.
		return []byte(`[
			{"address": "` + taddr + `", "txid": "` + txid + `", "outputIndex": 0,
			 "script": "76a914000000000000000000000000000000000000000088ac",
			 "satoshis": 1000, "height": 7},
			{"address": "` + pqAddrRegtest + `", "txid": "` + txid + `", "outputIndex": 3,
			 "script": "", "satoshis": 5000, "height": 8}
		]`), nil
	}

	// The uppercase form and the form with an expiry item name the same key,
	// so it is sent once, as the canonical string.
	arg := &walletrpc.GetAddressUtxosArg{
		Addresses: []string{taddr, pqAddrRegtestExpiry, pqAddrRegtest, strings.ToUpper(pqAddrRegtest)},
	}
	reply, err := lwd.GetAddressUtxos(context.Background(), arg)
	if err != nil {
		t.Fatal("GetAddressUtxos failed:", err)
	}
	if want := []string{taddr, pqAddrRegtest}; !reflect.DeepEqual(forwarded, want) {
		t.Fatal("unexpected addresses sent to the node:", forwarded)
	}
	if len(reply.AddressUtxos) != 2 {
		t.Fatal("expected two utxos, got:", len(reply.AddressUtxos))
	}
	if legacy := reply.AddressUtxos[0]; len(legacy.Script) == 0 || legacy.Pq != nil {
		t.Fatalf("unexpected t-address utxo: %+v", legacy)
	}
	pq := reply.AddressUtxos[1]
	txidBigEndian, _ := hex.DecodeString(txid)
	txidBytes := hash32.ReverseSlice(txidBigEndian)
	if pq.Address != pqAddrRegtest || pq.Index != 3 || len(pq.Script) != 0 ||
		pq.ValueZat != 5000 || pq.Height != 8 || !reflect.DeepEqual(pq.Txid, txidBytes) {
		t.Fatalf("unexpected PQ utxo: %+v", pq)
	}
	if pq.Pq == nil || pq.Pq.Format != 0 || pq.Pq.Scheme != 1 ||
		!reflect.DeepEqual(pq.Pq.Commitment, vectorCommitment()) {
		t.Fatalf("unexpected PQ output data: %+v", pq.Pq)
	}

	// The stream sends the same replies.
	stream := &utxoStream{}
	if err := lwd.GetAddressUtxosStream(arg, stream); err != nil {
		t.Fatal("GetAddressUtxosStream failed:", err)
	}
	if len(stream.sent) != 2 || !reflect.DeepEqual(stream.sent[1].Pq, pq.Pq) || stream.sent[0].Pq != nil {
		t.Fatalf("unexpected streamed utxos: %+v", stream.sent)
	}
}

// The balance and transaction methods forward a PQ address to the node.
func TestBalanceAndTransactionsAcceptPQAddress(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	common.SetPQSupport(pqaddress.HRPMainnet, true)

	var forwarded []string
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getaddressbalance":
			var req common.ZcashdRpcRequestGetaddressbalance
			if err := json.Unmarshal(params[0], &req); err != nil {
				testT.Fatal("could not unmarshal getaddressbalance request")
			}
			forwarded = req.Addresses
			return json.Marshal(common.ZcashdRpcReplyGetaddressbalance{Balance: 5000})
		case "getaddresstxids":
			var req common.ZcashdRpcRequestGetaddresstxids
			if err := json.Unmarshal(params[0], &req); err != nil {
				testT.Fatal("could not unmarshal getaddresstxids request")
			}
			forwarded = req.Addresses
			return []byte("[]"), nil
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}

	// The uppercase form is the same address, so it is counted once.
	balance, err := lwd.GetTaddressBalance(context.Background(),
		&walletrpc.AddressList{Addresses: []string{pqAddrMainnet, strings.ToUpper(pqAddrMainnet)}})
	if err != nil {
		t.Fatal("GetTaddressBalance failed:", err)
	}
	if balance.ValueZat != 5000 || !reflect.DeepEqual(forwarded, []string{pqAddrMainnet}) {
		t.Fatal("unexpected balance or forwarded addresses:", balance.ValueZat, forwarded)
	}

	mock := &testtaddrbalance{addrs: []string{strings.ToUpper(pqAddrMainnet)}}
	if err := lwd.GetTaddressBalanceStream(mock); err != nil {
		t.Fatal("GetTaddressBalanceStream failed:", err)
	}
	if !reflect.DeepEqual(forwarded, []string{pqAddrMainnet}) {
		t.Fatal("unexpected forwarded addresses:", forwarded)
	}

	filter := &walletrpc.TransparentAddressBlockFilter{
		Address: strings.ToUpper(pqAddrMainnet),
		Range: &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: 100},
			End:   &walletrpc.BlockID{Height: 200},
		},
	}
	if err := lwd.GetTaddressTransactions(filter, &testgettx{}); err != nil {
		t.Fatal("GetTaddressTransactions failed:", err)
	}
	if !reflect.DeepEqual(forwarded, []string{pqAddrMainnet}) {
		t.Fatal("unexpected forwarded addresses:", forwarded)
	}
}

func TestGetLightdInfoReportsPQSupport(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getinfo":
			return json.Marshal(common.ZcashdRpcReplyGetinfo{})
		case "getblockchaininfo":
			return json.Marshal(common.ZcashdRpcReplyGetblockchaininfo{Chain: "main"})
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}
	for _, supported := range []bool{false, true} {
		common.SetPQSupport(pqaddress.HRPMainnet, supported)
		info, err := lwd.GetLightdInfo(context.Background(), &walletrpc.Empty{})
		if err != nil {
			t.Fatal("GetLightdInfo failed:", err)
		}
		if info.PqTransparentSupport != supported {
			t.Errorf("PqTransparentSupport = %v, want %v", info.PqTransparentSupport, supported)
		}
	}
}

// Every case of Common's shared vectors: a PQ address becomes its canonical
// string, or Unimplemented without node support; every other string is
// InvalidArgument either way.
func TestCheckAddressSharedVectors(t *testing.T) {
	defer resetGlobals()
	raw, err := os.ReadFile("../pqaddress/testdata/pq_ua_lookup_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Name, Network, Address, Canonical string
			LookupEligible                    bool `json:"lookup_eligible"`
		}
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	hrps := map[string]string{"main": pqaddress.HRPMainnet, "test": pqaddress.HRPTestnet, "regtest": pqaddress.HRPRegtest}
	for _, c := range file.Cases {
		for _, supported := range []bool{true, false} {
			common.SetPQSupport(hrps[c.Network], supported)
			got, err := checkAddress(c.Address)
			switch {
			case !c.LookupEligible:
				if status.Code(err) != codes.InvalidArgument {
					t.Errorf("%s/%s, support %v: %v, want InvalidArgument", c.Name, c.Network, supported, err)
				}
			case supported:
				if err != nil || got != c.Canonical {
					t.Errorf("%s/%s: %q, %v, want %q", c.Name, c.Network, got, err, c.Canonical)
				}
			default:
				if status.Code(err) != codes.Unimplemented {
					t.Errorf("%s/%s without support: %v, want Unimplemented", c.Name, c.Network, err)
				}
			}
		}
	}
}
