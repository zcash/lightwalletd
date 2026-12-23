// Copyright (c) 2019-2020 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package frontend

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/sirupsen/logrus"
	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	testT  *testing.T
	logger = logrus.New()
	step   int

	blocks    [][]byte // four test blocks
	rawTxData [][]byte
)

const (
	unitTestPath  = "unittestcache"
	unitTestChain = "unittestnet"
	testTxid      = "1234000000000000000000000000000000000000000000000000000000000000"
	testBlockid   = "0000000000000000000000000000000000000000000000000000000000380640"
)

// block 380640 used here is a real block from testnet
func testsetup() (walletrpc.CompactTxStreamerServer, *common.BlockCache) {
	os.RemoveAll(unitTestPath)
	cache := common.NewBlockCache(unitTestPath, unitTestChain, 380640, 0)
	lwd, err := NewLwdStreamer(cache, "main", false /* enablePing */, 0, 0 /* unlimited */)
	if err != nil {
		os.Stderr.WriteString(fmt.Sprint("NewLwdStreamer failed:", err))
		os.Exit(1)
	}
	return lwd, cache
}

// resetGlobals restores the package globals that tests replace -- the zcashd
// RPC stub and the step counter those stubs sequence through -- to the values
// they have at package initialization. Any test that installs a stub should
// "defer resetGlobals()" so it doesn't leak into later tests, even if the test
// exits early via t.Fatal. Restoring common.RawRequest to nil (rather than to
// a working implementation) means that a test that forgets to install a stub
// panics rather than silently running against a leftover one.
func resetGlobals() {
	common.RawRequest = nil
	step = 0
	// The GetMempoolTx cache is package state too; a test that refreshes it
	// would otherwise leave the next test looking at a stale mempool.
	mempoolMap = nil
	mempoolList = nil
	lastMempool = time.Time{}
	mempoolRefreshing = false
	mempoolPartial = nil
	common.SetPQSupport("", false)
	common.SetPQCompactSupport(true)
}

func TestMain(m *testing.M) {
	output, err := os.OpenFile("test-log", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		os.Stderr.WriteString(fmt.Sprint("Cannot open test-log:", err))
		os.Exit(1)
	}
	logger.SetOutput(output)
	common.Log = logger.WithFields(logrus.Fields{
		"app": "test",
	})

	// Several tests need test blocks; read all 4 into memory just once
	// (for efficiency).
	testBlocks, err := os.Open("../testdata/blocks")
	if err != nil {
		os.Stderr.WriteString(fmt.Sprint("Error:", err))
		os.Exit(1)
	}
	defer testBlocks.Close()
	scan := bufio.NewScanner(testBlocks)
	for scan.Scan() { // each line (block)
		blockJSON, _ := json.Marshal(scan.Text())
		blocks = append(blocks, blockJSON)
	}

	testData, err := os.Open("../testdata/zip243_raw_tx")
	if err != nil {
		os.Stderr.WriteString(fmt.Sprint("Error:", err))
		os.Exit(1)
	}
	defer testData.Close()

	// Parse the raw transactions file
	rawTxData = [][]byte{}
	scan = bufio.NewScanner(testData)
	for scan.Scan() {
		dataLine := scan.Text()
		// Skip the comments
		if strings.HasPrefix(dataLine, "#") {
			continue
		}

		txData, err := hex.DecodeString(dataLine)
		if err != nil {
			os.Stderr.WriteString(fmt.Sprint("Error:", err))
			os.Exit(1)
		}

		rawTxData = append(rawTxData, txData)
	}

	// Setup is done; run all tests.
	exitcode := m.Run()

	// cleanup
	os.Remove("test-log")
	os.RemoveAll(unitTestPath)

	os.Exit(exitcode)
}

func TestGetTransaction(t *testing.T) {
	// GetTransaction() will mostly be tested below via TestGetTaddressTransactions
	lwd, _ := testsetup()

	rawtx, err := lwd.GetTransaction(context.Background(),
		&walletrpc.TxFilter{})
	if err == nil {
		testT.Fatal("GetTransaction unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "GetTransaction: specify a txid") {
		testT.Fatal("GetTransaction unexpected error message")
	}
	if rawtx != nil {
		testT.Fatal("GetTransaction non-nil rawtx returned")
	}

	rawtx, err = lwd.GetTransaction(context.Background(),
		&walletrpc.TxFilter{Block: &walletrpc.BlockID{Hash: []byte{}}})
	if err == nil {
		testT.Fatal("GetTransaction unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "GetTransaction: specify a txid, not a blockhash+num") {
		testT.Fatal("GetTransaction unexpected error message")
	}
	if rawtx != nil {
		testT.Fatal("GetTransaction non-nil rawtx returned")
	}
}

func getLatestBlockStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	step++

	// Test retry logic (for the moment, it's very simple, just one retry).
	switch step {
	case 1:
		if method != "getblock" {
			testT.Fatal("unexpected method:", method)
		}
		var arg string
		err := json.Unmarshal(params[0], &arg)
		if err != nil {
			testT.Fatal("could not unmarshal height")
		}
		if arg != "380640" {
			testT.Fatal("unexpected getblock height", arg)
		}
		// verbose mode (getblock height 1), return transaction list
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid + "\"}"), nil
	case 2:
		if method != "getblock" {
			testT.Fatal("unexpected method:", method)
		}
		var arg string
		err := json.Unmarshal(params[0], &arg)
		if err != nil {
			testT.Fatal("could not unmarshal height")
		}
		if arg != testBlockid {
			testT.Fatal("unexpected getblock hash", arg)
		}
		return blocks[0], nil
	case 3:
		if method != "getblockchaininfo" {
			testT.Fatal("unexpected method:", method)
		}
		return []byte("{\"Blocks\": 380640, " +
			"\"BestBlockHash\": " +
			"\"000a5e44b3b238d0cc36de7c0cb1ae5ac6e16f8727173abd295a83ebfa073b91\"}"), nil

	case 4:
		return nil, errors.New("getblock test error, too many requests")
	}
	testT.Fatal("unexpected call to getLatestBlockStub")
	return nil, nil
}

func TestGetLatestBlock(t *testing.T) {
	testT = t
	common.RawRequest = getLatestBlockStub
	defer resetGlobals()
	lwd, cache := testsetup()

	// This argument is not used (it may be in the future)
	req := &walletrpc.ChainSpec{}

	// This does zcashd rpc "getblock", calls getLatestBlockStub() above
	block, err := common.GetBlock(context.Background(), cache, 380640)
	if err != nil {
		t.Fatal("getBlockFromRPC failed", err)
	}
	if err = cache.Add(380640, block); err != nil {
		t.Fatal("cache.Add failed:", err)
	}
	blockID, err := lwd.GetLatestBlock(context.Background(), req)
	if err != nil {
		t.Fatal("lwd.GetLatestBlock failed", err)
	}
	if blockID.Height != 380640 {
		t.Fatal("unexpected blockID.height")
	}
	if string(blockID.Hash) != string(block.Hash) {
		t.Fatal("unexpected blockID.hash")
	}
}

// A valid address starts with "t", followed by 34 alpha characters;
// these should all be detected as invalid.
var addressTests = []string{
	"",                                      // too short
	"a",                                     // too short
	"t123456789012345678901234567890123",    // one byte too short
	"t12345678901234567890123456789012345",  // one byte too long
	"t123456789012345678901234567890123*",   // invalid "*"
	"s1234567890123456789012345678901234",   // doesn't start with "t"
	" t1234567890123456789012345678901234",  // extra stuff before
	"t1234567890123456789012345678901234 ",  // extra stuff after
	"\nt1234567890123456789012345678901234", // newline before
	"t1234567890123456789012345678901234\n", // newline after
}

func zcashdrpcStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	step++
	switch method {
	case "getaddresstxids":
		var filter common.ZcashdRpcRequestGetaddresstxids
		err := json.Unmarshal(params[0], &filter)
		if err != nil {
			testT.Fatal("could not unmarshal block filter")
		}
		if len(filter.Addresses) != 1 {
			testT.Fatal("wrong number of addresses")
		}
		if filter.Addresses[0] != "t1234567890123456789012345678901234" {
			testT.Fatal("wrong address")
		}
		if filter.Start != 1234560 {
			testT.Fatal("wrong start")
		}
		if filter.End != 1234570 {
			testT.Fatal("wrong end")
		}
		return []byte("[\"6732cf8d67aac5b82a2a0f0217a7d4aa245b2adb0b97fd2d923dfc674415e221\"]"), nil
	case "getrawtransaction":
		switch step {
		case 2:
			tx := &common.ZcashdRpcReplyGetrawtransaction{
				Hex:    hex.EncodeToString(rawTxData[0]),
				Height: 1234567,
			}
			return json.Marshal(tx)
		case 4:
			// empty return value, should be okay
			return []byte(""), errors.New("-5: test getrawtransaction error")
		}
	}
	testT.Fatal("unexpected call to zcashdrpcStub")
	return nil, nil
}

// testtaddrbalance is a mock client-streaming server for
// GetTaddressBalanceStream. It feeds the handler a fixed list of addresses,
// then EOF, and records the balance returned via SendAndClose.
type testtaddrbalance struct {
	walletrpc.CompactTxStreamer_GetTaddressBalanceStreamServer
	addrs   []string
	idx     int
	balance *walletrpc.Balance
}

func (t *testtaddrbalance) Context() context.Context {
	return context.Background()
}

func (t *testtaddrbalance) Recv() (*walletrpc.Address, error) {
	if t.idx >= len(t.addrs) {
		return nil, io.EOF
	}
	a := &walletrpc.Address{Address: t.addrs[t.idx]}
	t.idx++
	return a, nil
}

func (t *testtaddrbalance) SendAndClose(b *walletrpc.Balance) error {
	t.balance = b
	return nil
}

// getaddressbalanceStub returns a fixed balance and asserts that the request
// only reaches zcashd with the expected (valid, bounded) address list.
func getaddressbalanceStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	if method != "getaddressbalance" {
		testT.Fatal("unexpected method", method)
	}
	var req common.ZcashdRpcRequestGetaddressbalance
	if err := json.Unmarshal(params[0], &req); err != nil {
		testT.Fatal("could not unmarshal getaddressbalance request")
	}
	return json.Marshal(common.ZcashdRpcReplyGetaddressbalance{Balance: 1234})
}

func TestGetTaddressBalanceStream(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	validAddr := "t1234567890123456789012345678901234"

	// An invalid address must be rejected immediately, before any zcashd
	// call, and before the whole (potentially unbounded) stream is buffered.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called for an invalid address")
		return nil, nil
	}
	{
		mock := &testtaddrbalance{addrs: []string{validAddr, "not-a-valid-address"}}
		err := lwd.GetTaddressBalanceStream(mock)
		if err == nil {
			t.Fatal("GetTaddressBalanceStream should have failed on bad address")
		}
		if status.Code(err) != codes.InvalidArgument {
			t.Fatal("expected InvalidArgument on bad address, got:", err)
		}
	}

	// Too many addresses must be rejected (GHSA-x4m7-3gpp-xc36), before the
	// server accumulates or forwards them.
	{
		addrs := make([]string, maxTaddrsPerRequest+1)
		for i := range addrs {
			addrs[i] = validAddr
		}
		mock := &testtaddrbalance{addrs: addrs}
		err := lwd.GetTaddressBalanceStream(mock)
		if err == nil {
			t.Fatal("GetTaddressBalanceStream should have failed on too many addresses")
		}
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatal("expected ResourceExhausted on too many addresses, got:", err)
		}
	}

	// A valid, bounded request succeeds and returns the balance from zcashd.
	common.RawRequest = getaddressbalanceStub
	{
		mock := &testtaddrbalance{addrs: []string{validAddr, validAddr}}
		err := lwd.GetTaddressBalanceStream(mock)
		if err != nil {
			t.Fatal("GetTaddressBalanceStream failed:", err)
		}
		if mock.balance == nil || mock.balance.ValueZat != 1234 {
			t.Fatal("unexpected balance:", mock.balance)
		}
	}
}

func TestGetTaddressBalanceTooManyAddresses(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// The unary method takes the whole list in one protobuf message, so its
	// only bound was gRPC's 4MB MaxRecvMsgSize -- about 113,000 addresses at
	// 37 wire bytes each, an order of magnitude above the cap the streaming
	// and utxo methods enforce (GHSA-x4m7-3gpp-xc36).
	//
	// Distinct addresses, so that the counts here are unaffected by any later
	// deduplication of the list.
	addrs := make([]string, maxTaddrsPerRequest+1)
	for i := range addrs {
		addrs[i] = fmt.Sprintf("t1%033d", i)
	}

	// Exactly at the limit: accepted, and the whole list reaches zcashd.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getaddressbalance" {
			testT.Fatal("unexpected method", method)
		}
		var req common.ZcashdRpcRequestGetaddressbalance
		if err := json.Unmarshal(params[0], &req); err != nil {
			testT.Fatal("could not unmarshal getaddressbalance request")
		}
		if len(req.Addresses) != maxTaddrsPerRequest {
			testT.Fatal("expected the whole list to reach zcashd, got:", len(req.Addresses))
		}
		return json.Marshal(common.ZcashdRpcReplyGetaddressbalance{Balance: 1234})
	}
	balance, err := lwd.GetTaddressBalance(context.Background(),
		&walletrpc.AddressList{Addresses: addrs[:maxTaddrsPerRequest]})
	if err != nil {
		t.Fatal("GetTaddressBalance failed at exactly the limit:", err)
	}
	if balance.ValueZat != 1234 {
		t.Fatal("unexpected balance:", balance.ValueZat)
	}

	// One over: rejected before zcashd is contacted.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called when the address list is over the limit")
		return nil, nil
	}
	_, err = lwd.GetTaddressBalance(context.Background(), &walletrpc.AddressList{Addresses: addrs})
	if err == nil {
		t.Fatal("GetTaddressBalance should have failed on too many addresses")
	}
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatal("expected ResourceExhausted on too many addresses, got:", err)
	}
}

func TestGetAddressUtxosTooManyAddresses(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// A request naming too many addresses must be rejected before zcashd is
	// contacted, so one request can't force unbounded backend work
	// (GHSA-x4m7-3gpp-xc36).
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called when the address list is over the limit")
		return nil, nil
	}
	addrs := make([]string, maxTaddrsPerRequest+1)
	for i := range addrs {
		addrs[i] = "t1234567890123456789012345678901234"
	}
	_, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{Addresses: addrs})
	if err == nil {
		t.Fatal("GetAddressUtxos should have failed on too many addresses")
	}
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatal("expected ResourceExhausted on too many addresses, got:", err)
	}
}

func TestGetTaddressBalanceDeduplicates(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	taddr := func(c string) string { return "t1" + strings.Repeat(c, 33) }
	addrA, addrB := taddr("a"), taddr("b")

	// zcashd sums getaddressbalance over the list entries, so a repeated
	// address inflates the balance it reports; zebrad collapses duplicates
	// before querying. Model zcashd here: 1000 zats per entry received.
	var forwarded []string
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getaddressbalance" {
			testT.Fatal("unexpected method", method)
		}
		var req common.ZcashdRpcRequestGetaddressbalance
		if err := json.Unmarshal(params[0], &req); err != nil {
			testT.Fatal("could not unmarshal getaddressbalance request")
		}
		forwarded = req.Addresses
		return json.Marshal(common.ZcashdRpcReplyGetaddressbalance{
			Balance: int64(1000 * len(req.Addresses)),
		})
	}

	balance, err := lwd.GetTaddressBalance(context.Background(),
		&walletrpc.AddressList{Addresses: []string{addrA, addrB, addrA, addrA}})
	if err != nil {
		t.Fatal("GetTaddressBalance failed:", err)
	}
	if !reflect.DeepEqual(forwarded, []string{addrA, addrB}) {
		t.Fatal("expected the distinct addresses in first-occurrence order, got:", forwarded)
	}
	// Two distinct addresses, so two entries' worth -- not four.
	if balance.ValueZat != 2000 {
		t.Fatal("expected balance 2000, got:", balance.ValueZat)
	}
}

func TestGetTaddressBalanceEmptyList(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// An empty address list is not an error; the balance of nothing is zero.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getaddressbalance" {
			testT.Fatal("unexpected method", method)
		}
		return json.Marshal(common.ZcashdRpcReplyGetaddressbalance{Balance: 0})
	}

	balance, err := lwd.GetTaddressBalance(context.Background(), &walletrpc.AddressList{})
	if err != nil {
		t.Fatal("GetTaddressBalance failed on an empty address list:", err)
	}
	if balance.ValueZat != 0 {
		t.Fatal("expected balance 0, got:", balance.ValueZat)
	}
}

func TestGetAddressUtxosEmptyList(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// An empty address list is not an error; it selects no utxos.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getaddressutxos" {
			testT.Fatal("unexpected method", method)
		}
		return json.Marshal([]common.ZcashdRpcReplyGetaddressutxos{})
	}

	reply, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{})
	if err != nil {
		t.Fatal("GetAddressUtxos failed on an empty address list:", err)
	}
	if len(reply.AddressUtxos) != 0 {
		t.Fatal("expected no utxos, got:", len(reply.AddressUtxos))
	}
}

func TestGetAddressUtxosDeduplicates(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// A distinct valid taddr per letter: "t1" followed by 33 more characters.
	taddr := func(c string) string { return "t1" + strings.Repeat(c, 33) }
	addrA, addrB, addrC := taddr("a"), taddr("b"), taddr("c")
	addrD, addrE, addrF := taddr("d"), taddr("e"), taddr("f")

	// zcashd looks up each entry of the address list independently, so a
	// repeated address multiplies its backend cost and its UTXOs in the reply.
	// Repeating an address costs the caller nothing, so lightwalletd must send
	// each distinct address once, in first-occurrence order. Six addresses so
	// that an implementation collecting them out of order (from a map, say)
	// reliably fails this rather than matching by chance.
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
		return json.Marshal([]common.ZcashdRpcReplyGetaddressutxos{{
			Address:     addrA,
			Txid:        "0788e4dc9973cd9a54e0f4d51ec96f4b8e6a8e0f8a1e1e9e4b2c2a1d0e0f0a0b",
			OutputIndex: 0,
			Script:      "76a914000000000000000000000000000000000000000088ac",
			Satoshis:    1000,
			Height:      1234,
		}})
	}

	// Duplicates interleaved with the distinct addresses, and one address
	// (addrA) repeated far more often than the rest.
	reply, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
		Addresses: []string{
			addrA, addrB, addrA, addrC, addrB, addrA,
			addrD, addrA, addrE, addrD, addrF, addrA,
		},
	})
	if err != nil {
		t.Fatal("GetAddressUtxos failed:", err)
	}
	want := []string{addrA, addrB, addrC, addrD, addrE, addrF}
	if !reflect.DeepEqual(forwarded, want) {
		t.Fatal("expected the distinct addresses in first-occurrence order, got:", forwarded)
	}
	if len(reply.AddressUtxos) != 1 {
		t.Fatal("expected one utxo, got:", len(reply.AddressUtxos))
	}

	// An invalid address is still rejected, even if a valid one precedes it,
	// and even though the dedupe check runs first.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called for an invalid address")
		return nil, nil
	}
	_, err = lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
		Addresses: []string{addrA, addrA, "not-a-valid-address"},
	})
	if err == nil {
		t.Fatal("GetAddressUtxos should have failed on bad address")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatal("expected InvalidArgument on bad address, got:", err)
	}
}

type testgettx struct {
	walletrpc.CompactTxStreamer_GetTaddressTransactionsServer
}

func TestGetAddressUtxosPushesDownLimits(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	taddr := "t1" + strings.Repeat("a", 33)
	utxo := func(height int) common.ZcashdRpcReplyGetaddressutxos {
		return common.ZcashdRpcReplyGetaddressutxos{
			Address:     taddr,
			Txid:        "0788e4dc9973cd9a54e0f4d51ec96f4b8e6a8e0f8a1e1e9e4b2c2a1d0e0f0a0b",
			OutputIndex: 0,
			Script:      "76a914000000000000000000000000000000000000000088ac",
			Satoshis:    1000,
			Height:      height,
		}
	}

	// Model a backend that doesn't implement the new arguments: it returns
	// every utxo, in chain order, whatever the request asked for.
	var sent json.RawMessage
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getaddressutxos" {
			testT.Fatal("unexpected method", method)
		}
		sent = params[0]
		return json.Marshal([]common.ZcashdRpcReplyGetaddressutxos{
			utxo(100), utxo(200), utxo(300), utxo(400),
		})
	}

	reply, err := lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
		Addresses:   []string{taddr},
		StartHeight: 200,
		MaxEntries:  2,
	})
	if err != nil {
		t.Fatal("GetAddressUtxos failed:", err)
	}
	var req common.ZcashdRpcRequestGetaddressutxos
	if err := json.Unmarshal(sent, &req); err != nil {
		t.Fatal("could not unmarshal getaddressutxos request")
	}
	if req.StartHeight != 200 || req.MaxEntries != 2 {
		t.Fatal("expected the limits to reach the backend, got:", string(sent))
	}
	// The backend ignored them, so the client-side filter must still hold.
	heights := make([]uint64, 0)
	for _, u := range reply.AddressUtxos {
		heights = append(heights, u.Height)
	}
	if !reflect.DeepEqual(heights, []uint64{200, 300}) {
		t.Fatal("expected utxos at heights 200 and 300, got:", heights)
	}

	// A request that sets neither limit is byte-for-byte what it was before
	// the arguments existed, so an unpatched backend sees no change.
	_, err = lwd.GetAddressUtxos(context.Background(), &walletrpc.GetAddressUtxosArg{
		Addresses: []string{taddr},
	})
	if err != nil {
		t.Fatal("GetAddressUtxos failed:", err)
	}
	if want := `{"addresses":["` + taddr + `"]}`; string(sent) != want {
		t.Fatal("expected unset limits to be omitted, got:", string(sent))
	}
}

func (tg *testgettx) Context() context.Context {
	return context.Background()
}

func (tg *testgettx) Send(tx *walletrpc.RawTransaction) error {
	if !bytes.Equal(tx.Data, rawTxData[0]) {
		testT.Fatal("mismatch transaction data")
	}
	if tx.Height != 1234567 {
		testT.Fatal("unexpected transaction height", tx.Height)
	}
	return nil
}

func TestGetTaddressTransactions(t *testing.T) {
	testT = t
	common.RawRequest = zcashdrpcStub
	defer resetGlobals()
	lwd, _ := testsetup()

	addressBlockFilter := &walletrpc.TransparentAddressBlockFilter{
		Range: &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: 1234560},
			End:   &walletrpc.BlockID{Height: 1234570},
		},
	}

	// Ensure that a bad address is detected
	for i, addressTest := range addressTests {
		addressBlockFilter.Address = addressTest
		err := lwd.GetTaddressTransactions(addressBlockFilter, &testgettx{})
		if err == nil {
			t.Fatal("GetTaddressTransactions should have failed on bad address, case", i)
		}
		if !strings.Contains(err.Error(), "is not a t-address or a PQ address") {
			t.Fatal("GetTaddressTransactions incorrect error on bad address, case", i)
		}
	}

	// valid address
	addressBlockFilter.Address = "t1234567890123456789012345678901234"
	err := lwd.GetTaddressTransactions(addressBlockFilter, &testgettx{})
	if err != nil {
		t.Fatal("GetTaddressTransactions failed", err)
	}

	// this time GetTransaction() will return an error
	err = lwd.GetTaddressTransactions(addressBlockFilter, &testgettx{})
	if err == nil {
		t.Fatal("GetTaddressTransactions succeeded")
	}
}

func TestGetTaddressTransactionsNilArgs(t *testing.T) {
	lwd, _ := testsetup()

	{
		noRange := &walletrpc.TransparentAddressBlockFilter{
			Range: nil,
		}
		err := lwd.GetTaddressTransactions(noRange, &testgettx{})
		if err == nil {
			t.Fatal("GetBlockRange nil range argument should fail")
		}
	}
	{
		noStart := &walletrpc.TransparentAddressBlockFilter{
			Range: &walletrpc.BlockRange{
				Start: nil,
				End:   &walletrpc.BlockID{Height: 20},
			},
		}
		err := lwd.GetTaddressTransactions(noStart, &testgettx{})
		if err == nil {
			t.Fatal("GetBlockRange nil range argument should fail")
		}
	}
	{
		noEnd := &walletrpc.TransparentAddressBlockFilter{
			Range: &walletrpc.BlockRange{
				Start: &walletrpc.BlockID{Height: 30},
				End:   nil,
			},
		}
		err := lwd.GetTaddressTransactions(noEnd, &testgettx{})
		if err == nil {
			t.Fatal("GetBlockRange nil range argument should fail")
		}
	}
}

// A request that omits the range End must not become an open-ended index scan;
// the handler defaults End to the current chain tip (GHSA-x4m7-3gpp-xc36 F2).
func TestGetTaddressTransactionsDefaultsEndToTip(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	const tip = 987654
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getblockchaininfo":
			return json.Marshal(common.ZcashdRpcReplyGetblockchaininfo{Blocks: tip})
		case "getaddresstxids":
			var filter common.ZcashdRpcRequestGetaddresstxids
			if err := json.Unmarshal(params[0], &filter); err != nil {
				testT.Fatal("could not unmarshal getaddresstxids request")
			}
			if filter.Start != 100 {
				testT.Fatal("unexpected start", filter.Start)
			}
			if filter.End != tip {
				testT.Fatal("End should default to the chain tip, got", filter.End)
			}
			return []byte("[]"), nil // no txids -> no fan-out
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}

	filter := &walletrpc.TransparentAddressBlockFilter{
		Address: "t1234567890123456789012345678901234",
		Range:   &walletrpc.BlockRange{Start: &walletrpc.BlockID{Height: 100}}, // End omitted
	}
	if err := lwd.GetTaddressTransactions(filter, &testgettx{}); err != nil {
		t.Fatal("GetTaddressTransactions failed:", err)
	}
}

// A range wider than maxTaddrTxBlockSpan must be rejected before zcashd is
// contacted (GHSA-x4m7-3gpp-xc36 F2).
func TestGetTaddressTransactionsRangeTooWide(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called when the range is too wide")
		return nil, nil
	}
	filter := &walletrpc.TransparentAddressBlockFilter{
		Address: "t1234567890123456789012345678901234",
		Range: &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: 0},
			End:   &walletrpc.BlockID{Height: maxTaddrTxBlockSpan + 1},
		},
	}
	err := lwd.GetTaddressTransactions(filter, &testgettx{})
	if err == nil {
		t.Fatal("GetTaddressTransactions should have failed on too-wide range")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatal("expected InvalidArgument on too-wide range, got:", err)
	}
}

func getblockStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	if method != "getblock" {
		testT.Fatal("unexpected method:", method)
	}
	step++
	var arg string
	err := json.Unmarshal(params[0], &arg)
	if err != nil {
		testT.Fatal("could not unmarshal height")
	}

	// Test retry logic (for the moment, it's very simple, just one retry).
	switch step {
	case 1:
		if arg != "380640" {
			testT.Fatal("unexpected getblock height", arg)
		}
		// verbose mode (getblock height 1), return transaction list
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid + "\"}"), nil
	case 2:
		if arg != testBlockid {
			testT.Fatal("unexpected getblock height", arg)
		}
		return blocks[0], nil
	case 3:
		return nil, errors.New("getblock test error, too many requests")
	}
	testT.Fatal("unexpected call to getblockStub")
	return nil, nil
}

func TestGetBlock(t *testing.T) {
	testT = t
	common.RawRequest = getblockStub
	defer resetGlobals()
	lwd, _ := testsetup()

	_, err := lwd.GetBlock(context.Background(), &walletrpc.BlockID{})
	if err == nil {
		t.Fatal("GetBlock should have failed")
	}
	_, err = lwd.GetBlock(context.Background(), &walletrpc.BlockID{Height: 0})
	if err == nil {
		t.Fatal("GetBlock should have failed")
	}
	_, err = lwd.GetBlock(context.Background(), &walletrpc.BlockID{Hash: []byte{0}})
	if err == nil {
		t.Fatal("GetBlock should have failed")
	}
	if !strings.Contains(err.Error(), "GetBlock: Block hash specifier is not yet implemented") {
		t.Fatal("GetBlock hash unimplemented error message failed")
	}

	// getblockStub() case 1: return error
	block, err := lwd.GetBlock(context.Background(), &walletrpc.BlockID{Height: 380640})
	if err != nil {
		t.Fatal("GetBlock failed:", err)
	}
	if block.Height != 380640 {
		t.Fatal("GetBlock returned unexpected block:", err)
	}
	// getblockStub() case 2: return error
	block, err = lwd.GetBlock(context.Background(), &walletrpc.BlockID{Height: 380640})
	if err == nil {
		t.Fatal("GetBlock should have failed")
	}
	if block != nil {
		t.Fatal("GetBlock returned unexpected non-nil block")
	}
}

type testgetbrange struct {
	walletrpc.CompactTxStreamer_GetBlockRangeServer
}

func (tg *testgetbrange) Context() context.Context {
	return context.Background()
}

func (tg *testgetbrange) Send(cb *walletrpc.CompactBlock) error {
	return nil
}

func TestGetBlockRange(t *testing.T) {
	testT = t
	common.RawRequest = getblockStub
	defer resetGlobals()
	lwd, _ := testsetup()

	blockrange := &walletrpc.BlockRange{
		Start: &walletrpc.BlockID{Height: 380640},
		End:   &walletrpc.BlockID{Height: 380640},
	}
	// getblockStub() case 1 (success)
	err := lwd.GetBlockRange(blockrange, &testgetbrange{})
	if err != nil {
		t.Fatal("GetBlockRange failed", err)
	}
	// getblockStub() case 2 (failure)
	err = lwd.GetBlockRange(blockrange, &testgetbrange{})
	if err == nil {
		t.Fatal("GetBlockRange should have failed")
	}
}

func TestGetBlockRangeNilArgs(t *testing.T) {
	lwd, _ := testsetup()

	{
		noEnd := &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: 380640},
			End:   nil,
		}
		err := lwd.GetBlockRange(noEnd, &testgetbrange{})
		if err == nil {
			t.Fatal("GetBlockRange nil argument should fail")
		}
	}
	{
		noStart := &walletrpc.BlockRange{
			Start: nil,
			End:   &walletrpc.BlockID{Height: 380640},
		}
		err := lwd.GetBlockRange(noStart, &testgetbrange{})
		if err == nil {
			t.Fatal("GetBlockRange nil argument should fail")
		}
	}
}

func sendrawtransactionStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	step++
	if method != "sendrawtransaction" {
		testT.Fatal("unexpected method")
	}
	if string(params[0]) != "\"07\"" {
		testT.Fatal("unexpected tx data")
	}
	switch step {
	case 1:
		return []byte("sendtxresult"), nil
	case 2:
		return nil, errors.New("-17: some error")
	}
	testT.Fatal("unexpected call to sendrawtransactionStub")
	return nil, nil
}

func TestSendTransaction(t *testing.T) {
	testT = t
	lwd, _ := testsetup()
	common.RawRequest = sendrawtransactionStub
	defer resetGlobals()
	rawtx := walletrpc.RawTransaction{Data: []byte{7}}
	sendresult, err := lwd.SendTransaction(context.Background(), &rawtx)
	if err != nil {
		t.Fatal("SendTransaction failed", err)
	}
	if sendresult.ErrorCode != 0 {
		t.Fatal("SendTransaction unexpected ErrorCode return")
	}
	if sendresult.ErrorMessage != "sendtxresult" {
		t.Fatal("SendTransaction unexpected ErrorMessage return")
	}

	// sendrawtransactionStub case 2 (error)
	// but note that the error is send within the response
	sendresult, err = lwd.SendTransaction(context.Background(), &rawtx)
	if err != nil {
		t.Fatal("SendTransaction failed:", err)
	}
	if sendresult.ErrorCode != -17 {
		t.Fatal("SendTransaction unexpected ErrorCode return")
	}
	if sendresult.ErrorMessage != "some error" {
		t.Fatal("SendTransaction unexpected ErrorMessage return")
	}
}

func TestMempoolFilter(t *testing.T) {
	txidlist := []string{
		"2e819d0bab5c819dc7d5f92d1bfb4127ce321daf847f6602",
		"29e594c312eee49bc2c9ad37367ba58f857c4a7387ec9715",
		"d4d090e60bf9141c6573f0598b84cc1f9817543e55a4d84d",
		"d4714779c6dd32a72077bd79d4a70cb2153b552d7addec15",
		"9839c1d4deca000656caff57c1f720f4fbd114b52239edde",
		"ce5a28854a509ab309faa433542e73414fef6e903a3d52f5",
	}
	exclude := []string{
		"98aa", // common prefix (98) but no match
		"19",   // no match
		"29",   // one match (should not appear)
		"d4",   // 2 matches (both should appear in result)
		"ce5a28854a509ab309faa433542e73414fef6e903a3d52f5",   // exact match
		"ce5a28854a509ab309faa433542e73414fef6e903a3d52f500", // extra stuff ignored
	}
	expected := []string{
		"2e819d0bab5c819dc7d5f92d1bfb4127ce321daf847f6602",
		"9839c1d4deca000656caff57c1f720f4fbd114b52239edde",
		"d4714779c6dd32a72077bd79d4a70cb2153b552d7addec15",
		"d4d090e60bf9141c6573f0598b84cc1f9817543e55a4d84d",
	}
	actual := MempoolFilter(txidlist, exclude)
	if len(actual) != len(expected) {
		t.Fatal("mempool: wrong number of filter results")
	}
	for i := 0; i < len(actual); i++ {
		if actual[i] != expected[i] {
			t.Fatalf("mempool: expected: %s actual: %s",
				expected[i], actual[i])
		}
	}
	// If the exclude list is empty, return the entire mempool.
	actual = MempoolFilter(txidlist, []string{})
	expected = []string{
		"29e594c312eee49bc2c9ad37367ba58f857c4a7387ec9715",
		"2e819d0bab5c819dc7d5f92d1bfb4127ce321daf847f6602",
		"9839c1d4deca000656caff57c1f720f4fbd114b52239edde",
		"ce5a28854a509ab309faa433542e73414fef6e903a3d52f5",
		"d4714779c6dd32a72077bd79d4a70cb2153b552d7addec15",
		"d4d090e60bf9141c6573f0598b84cc1f9817543e55a4d84d",
	}
	if len(actual) != len(expected) {
		t.Fatal("mempool: wrong number of filter results")
	}
	for i := 0; i < len(actual); i++ {
		if actual[i] != expected[i] {
			t.Fatalf("mempool: expected: %s actual: %s",
				expected[i], actual[i])
		}
	}

}

func TestPruneCompactBlockToNullifiers(t *testing.T) {
	cb := &walletrpc.CompactBlock{
		Vtx: []*walletrpc.CompactTx{
			{
				Actions: []*walletrpc.CompactOrchardAction{
					{Nullifier: []byte{1}, Cmx: []byte{2}},
				},
				IronwoodActions: []*walletrpc.CompactOrchardAction{
					{Nullifier: []byte{3}, Cmx: []byte{4}},
				},
				Outputs: []*walletrpc.CompactSaplingOutput{{Cmu: []byte{5}}},
				Vin:     []*walletrpc.CompactTxIn{{PrevoutTxid: []byte{6}}},
				Vout:    []*walletrpc.TxOut{{Value: 7}},
				PqVin:   []*walletrpc.CompactTxIn{{PrevoutTxid: []byte{8}}},
				PqVout:  []*walletrpc.CompactPqTxOut{{Value: 9}},
			},
		},
		ChainMetadata: &walletrpc.ChainMetadata{
			SaplingCommitmentTreeSize:  10,
			OrchardCommitmentTreeSize:  20,
			IronwoodCommitmentTreeSize: 30,
		},
	}
	pruneCompactBlockToNullifiers(cb)
	tx := cb.Vtx[0]
	if len(tx.Actions) != 1 || len(tx.Actions[0].Cmx) != 0 || !bytes.Equal(tx.Actions[0].Nullifier, []byte{1}) {
		t.Fatalf("orchard action not pruned to nullifier only: %+v", tx.Actions[0])
	}
	if len(tx.IronwoodActions) != 1 || len(tx.IronwoodActions[0].Cmx) != 0 || !bytes.Equal(tx.IronwoodActions[0].Nullifier, []byte{3}) {
		t.Fatalf("ironwood action not pruned to nullifier only: %+v", tx.IronwoodActions[0])
	}
	if len(tx.Outputs) != 0 || len(tx.Vin) != 0 || len(tx.Vout) != 0 || len(tx.PqVin) != 0 || len(tx.PqVout) != 0 {
		t.Fatalf("non-nullifier components not nil: outputs=%d vin=%d vout=%d pqVin=%d pqVout=%d",
			len(tx.Outputs), len(tx.Vin), len(tx.Vout), len(tx.PqVin), len(tx.PqVout))
	}
	if cb.ChainMetadata.SaplingCommitmentTreeSize != 0 ||
		cb.ChainMetadata.OrchardCommitmentTreeSize != 0 ||
		cb.ChainMetadata.IronwoodCommitmentTreeSize != 0 {
		t.Fatalf("chain metadata tree sizes not zeroed: %+v", cb.ChainMetadata)
	}
}

// An explicit End of height 0 must not be treated as "no bound": `End` carries
// `json:",omitempty"`, so a zero value is dropped from the getaddresstxids
// request and zcashd falls back to an open-ended scan — the exact behaviour
// GHSA-x4m7-3gpp-xc36 F2 is meant to prevent.
func TestGetTaddressTransactionsZeroEndIsBounded(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	const tip = 987654
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getblockchaininfo":
			return json.Marshal(common.ZcashdRpcReplyGetblockchaininfo{Blocks: tip})
		case "getaddresstxids":
			var filter common.ZcashdRpcRequestGetaddresstxids
			if err := json.Unmarshal(params[0], &filter); err != nil {
				testT.Fatal("could not unmarshal getaddresstxids request")
			}
			if filter.End == 0 {
				testT.Fatal("End=0 reached the backend as an unbounded scan")
			}
			return []byte("[]"), nil
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}

	filter := &walletrpc.TransparentAddressBlockFilter{
		Address: "t1234567890123456789012345678901234",
		Range: &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: 100},
			End:   &walletrpc.BlockID{Height: 0}, // non-nil, zero
		},
	}
	if err := lwd.GetTaddressTransactions(filter, &testgettx{}); err != nil {
		t.Fatal("GetTaddressTransactions failed:", err)
	}
}

// An invalid-length block hash must be rejected before it is hex-expanded and
// forwarded, so a client can't force large allocations here or parsing work in
// zcashd with input that can only ever be rejected (GHSA-q2c2-hpp9-58hm).
func TestGetTreeStateInvalidHashLength(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called for an invalid-length block hash")
		return nil, nil
	}
	for _, n := range []int{1, 31, 33, 64, 4 << 20} {
		_, err := lwd.GetTreeState(context.Background(),
			&walletrpc.BlockID{Hash: make([]byte, n)})
		if err == nil {
			t.Fatal("GetTreeState should have failed on hash length", n)
		}
		if status.Code(err) != codes.InvalidArgument {
			t.Fatal("expected InvalidArgument for hash length", n, "got:", err)
		}
	}

	// A correctly-sized hash must still reach zcashd -- the guard must not
	// reject valid input.
	forwarded := false
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		forwarded = true
		if method != "z_gettreestate" {
			testT.Fatal("unexpected method", method)
		}
		return nil, errors.New("-8: block not found")
	}
	_, err := lwd.GetTreeState(context.Background(),
		&walletrpc.BlockID{Hash: make([]byte, blockHashLen)})
	if err == nil {
		t.Fatal("expected the stubbed backend error")
	}
	if !forwarded {
		t.Fatal("a 32-byte hash should have been forwarded to zcashd")
	}
}

// An oversized raw transaction must be rejected before it is hex-expanded and
// forwarded (GHSA-6ppp-r2gc-9q6v). A transaction at exactly the limit is still
// accepted, so the bound is not off by one.
func TestSendTransactionOversized(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// Over the limit: rejected locally, zcashd never contacted.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called for an oversized transaction")
		return nil, nil
	}
	_, err := lwd.SendTransaction(context.Background(),
		&walletrpc.RawTransaction{Data: make([]byte, maxRawTxSize+1)})
	if err == nil {
		t.Fatal("SendTransaction should have failed on an oversized transaction")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatal("expected InvalidArgument on oversized transaction, got:", err)
	}

	// Exactly at the limit: forwarded to zcashd.
	forwarded := false
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		forwarded = true
		return json.Marshal("sometxid")
	}
	if _, err := lwd.SendTransaction(context.Background(),
		&walletrpc.RawTransaction{Data: make([]byte, maxRawTxSize)}); err != nil {
		t.Fatal("SendTransaction at the size limit failed:", err)
	}
	if !forwarded {
		t.Fatal("a transaction at the size limit should have been forwarded")
	}
}

type testmempooltx struct {
	walletrpc.CompactTxStreamer_GetMempoolTxServer
	sent int
	txs  []*walletrpc.CompactTx
}

func (t *testmempooltx) Context() context.Context { return context.Background() }

func (t *testmempooltx) Send(tx *walletrpc.CompactTx) error {
	t.sent++
	t.txs = append(t.txs, tx)
	return nil
}

// A mempool transaction is never a coinbase transaction, so its compact form
// must retain its transparent inputs even though its compact index is 0.
func TestGetMempoolTxKeepsTransparentInputs(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// rawTxData[1] is ZIP 243 test vector 2: two transparent inputs plus
	// Sapling spends and outputs.
	txid := "6732cf8d67aac5b82a2a0f0217a7d4aa245b2adb0b97fd2d923dfc674415e221"
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getrawmempool":
			return json.Marshal([]string{txid})
		case "getrawtransaction":
			return json.Marshal(hex.EncodeToString(rawTxData[1]))
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}
	resp := &testmempooltx{}
	req := &walletrpc.GetMempoolTxRequest{
		PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_TRANSPARENT, walletrpc.PoolType_SAPLING},
	}
	if err := lwd.GetMempoolTx(req, resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.txs) != 1 {
		t.Fatalf("expected 1 mempool transaction, got %d", len(resp.txs))
	}
	ctx := resp.txs[0]
	if len(ctx.Vin) != 2 {
		t.Fatalf("expected 2 transparent inputs, got %d", len(ctx.Vin))
	}
	wantVin := []struct {
		txidHex string
		index   uint32
	}{
		{"56e551406a7ee8355656a21e43e38ce129fdadb759eddfa08f00fc8e567cef93", 19757510},
		{"1a33590d3e8cf49b2627218f0c292fa66ada945fa55bb23548e33a83a562957a", 2477345073},
	}
	for i, w := range wantVin {
		if hex.EncodeToString(ctx.Vin[i].PrevoutTxid) != w.txidHex || ctx.Vin[i].PrevoutIndex != w.index {
			t.Fatalf("vin[%d]: have %x:%d, want %s:%d",
				i, ctx.Vin[i].PrevoutTxid, ctx.Vin[i].PrevoutIndex, w.txidHex, w.index)
		}
	}
	if len(ctx.Spends)+len(ctx.Outputs) == 0 {
		t.Fatal("expected Sapling spends or outputs")
	}
}

// GetMempoolTx parses a ZIP 248 v7 transaction and retains its transparent
// inputs and outputs.
func TestGetMempoolTxV7Transaction(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	prevHash := bytes.Repeat([]byte{0x42}, 32)
	pqPrevHash := bytes.Repeat([]byte{0x99}, 32)
	var transparent []byte
	transparent = append(transparent, 0x01)                         // tx_in_count = 1
	transparent = append(transparent, prevHash...)                  // prevout_hash
	transparent = append(transparent, 0x03, 0x00, 0x00, 0x00)       // prevout_index = 3
	transparent = append(transparent, 0xff, 0xff, 0xff, 0xff)       // nSequence
	transparent = append(transparent, 0x01)                         // tx_out_count = 1
	transparent = append(transparent, 0xe8, 0x03, 0, 0, 0, 0, 0, 0) // value = 1000
	transparent = append(transparent, 0x01, 0x51)                   // scriptPubKey = OP_TRUE
	transparent = append(transparent, 0x01)                         // pq_in_count = 1
	transparent = append(transparent, pqPrevHash...)                // pq prevout_hash
	transparent = append(transparent, 0x05, 0x00, 0x00, 0x00)       // pq prevout_index = 5
	transparent = append(transparent, 0xff, 0xff, 0xff, 0xff)       // pq nSequence
	transparent = append(transparent, 0x01)                         // pq_out_count = 1
	transparent = append(transparent, 0x90, 0x01, 0, 0, 0, 0, 0, 0) // pq value = 400
	transparent = append(transparent, 0x00, 0x01)                   // format = 0, scheme = 1
	transparent = append(transparent, bytes.Repeat([]byte{0x11}, 32)...)
	transparent = append(transparent, 0x00, 0x00, 0x00, 0x00) // lock_time = 0

	var raw []byte
	raw = append(raw, 0x07, 0x00, 0x00, 0x80) // fOverwintered | version 7
	raw = append(raw, 0x20, 0xa3, 0x87, 0x87) // ZIP248_VERSION_GROUP_ID (0x8787A320)
	raw = append(raw, 0xfe, 0xff, 0xff, 0xff) // test consensus branch ID
	raw = append(raw, 0x64, 0x00, 0x00, 0x00) // nExpiryHeight = 100
	raw = append(raw, 0x00)                   // nValuePoolDeltas = 0
	raw = append(raw, 0x01)                   // nEffectBundles = 1
	raw = append(raw, 0x00, 0x00, byte(len(transparent)))
	raw = append(raw, transparent...)
	raw = append(raw, 0x01, 0x00, 0x00, 0x02, 0x01, 0x00) // mAuthBundles

	txid := strings.Repeat("aa", 32)
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getrawmempool":
			return json.Marshal([]string{txid})
		case "getrawtransaction":
			return json.Marshal(hex.EncodeToString(raw))
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}
	resp := &testmempooltx{}
	req := &walletrpc.GetMempoolTxRequest{PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_TRANSPARENT}}
	if err := lwd.GetMempoolTx(req, resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.txs) != 1 {
		t.Fatalf("expected 1 mempool transaction, got %d", len(resp.txs))
	}
	ctx := resp.txs[0]
	if len(ctx.Vin) != 1 || !bytes.Equal(ctx.Vin[0].PrevoutTxid, prevHash) || ctx.Vin[0].PrevoutIndex != 3 {
		t.Fatalf("unexpected v7 mempool vin: %+v", ctx.Vin)
	}
	if len(ctx.Vout) != 1 || ctx.Vout[0].Value != 1000 {
		t.Fatalf("unexpected v7 mempool vout: %+v", ctx.Vout)
	}
}

// Until lightwallet-protocol adds compact PQ fields, a PQ-only v7 transaction
// has no legacy or shielded compact fields, so FilterTxPool omits it from
// GetMempoolTx replies even when PoolType_TRANSPARENT is requested.
func TestGetMempoolTxV7PQOnlyDroppedByPoolFilter(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	var transparent []byte
	transparent = append(transparent, 0x00, 0x00)                   // tx_in_count = 0, tx_out_count = 0
	transparent = append(transparent, 0x00)                         // pq_in_count = 0
	transparent = append(transparent, 0x01)                         // pq_out_count = 1
	transparent = append(transparent, 0x90, 0x01, 0, 0, 0, 0, 0, 0) // pq value = 400
	transparent = append(transparent, 0x00, 0x01)                   // format = 0, scheme = 1
	transparent = append(transparent, bytes.Repeat([]byte{0x22}, 32)...)

	var raw []byte
	raw = append(raw, 0x07, 0x00, 0x00, 0x80) // fOverwintered | version 7
	raw = append(raw, 0x20, 0xa3, 0x87, 0x87) // ZIP248_VERSION_GROUP_ID
	raw = append(raw, 0xfe, 0xff, 0xff, 0xff) // test consensus branch ID
	raw = append(raw, 0x64, 0x00, 0x00, 0x00) // nExpiryHeight = 100
	raw = append(raw, 0x00)                   // nValuePoolDeltas = 0
	raw = append(raw, 0x01)                   // nEffectBundles = 1
	raw = append(raw, 0x00, 0x00, byte(len(transparent)))
	raw = append(raw, transparent...)
	raw = append(raw, 0x00) // nAuthBundles = 0

	txid := strings.Repeat("bb", 32)
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getrawmempool":
			return json.Marshal([]string{txid})
		case "getrawtransaction":
			return json.Marshal(hex.EncodeToString(raw))
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}
	resp := &testmempooltx{}
	req := &walletrpc.GetMempoolTxRequest{PoolTypes: []walletrpc.PoolType{walletrpc.PoolType_TRANSPARENT}}
	if err := lwd.GetMempoolTx(req, resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.txs) != 0 {
		t.Fatalf("expected PQ-only tx to be filtered out, got %d txs", len(resp.txs))
	}
}

// An oversized exclude list must be rejected before the server allocates,
// hex-encodes and sorts it -- work that used to happen while holding the
// method mutex, stalling other callers (GHSA-4hp3-3494-3f2m). A list at the
// cap is still accepted, so the bound is not off by one.
func TestGetMempoolTxExcludeListCap(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	suffixes := make([][]byte, maxExcludeTxidSuffixes+1)
	for i := range suffixes {
		suffixes[i] = []byte{1, 2, 3, 4}
	}

	// Over the cap: rejected locally, zcashd never contacted.
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("zcashd must not be called for an oversized exclude list")
		return nil, nil
	}
	err := lwd.GetMempoolTx(
		&walletrpc.GetMempoolTxRequest{ExcludeTxidSuffixes: suffixes}, &testmempooltx{})
	if err == nil {
		t.Fatal("GetMempoolTx should have failed on an oversized exclude list")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatal("expected InvalidArgument on oversized exclude list, got:", err)
	}

	// Exactly at the cap: accepted, and the mempool refresh happens.
	refreshed := false
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getrawmempool" {
			testT.Fatal("unexpected method", method)
		}
		refreshed = true
		return []byte("[]"), nil
	}
	if err := lwd.GetMempoolTx(
		&walletrpc.GetMempoolTxRequest{ExcludeTxidSuffixes: suffixes[:maxExcludeTxidSuffixes]},
		&testmempooltx{}); err != nil {
		t.Fatal("GetMempoolTx at the exclude-list cap failed:", err)
	}
	if !refreshed {
		t.Fatal("a request at the cap should have reached the backend")
	}
}

// testmempoolslow is a GetMempoolTx stream whose Send blocks until released,
// standing in for a client that has stopped reading its stream.
type testmempoolslow struct {
	walletrpc.CompactTxStreamer_GetMempoolTxServer
	sending chan struct{}
	release chan struct{}
	once    bool
}

func (t *testmempoolslow) Context() context.Context { return context.Background() }

func (t *testmempoolslow) Send(tx *walletrpc.CompactTx) error {
	if !t.once {
		t.once = true
		close(t.sending)
		<-t.release
	}
	return nil
}

// A client that stops reading its stream must not stall other GetMempoolTx
// callers. resp.Send blocks on the client's flow control, so holding s.mutex
// across it serialized every caller behind the slowest one
// (GHSA-9p9r-mggr-8q9g). The same applies to the refresh RPCs
// (GHSA-f9pw-q493-7qvh) -- neither may run inside the critical section.
func TestGetMempoolTxSlowClientDoesNotBlockOthers(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// Seed a fresh cache holding one Orchard tx, so neither caller triggers a
	// refresh and both reach the send loop.
	txid := strings.Repeat("ab", 32)
	tx := &walletrpc.CompactTx{
		Actions: []*walletrpc.CompactOrchardAction{{Nullifier: make([]byte, 32)}},
	}
	m := map[string]*walletrpc.CompactTx{txid: tx}
	mempoolList = []string{txid}
	mempoolMap = &m
	lastMempool = time.Now()

	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("no mempool refresh expected; the cache was seeded fresh")
		return nil, nil
	}

	req := &walletrpc.GetMempoolTxRequest{}

	// Caller A parks inside Send, as a stalled client would.
	slow := &testmempoolslow{sending: make(chan struct{}), release: make(chan struct{})}
	slowDone := make(chan error, 1)
	go func() { slowDone <- lwd.GetMempoolTx(req, slow) }()
	select {
	case <-slow.sending:
	case <-time.After(10 * time.Second):
		t.Fatal("the slow caller never reached Send")
	}

	// Caller B must finish while A is still parked. If the mutex were still
	// held across Send, this would block until the test timed out.
	fastDone := make(chan error, 1)
	go func() { fastDone <- lwd.GetMempoolTx(req, &testmempooltx{}) }()
	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatal("second caller failed:", err)
		}
	case <-time.After(10 * time.Second):
		close(slow.release)
		t.Fatal("second caller blocked behind the stalled client -- the mutex is still held across resp.Send")
	}

	close(slow.release)
	if err := <-slowDone; err != nil {
		t.Fatal("slow caller failed:", err)
	}
}

// testmempoolcancel is a GetMempoolTx stream whose context is cancelled after
// the refresh has started, standing in for a client that hangs up mid-refresh.
type testmempoolcancel struct {
	walletrpc.CompactTxStreamer_GetMempoolTxServer
	ctx context.Context
}

func (t *testmempoolcancel) Context() context.Context        { return t.ctx }
func (t *testmempoolcancel) Send(*walletrpc.CompactTx) error { return nil }

// waitMempoolIdle waits for a detached refresh to finish.
func waitMempoolIdle(t *testing.T, lwd walletrpc.CompactTxStreamerServer) {
	t.Helper()
	s := lwd.(*lwdStreamer)
	for range 250 {
		s.mutex.Lock()
		busy := mempoolRefreshing
		s.mutex.Unlock()
		if !busy {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("mempool refresh still running")
}

// A client that cancels during its refresh returns at once, but the refresh
// runs on and is published, so cancelling can't keep the mempool view stale
// (GHSA-w64p-hjp5-3mj7).
func TestGetMempoolTxCancelDoesNotAbortRefresh(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	var mu sync.Mutex
	refreshes := 0
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getrawmempool" {
			testT.Fatal("unexpected method", method)
		}
		mu.Lock()
		refreshes++
		mu.Unlock()
		cancel()
		<-release
		return []byte("[]"), nil
	}
	err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempoolcancel{ctx: ctx})
	if status.Code(err) != codes.Canceled {
		t.Fatal("expected Canceled, got:", err)
	}
	close(release)
	waitMempoolIdle(t, lwd)
	if lastMempool.IsZero() {
		t.Fatal("the refresh was not published")
	}
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}); err != nil {
		t.Fatal(err)
	}
	if refreshes != 1 {
		t.Fatalf("expected the published refresh to hold off others, got %d refreshes", refreshes)
	}
}

// A refresh that times out must abort rather than publish a copy missing
// every transaction it hadn't fetched yet (GHSA-f9pw-q493-7qvh).
func TestGetMempoolTxTimedOutRefreshIsNotPublished(t *testing.T) {
	testT = t
	defer resetGlobals()
	defer func(d time.Duration) { mempoolRefreshTimeout = d }(mempoolRefreshTimeout)
	mempoolRefreshTimeout = 100 * time.Millisecond
	lwd, _ := testsetup()

	var txids []string
	for i := 0; i < 50; i++ {
		txids = append(txids, fmt.Sprintf("%064x", i))
	}
	listJSON, _ := json.Marshal(txids)
	fetches := 0
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getrawmempool":
			return listJSON, nil
		case "getrawtransaction":
			fetches++
			<-ctx.Done()
			return nil, ctx.Err()
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}
	err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{})
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatal("expected DeadlineExceeded, got:", err)
	}
	if fetches > 1 {
		t.Fatalf("refresh kept fetching after its timeout: %d fetches for 50 txids", fetches)
	}
	if mempoolMap != nil || !lastMempool.IsZero() {
		t.Fatal("a partial cache was published")
	}
}

// Refreshes that keep timing out still make progress, since each one carries
// on from what the last one fetched.
func TestGetMempoolTxTimedOutRefreshKeepsProgress(t *testing.T) {
	testT = t
	defer resetGlobals()
	defer func(d time.Duration) { mempoolRefreshTimeout = d }(mempoolRefreshTimeout)
	mempoolRefreshTimeout = 100 * time.Millisecond
	lwd, _ := testsetup()

	var txids []string
	for i := 0; i < 30; i++ {
		txids = append(txids, fmt.Sprintf("%064x", i))
	}
	listJSON, _ := json.Marshal(txids)
	var mu sync.Mutex
	fetches := map[string]int{}
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getrawmempool":
			return listJSON, nil
		case "getrawtransaction":
			mu.Lock()
			fetches[string(params[0])]++
			mu.Unlock()
			select {
			case <-time.After(20 * time.Millisecond):
				return json.Marshal(hex.EncodeToString(rawTxData[0]))
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}
	// Each attempt fetches about five of the 30 before timing out.
	var err error
	for range 20 {
		if err = lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}); err == nil {
			break
		}
	}
	if err != nil {
		t.Fatal("refresh never completed:", err)
	}
	if len(*mempoolMap) != len(txids) {
		t.Fatalf("published %d transactions, want %d", len(*mempoolMap), len(txids))
	}
	for txid, n := range fetches {
		// The fetch in flight at a timeout is lost and done again.
		if n > 2 {
			t.Fatalf("%s fetched %d times", txid, n)
		}
	}
}

// A client that stops reading must not keep others from refreshing.
func TestGetMempoolTxSlowReaderDoesNotBlockRefresh(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	txid := "6732cf8d67aac5b82a2a0f0217a7d4aa245b2adb0b97fd2d923dfc674415e221"
	var mu sync.Mutex
	refreshes := 0
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getrawmempool":
			mu.Lock()
			refreshes++
			mu.Unlock()
			return json.Marshal([]string{txid})
		case "getrawtransaction":
			return json.Marshal(hex.EncodeToString(rawTxData[0]))
		}
		return nil, nil
	}
	slow := &testmempoolslow{sending: make(chan struct{}), release: make(chan struct{})}
	slowDone := make(chan error, 1)
	go func() { slowDone <- lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, slow) }()
	<-slow.sending
	lastMempool = lastMempool.Add(-3 * time.Second)
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}); err != nil {
		t.Fatal(err)
	}
	close(slow.release)
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
	if refreshes != 2 {
		t.Fatalf("second caller after the interval did not refresh: %d refreshes", refreshes)
	}
}

type testgetsubtreeroots struct {
	walletrpc.CompactTxStreamer_GetSubtreeRootsServer
}

func (tg *testgetsubtreeroots) Context() context.Context {
	return context.Background()
}

func (tg *testgetsubtreeroots) Send(sr *walletrpc.SubtreeRoot) error {
	return nil
}

// An unrecognized ShieldedProtocol must arrive as InvalidArgument, not Unknown.
func TestGetSubtreeRootsUnknownProtocolIsInvalidArgument(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		testT.Fatal("the backend must not be called for an unrecognized shielded protocol")
		return nil, nil
	}
	err := lwd.GetSubtreeRoots(&walletrpc.GetSubtreeRootsArg{
		ShieldedProtocol: walletrpc.ShieldedProtocol(9999),
	}, &testgetsubtreeroots{})
	if err == nil {
		t.Fatal("GetSubtreeRoots should have failed on an unrecognized shielded protocol")
	}
	if status.Code(err) != codes.InvalidArgument {
		t.Fatal("expected InvalidArgument for an unrecognized shielded protocol, got:",
			status.Code(err), err)
	}

	// The recognized protocols still reach the backend, named as the RPC expects.
	for _, protocol := range []walletrpc.ShieldedProtocol{
		walletrpc.ShieldedProtocol_sapling,
		walletrpc.ShieldedProtocol_orchard,
		walletrpc.ShieldedProtocol_ironwood,
	} {
		called := false
		common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			called = true
			if method != "z_getsubtreesbyindex" {
				testT.Fatal("unexpected method", method)
			}
			var name string
			if err := json.Unmarshal(params[0], &name); err != nil {
				testT.Fatal("could not unmarshal the protocol parameter")
			}
			if name != protocol.String() {
				testT.Fatal("expected protocol", protocol.String(), "got", name)
			}
			return json.Marshal(common.ZcashdRpcReplyGetsubtreebyindex{})
		}
		if err := lwd.GetSubtreeRoots(&walletrpc.GetSubtreeRootsArg{
			ShieldedProtocol: protocol,
		}, &testgetsubtreeroots{}); err != nil {
			t.Fatal("GetSubtreeRoots failed for", protocol.String(), err)
		}
		if !called {
			t.Fatal("the backend was not called for", protocol.String())
		}
	}
}

// stubBackend installs common.RawRequest replies and errors for the
// getstandardfee method. The stub fails the test for any other method.
func stubBackend(t *testing.T, reply json.RawMessage, err error) {
	t.Helper()
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getstandardfee" {
			t.Fatal("unexpected backend method:", method)
		}
		if len(params) != 0 {
			t.Fatal("getstandardfee should take no parameters, got:", params)
		}
		return reply, err
	}
}

func TestGetStandardFee(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	// The happy path.
	for _, test := range []struct {
		name           string
		reply          string
		wantFeeZat     uint64
		wantEstVersion uint32
	}{
		{"zip2009 marginal fee", `{"standard_fee":1000,"version":0}`, 1000, 0},
		{"future estimator", `{"standard_fee":1734,"version":2}`, 1734, 2},
		{"missing version defaults to zero", `{"standard_fee":5000}`, 5000, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			stubBackend(t, json.RawMessage(test.reply), nil)
			fee, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
			if err != nil {
				t.Fatal("GetStandardFee failed:", err)
			}
			if fee.FeeZat != test.wantFeeZat || fee.EstimatorVersion != test.wantEstVersion {
				t.Fatal("got (", fee.FeeZat, ",", fee.EstimatorVersion,
					") want (", test.wantFeeZat, ",", test.wantEstVersion, ")")
			}
		})
	}

	// A backend without the RPC fails with method-not-found. The client
	// must see Unimplemented, not Unavailable.
	t.Run("method not found is Unimplemented", func(t *testing.T) {
		stubBackend(t, nil, &btcjson.RPCError{
			Code:    btcjson.ErrRPCMethodNotFound.Code,
			Message: "method not found",
		})
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if err == nil {
			t.Fatal("GetStandardFee should have failed")
		}
		if status.Code(err) != codes.Unimplemented {
			t.Fatal("expected Unimplemented for a backend without getstandardfee, got:",
				status.Code(err), err)
		}
	})

	// Other backend failures are retryable: Unavailable.
	t.Run("other rpc error is Unavailable", func(t *testing.T) {
		stubBackend(t, nil, &btcjson.RPCError{
			Code:    btcjson.ErrRPCMisc,
			Message: "internal error",
		})
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if status.Code(err) != codes.Unavailable {
			t.Fatal("expected Unavailable for a backend rpc error, got:", status.Code(err), err)
		}
	})
	t.Run("transport error is Unavailable", func(t *testing.T) {
		stubBackend(t, nil, errors.New("connection refused"))
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if status.Code(err) != codes.Unavailable {
			t.Fatal("expected Unavailable for a transport error, got:", status.Code(err), err)
		}
	})

	// Unparseable replies are a server bug, not retryable: Internal.
	t.Run("unparseable reply is Internal", func(t *testing.T) {
		stubBackend(t, json.RawMessage(`not json`), nil)
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if status.Code(err) != codes.Internal {
			t.Fatal("expected Internal for an unparseable reply, got:", status.Code(err), err)
		}
	})
	t.Run("null reply is Internal", func(t *testing.T) {
		stubBackend(t, nil, nil)
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if status.Code(err) != codes.Internal {
			t.Fatal("expected Internal for a null reply, got:", status.Code(err), err)
		}
	})
	t.Run("wrong-type field is Internal", func(t *testing.T) {
		stubBackend(t, json.RawMessage(`{"standard_fee":"1000","version":0}`), nil)
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if status.Code(err) != codes.Internal {
			t.Fatal("expected Internal for a string fee field, got:", status.Code(err), err)
		}
	})
	t.Run("fractional fee is Internal", func(t *testing.T) {
		stubBackend(t, json.RawMessage(`{"standard_fee":1000.5,"version":0}`), nil)
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if status.Code(err) != codes.Internal {
			t.Fatal("expected Internal for a fractional fee, got:", status.Code(err), err)
		}
	})

	// Never pass through a zero fee.
	t.Run("zero fee is Internal", func(t *testing.T) {
		stubBackend(t, json.RawMessage(`{"standard_fee":0,"version":0}`), nil)
		_, err := lwd.GetStandardFee(context.Background(), &walletrpc.Empty{})
		if status.Code(err) != codes.Internal {
			t.Fatal("expected Internal for a zero fee, got:", status.Code(err), err)
		}
	})

	// Client cancellation is reported as Canceled.
	t.Run("cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		stubBackendCtx := func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			return nil, ctx.Err()
		}
		common.RawRequest = stubBackendCtx
		cancel()
		_, err := lwd.GetStandardFee(ctx, &walletrpc.Empty{})
		if status.Code(err) != codes.Canceled {
			t.Fatal("expected Canceled, got:", status.Code(err), err)
		}
	})
}

// A transaction whose reply fails to parse is skipped, rather than failing
// every refresh until it leaves the mempool.
func TestGetMempoolTxSkipsUnparseableTx(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	bad := strings.Repeat("00", 32)
	good := "6732cf8d67aac5b82a2a0f0217a7d4aa245b2adb0b97fd2d923dfc674415e221"
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getrawmempool":
			return json.Marshal([]string{bad, good})
		case "getrawtransaction":
			if string(params[0]) == `"`+bad+`"` {
				return json.Marshal("zz")
			}
			return json.Marshal(hex.EncodeToString(rawTxData[0]))
		}
		testT.Fatal("unexpected method", method)
		return nil, nil
	}
	resp := &testmempooltx{}
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, resp); err != nil {
		t.Fatal(err)
	}
	if resp.sent != 1 {
		t.Fatalf("expected the parseable transaction to be sent, got %d", resp.sent)
	}
}

// A failed refresh must not leave other callers on the old copy until the
// next interval (GHSA-w64p-hjp5-3mj7).
func TestGetMempoolTxFailedRefreshDoesNotStall(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	refreshes := 0
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getrawmempool" {
			testT.Fatal("unexpected method", method)
		}
		refreshes++
		if refreshes == 1 {
			return nil, errors.New("backend unavailable")
		}
		return []byte("[]"), nil
	}
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}); err == nil {
		t.Fatal("expected the failed refresh to return an error")
	}
	// The very next caller refreshes rather than waiting out the interval.
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}); err != nil {
		t.Fatal(err)
	}
	if refreshes != 2 {
		t.Fatalf("expected the next caller to refresh, got %d refreshes", refreshes)
	}
	// A published refresh still holds off others for the interval.
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}); err != nil {
		t.Fatal(err)
	}
	if refreshes != 2 {
		t.Fatalf("expected no refresh within the interval, got %d refreshes", refreshes)
	}
}

// While one refresh is running, other callers serve the cached copy rather
// than starting refreshes of their own.
func TestGetMempoolTxOneRefreshAtATime(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	refreshes := 0
	common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		mu.Lock()
		refreshes++
		first := refreshes == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
		return []byte("[]"), nil
	}
	done := make(chan error)
	go func() { done <- lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}) }()
	<-entered
	if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, &testmempooltx{}); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if refreshes != 1 {
		t.Fatalf("expected one refresh while another was running, got %d", refreshes)
	}
}

func TestGetMempoolTxCanonicalizesPoolTypes(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		return []byte("[]"), nil
	}
	poolTypes := make([]walletrpc.PoolType, 100_000)
	for i := range poolTypes {
		poolTypes[i] = walletrpc.PoolType_ORCHARD
	}
	req := &walletrpc.GetMempoolTxRequest{PoolTypes: poolTypes}
	if err := lwd.GetMempoolTx(req, &testmempooltx{}); err != nil {
		t.Fatal(err)
	}
	if len(req.PoolTypes) != 1 {
		t.Fatalf("GetMempoolTx filtered against %d pool types, expected 1", len(req.PoolTypes))
	}
}

// TestBackendTxidLength guards against a server crash (Go slice-to-array
// conversion panic inside hash32.FromSlice / hash32.ReverseSlice) when the
// backend returns a txid that is not valid hex, or valid hex of some length
// other than 32 bytes. The three call sites previously converted backend
// txids without validating them (GetTaddressTransactions even discarded the
// hex.DecodeString error), so one malformed reply field would take down every
// wallet connected to the server.
func TestBackendTxidLength(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()

	validAddr := "t1234567890123456789012345678901234"
	filter := &walletrpc.TransparentAddressBlockFilter{
		Address: validAddr,
		Range: &walletrpc.BlockRange{
			Start: &walletrpc.BlockID{Height: 20},
			End:   &walletrpc.BlockID{Height: 30},
		},
	}

	for _, txid := range []string{"not-hex", "abcd", testTxid} {
		t.Run("GetTaddressTransactions txid "+txid, func(t *testing.T) {
			common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
				switch method {
				case "getaddresstxids":
					return json.Marshal([]string{txid})
				case "getrawtransaction":
					// Reached only for a well-formed txid; any error stops the
					// fan-out, which this test is not about.
					return nil, errors.New("-5: no such tx")
				default:
					testT.Fatal("unexpected method", method)
					return nil, nil
				}
			}
			// A panic (not an error return) fails the test with the panic
			// itself; that is the regression this guards against.
			err := lwd.GetTaddressTransactions(filter, &testgettx{})
			if len(txid) != 64 {
				if err == nil {
					t.Fatal("a malformed txid must be rejected, not ignored")
				}
				if status.Code(err) != codes.Internal {
					t.Fatal("expected Internal for a malformed txid, got:", status.Code(err), err)
				}
			} else if err == nil {
				t.Fatal("expected the getrawtransaction stub error for a well-formed txid")
			}
		})
	}

	t.Run("GetMempoolTx txid", func(t *testing.T) {
		resp := &testmempooltx{}
		common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			switch method {
			case "getrawmempool":
				return json.Marshal([]string{"abcd"})
			case "getrawtransaction":
				// The raw tx is fetched (and must parse) before the txid
				// itself is converted.
				return json.Marshal(hex.EncodeToString(rawTxData[0]))
			default:
				testT.Fatal("unexpected method", method)
				return nil, nil
			}
		}
		// A malformed mempool txid is skipped (retried on the next
		// refresh) rather than failing the whole refresh; the regression
		// this guards against is the panic inside hash32.FromSlice.
		if err := lwd.GetMempoolTx(&walletrpc.GetMempoolTxRequest{}, resp); err != nil {
			t.Fatal(err)
		}
		if resp.sent != 0 {
			t.Fatalf("expected the malformed txid to be skipped, got %d", resp.sent)
		}
	})

	t.Run("GetAddressUtxos txid", func(t *testing.T) {
		common.RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			if method != "getaddressutxos" {
				testT.Fatal("unexpected method", method)
			}
			return json.Marshal([]common.ZcashdRpcReplyGetaddressutxos{{
				Address:     validAddr,
				Txid:        "abcd",
				OutputIndex: 0,
				Script:      "00",
				Satoshis:    1000,
				Height:      20,
			}})
		}
		_, err := lwd.GetAddressUtxos(context.Background(),
			&walletrpc.GetAddressUtxosArg{Addresses: []string{validAddr}})
		if err == nil {
			t.Fatal("a malformed txid must be rejected")
		}
		if status.Code(err) != codes.Internal {
			t.Fatal("expected Internal for a malformed txid, got:", status.Code(err), err)
		}
	})
}

type collectedBlockRange struct {
	walletrpc.CompactTxStreamer_GetBlockRangeServer
	blocks []*walletrpc.CompactBlock
}

func (c *collectedBlockRange) Context() context.Context { return context.Background() }

func (c *collectedBlockRange) Send(b *walletrpc.CompactBlock) error {
	c.blocks = append(c.blocks, b)
	return nil
}

// One block has one hash. The node reports the tip in display order
// (byte-reversed), and every RPC returns the 32 bytes of SHA-256d(header) in
// protocol order.
func TestTipHashIsTheSameInEveryRPC(t *testing.T) {
	testT = t
	defer resetGlobals()
	var blockHex string
	if err := json.Unmarshal(blocks[0], &blockHex); err != nil {
		t.Fatal(err)
	}
	raw, err := hex.DecodeString(blockHex)
	if err != nil {
		t.Fatal(err)
	}
	// A version-4 header is 140 bytes, then the CompactSize fd 40 05 and the
	// 1,344-byte Equihash solution.
	if !bytes.Equal(raw[140:143], []byte{0xfd, 0x40, 0x05}) {
		t.Fatalf("solution length bytes %x", raw[140:143])
	}
	first := sha256.Sum256(raw[:140+3+1344])
	want := sha256.Sum256(first[:])
	display := make([]byte, 32)
	for i := range want {
		display[i] = want[31-i]
	}

	block := parser.NewBlock()
	if _, err := block.ParseFromSlice(raw); err != nil {
		t.Fatal(err)
	}
	height := block.GetHeight()
	cache := common.NewBlockCache(t.TempDir(), unitTestChain, height, 0)
	defer cache.Close()
	if err := cache.Add(height, block.ToCompact()); err != nil {
		t.Fatal(err)
	}
	lwd, err := NewLwdStreamer(cache, "main", false, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	common.RawRequest = func(_ context.Context, method string, _ []json.RawMessage) (json.RawMessage, error) {
		if method != "getblockchaininfo" {
			testT.Fatal("unexpected method", method)
		}
		return json.Marshal(map[string]any{"blocks": height, "bestblockhash": hex.EncodeToString(display)})
	}

	latest, err := lwd.GetLatestBlock(context.Background(), &walletrpc.ChainSpec{})
	if err != nil {
		t.Fatal(err)
	}
	unary, err := lwd.GetBlock(context.Background(), &walletrpc.BlockID{Height: uint64(height)})
	if err != nil {
		t.Fatal(err)
	}
	stream := &collectedBlockRange{}
	span := &walletrpc.BlockRange{Start: &walletrpc.BlockID{Height: uint64(height)}, End: &walletrpc.BlockID{Height: uint64(height)}}
	if err := lwd.GetBlockRange(span, stream); err != nil || len(stream.blocks) != 1 {
		t.Fatalf("GetBlockRange: %v, %d blocks", err, len(stream.blocks))
	}
	if latest.Height != uint64(height) {
		t.Errorf("GetLatestBlock height %d, want %d", latest.Height, height)
	}
	for name, got := range map[string][]byte{
		"GetLatestBlock": latest.Hash,
		"GetBlock":       unary.Hash,
		"GetBlockRange":  stream.blocks[0].Hash,
	} {
		if !bytes.Equal(got, want[:]) {
			t.Errorf("%s hash %x, want %x", name, got, want)
		}
	}
}

type testmempoolstream struct {
	walletrpc.CompactTxStreamer_GetMempoolStreamServer
	ctx context.Context
}

func (s testmempoolstream) Context() context.Context           { return s.ctx }
func (testmempoolstream) Send(*walletrpc.RawTransaction) error { return nil }

// A backend error reaches the client as Internal, not Unknown. A context error
// is passed through, for gRPC to give it its own code.
func TestGetMempoolStreamErrorCodes(t *testing.T) {
	testT = t
	defer resetGlobals()
	lwd, _ := testsetup()
	saved := common.Time
	defer func() { common.Time = saved }()
	common.Time.Now, common.Time.After = time.Now, time.After
	get := func(backendErr error) error {
		common.RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
			return nil, backendErr
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return lwd.GetMempoolStream(&walletrpc.Empty{}, testmempoolstream{ctx: ctx})
	}
	if err := get(errors.New("backend unreachable")); status.Code(err) != codes.Internal {
		t.Errorf("backend error: got %v, want Internal", err)
	}
	if err := get(fmt.Errorf("refresh: %w", context.DeadlineExceeded)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("context error: got %v", err)
	}
}
