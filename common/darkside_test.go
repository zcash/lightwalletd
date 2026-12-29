package common

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/metadata"
)

// TestSetPrevhashChainConsistency verifies that after setPrevhash runs,
// each block's prevhash matches the actual hash of the preceding block.
// This is a regression test for issue #552, where setPrevhash computed
// block hashes from stale (pre-update) bytes, causing an infinite
// add/reorg loop in BlockIngestor.
func TestSetPrevhashChainConsistency(t *testing.T) {
	os.RemoveAll(unitTestPath)
	cache = NewBlockCache(unitTestPath, unitTestChain, 100, 0)
	defer os.RemoveAll(unitTestPath)
	defer cache.Close()
	DarksideEnabled = true
	defer func() { DarksideEnabled = false }()

	state = darksideState{
		resetted:               true,
		startHeight:            100,
		latestHeight:           -1,
		branchID:               "bad",
		chainName:              "test",
		cache:                  cache,
		activeBlocks:           make([]*activeBlock, 0),
		stagedBlocks:           make([][]byte, 0),
		incomingTransactions:   make([][]byte, 0),
		stagedTransactions:     make([]stagedTx, 0),
		stagedTreeStates:       make(map[uint64]*DarksideTreeState),
		stagedTreeStatesByHash: make(map[string]*DarksideTreeState),
	}

	// Stage 5 empty blocks starting at height 100.
	err := DarksideStageBlocksCreate(100, 0, 5)
	if err != nil {
		t.Fatal("DarksideStageBlocksCreate failed:", err)
	}

	// Move staged blocks to active and apply.
	stagedBlocks := state.stagedBlocks
	state.stagedBlocks = nil
	for _, blockBytes := range stagedBlocks {
		if err := addBlockActive(blockBytes); err != nil {
			t.Fatal("addBlockActive failed:", err)
		}
	}

	if len(state.activeBlocks) != 5 {
		t.Fatal("expected 5 active blocks, got", len(state.activeBlocks))
	}

	// Run setPrevhash to link the chain.
	setPrevhash()
	state.latestHeight = 104

	// for each block after the first, its prevhash field
	// must equal the hash of the preceding block (both computed from
	// the final raw bytes).
	var prevHash hash32.T
	for i, ab := range state.activeBlocks {
		block := parser.NewBlock()
		rest, err := block.ParseFromSlice(ab.bytes)
		if err != nil {
			t.Fatalf("block %d: ParseFromSlice failed: %v", i, err)
		}
		if len(rest) != 0 {
			t.Fatalf("block %d: trailing bytes after parse", i)
		}

		if i > 0 {
			blockPrevHash := block.GetPrevHash()
			if blockPrevHash != prevHash {
				t.Errorf("block %d (height %d): prevhash mismatch\n  got:  %x\n  want: %x",
					i, block.GetHeight(), blockPrevHash, prevHash)
			}
		}
		prevHash = block.GetEncodableHash()
		height, _ := json.Marshal(state.startHeight + i)
		got, err := darksideRawRequest("getblockhash", []json.RawMessage{height})
		if err != nil || string(got) != `"`+block.GetDisplayHashString()+`"` {
			t.Fatalf("getblockhash(%s) = %s, %v; want %s", height, got, err, block.GetDisplayHashString())
		}
	}
	if _, err := darksideRawRequest("getblockhash", []json.RawMessage{json.RawMessage("105")}); err == nil {
		t.Fatal("getblockhash accepted a height above the tip")
	}
}

// The ingestor needs `mutex` to finish its request, so DarksideReset must not
// hold it while waiting for the ingestor to stop.
func TestDarksideResetStopsBusyIngestor(t *testing.T) {
	defer resetGlobals()
	cache := NewBlockCache(t.TempDir(), unitTestChain, 100, 0)
	defer cache.Close()
	mutex.Lock()
	state.cache = cache
	mutex.Unlock()

	Time.Now = time.Now
	Time.Sleep = func(time.Duration) { time.Sleep(time.Millisecond) }
	var once sync.Once
	entered, release := make(chan struct{}), make(chan struct{})
	RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		once.Do(func() {
			close(entered)
			<-release
		})
		return darksideRawRequest(method, params)
	}

	if err := DarksideReset(100, "cafe", "test", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := DarksideStageBlocksCreate(100, 0, 1); err != nil {
		t.Fatal(err)
	}
	if err := DarksideApplyStaged(100); err != nil {
		t.Fatal(err)
	}
	<-entered

	done := make(chan error, 1)
	go func() { done <- DarksideReset(100, "cafe", "test", 0, 0, 0) }()
	time.Sleep(100 * time.Millisecond) // let it start waiting for the ingestor
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DarksideReset and the ingestor are waiting for each other")
	}
}

// subtreeRootStream is a test double for the gRPC stream used by
// DarksideGetSubtreeRoots.
type subtreeRootStream struct {
	roots []*walletrpc.SubtreeRoot
}

func (s *subtreeRootStream) Send(root *walletrpc.SubtreeRoot) error {
	s.roots = append(s.roots, root)
	return nil
}
func (s *subtreeRootStream) SetHeader(metadata.MD) error  { return nil }
func (s *subtreeRootStream) SendHeader(metadata.MD) error { return nil }
func (s *subtreeRootStream) SetTrailer(metadata.MD)       {}
func (s *subtreeRootStream) Context() context.Context     { return context.Background() }
func (s *subtreeRootStream) SendMsg(any) error            { return nil }
func (s *subtreeRootStream) RecvMsg(any) error            { return nil }

// TestDarksideGetStandardFee checks the darksidewalletd reply to the
// getstandardfee RPC behind the GetStandardFee gRPC.
func TestDarksideGetStandardFee(t *testing.T) {
	cache := NewBlockCache(t.TempDir(), unitTestChain, 100, 0)

	mutex.Lock()
	state.cache = cache
	mutex.Unlock()

	if err := DarksideReset(100, "cafe", "test", 0, 0, 0); err != nil {
		t.Fatal(err)
	}

	result, err := darksideRawRequest("getstandardfee", []json.RawMessage{})
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		StandardFee uint64 `json:"standard_fee"`
		Version     uint32 `json:"version"`
	}
	if err := json.Unmarshal(result, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.StandardFee != 1000 || reply.Version != 0 {
		t.Fatal("expected standard fee 1000 with estimator version 0, got (",
			reply.StandardFee, ",", reply.Version, ")")
	}
}

// TestDarksideClearAllTreeStatesClearsHashIndex is a regression test for the
// bug where DarksideClearAllTreeStates cleared the by-height map but left
// the by-hash index populated, so tree states remained retrievable by hash.
func TestDarksideClearAllTreeStatesClearsHashIndex(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	cache := NewBlockCache(t.TempDir(), unitTestChain, 100, 0)

	mutex.Lock()
	state.cache = cache
	mutex.Unlock()

	if err := DarksideReset(100, "cafe", "test", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := DarksideAddTreeState(DarksideTreeState{
		Network:      "test",
		Height:       123,
		Hash:         hash,
		Time:         456,
		SaplingTree:  "sapling",
		OrchardTree:  "orchard",
		IronwoodTree: "ironwood",
	}); err != nil {
		t.Fatal(err)
	}

	hashJSON, err := json.Marshal(hash)
	if err != nil {
		t.Fatal(err)
	}
	result, err := darksideRawRequest("z_gettreestate", []json.RawMessage{hashJSON})
	if err != nil {
		t.Fatal(err)
	}
	var treeState ZcashdRpcReplyGettreestate
	if err := json.Unmarshal(result, &treeState); err != nil {
		t.Fatal(err)
	}
	if treeState.Ironwood.Commitments.FinalState != "ironwood" {
		t.Fatal("ironwood tree state was not returned")
	}

	if err := DarksideClearAllTreeStates(); err != nil {
		t.Fatal(err)
	}
	if _, err := darksideRawRequest("z_gettreestate", []json.RawMessage{hashJSON}); err == nil {
		t.Fatal("tree state should not be available by hash after clearing")
	}
	// Removing by height or hash after clearing should be a no-op, not a crash.
	if err := DarksideRemoveTreeState(&walletrpc.BlockID{Height: 123}); err != nil {
		t.Fatal(err)
	}
	if err := DarksideRemoveTreeState(&walletrpc.BlockID{Hash: bytes.Repeat([]byte{0xab}, 32)}); err != nil {
		t.Fatal(err)
	}
}

// TestDarksideGetSubtreeRootsZeroMaxEntriesReturnsAll is a regression test for
// the bug where MaxEntries == 0 caused DarksideGetSubtreeRoots to return no
// roots, because limit > 0 was always false. After the fix, 0 means unlimited.
func TestDarksideGetSubtreeRootsZeroMaxEntriesReturnsAll(t *testing.T) {
	cache := NewBlockCache(t.TempDir(), unitTestChain, 100, 0)

	mutex.Lock()
	state.cache = cache
	mutex.Unlock()

	if err := DarksideReset(100, "cafe", "test", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := DarksideSetSubtreeRoots(&walletrpc.DarksideSubtreeRoots{
		ShieldedProtocol: walletrpc.ShieldedProtocol_ironwood,
		StartIndex:       7,
		SubtreeRoots: []*walletrpc.SubtreeRoot{
			{
				RootHash:              []byte{1},
				CompletingBlockHash:   []byte{11},
				CompletingBlockHeight: 101,
			},
			{
				RootHash:              []byte{2},
				CompletingBlockHash:   []byte{12},
				CompletingBlockHeight: 102,
			},
			{
				RootHash:              []byte{3},
				CompletingBlockHash:   []byte{13},
				CompletingBlockHeight: 103,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	allRoots := &subtreeRootStream{}
	if err := DarksideGetSubtreeRoots(&walletrpc.GetSubtreeRootsArg{
		ShieldedProtocol: walletrpc.ShieldedProtocol_ironwood,
		StartIndex:       7,
	}, allRoots); err != nil {
		t.Fatal(err)
	}
	if len(allRoots.roots) != 3 {
		t.Fatalf("expected all roots for zero maxEntries, got %d", len(allRoots.roots))
	}

	limitedRoots := &subtreeRootStream{}
	if err := DarksideGetSubtreeRoots(&walletrpc.GetSubtreeRootsArg{
		ShieldedProtocol: walletrpc.ShieldedProtocol_ironwood,
		StartIndex:       8,
		MaxEntries:       1,
	}, limitedRoots); err != nil {
		t.Fatal(err)
	}
	if len(limitedRoots.roots) != 1 || !bytes.Equal(limitedRoots.roots[0].RootHash, []byte{2}) {
		t.Fatal("limited subtree roots response was incorrect")
	}
}

// The darkside getaddressutxos mock matches addresses by string, so it serves
// a post-quantum (PQ) coin, with its empty script, like any other coin.
func TestDarksideGetaddressutxosServesPQCoin(t *testing.T) {
	const pqAddr = "turegtest1mhglswmzvy6tezcwhg9ka3gtk4wpz4d2fhncx0fyw0jyg5qcn4ex66te43g332hutsrayxuglaxlg46ry5uyjr6z"
	defer DarksideClearAddressUtxos()
	pqCoin := ZcashdRpcReplyGetaddressutxos{
		Address:     pqAddr,
		Txid:        "0788e4dc9973cd9a54e0f4d51ec96f4b8e6a8e0f8a1e1e9e4b2c2a1d0e0f0a0b",
		OutputIndex: 3,
		Script:      "",
		Satoshis:    5000,
		Height:      8,
	}
	DarksideAddAddressUtxo(ZcashdRpcReplyGetaddressutxos{
		Address: "t1" + strings.Repeat("a", 33), Script: "76a9", Satoshis: 1000,
	})
	DarksideAddAddressUtxo(pqCoin)

	param, _ := json.Marshal(ZcashdRpcRequestGetaddressutxos{Addresses: []string{pqAddr}})
	result, err := darksideRawRequest("getaddressutxos", []json.RawMessage{param})
	if err != nil {
		t.Fatal("getaddressutxos failed:", err)
	}
	var reply []ZcashdRpcReplyGetaddressutxos
	if err := json.Unmarshal(result, &reply); err != nil {
		t.Fatal("could not unmarshal getaddressutxos reply:", err)
	}
	if len(reply) != 1 || reply[0] != pqCoin {
		t.Fatalf("expected only the PQ coin, got %+v", reply)
	}
}

// TestDarksideSetTxID checks that darkside mode gives a v7 transaction its
// ZIP 248 txid, keeps SHA256d for other transactions, and rejects a v7
// transaction whose ZIP 248 txid cannot be computed.
func TestDarksideSetTxID(t *testing.T) {
	// firstVector returns the given hex columns of the first vector in a
	// zcash-test-vectors JSON file, whose first two rows are the source and
	// the column names.
	firstVector := func(path string, columns ...int) [][]byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var rows [][]json.RawMessage
		if err := json.Unmarshal(data, &rows); err != nil {
			t.Fatal(err)
		}
		var fields [][]byte
		for _, c := range columns {
			var s string
			if err := json.Unmarshal(rows[2][c], &s); err != nil {
				t.Fatal(err)
			}
			b, err := hex.DecodeString(s)
			if err != nil {
				t.Fatal(err)
			}
			fields = append(fields, b)
		}
		return fields
	}
	sha256d := func(b []byte) hash32.T {
		digest := sha256.Sum256(b)
		return sha256.Sum256(digest[:])
	}

	v5Raw := firstVector("../testdata/tx_v5.json", 0)[0]
	v7 := firstVector("../testdata/zip_0248_tx.json", 2, 3) // tx, txid
	// A v7 transaction with an empty effecting bundle of unknown type 99,
	// which the parser skips but whose effects digest is unknown.
	unknownRaw, _ := hex.DecodeString("0700008020a387879230e14264000000" + "00" + "01630000" + "00")

	parse := func(name string, raw []byte) *parser.Transaction {
		tx := parser.NewTransaction()
		if rest, err := tx.ParseFromSlice(raw); err != nil || len(rest) != 0 {
			t.Fatalf("%s: parse: %v, %d trailing bytes", name, err, len(rest))
		}
		return tx
	}

	for _, tt := range []struct {
		name string
		raw  []byte
		want hash32.T
	}{
		{"v5", v5Raw, sha256d(v5Raw)},
		{"v7", v7[0], hash32.T(v7[1])},
	} {
		tx := parse(tt.name, tt.raw)
		if err := darksideSetTxID(tx); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		if got := tx.GetEncodableHash(); got != tt.want {
			t.Errorf("%s: txid %x, want %x", tt.name, got, tt.want)
		}
	}

	// The unknown-bundle transaction gets an error and no txid, in
	// particular not the SHA256d of its encoding.
	tx := parse("v7 with unknown bundle", unknownRaw)
	if err := darksideSetTxID(tx); err == nil {
		t.Fatal("v7 with unknown bundle: no error")
	}
	if got := tx.GetEncodableHash(); got != hash32.Nil {
		t.Errorf("v7 with unknown bundle: txid set to %x", got)
	}

	// sendrawtransaction rejects it instead of accepting it.
	mutex.Lock()
	state.cache = NewBlockCache(t.TempDir(), unitTestChain, 100, 0)
	mutex.Unlock()
	if err := DarksideReset(100, "cafe", "test", 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	param, _ := json.Marshal(hex.EncodeToString(unknownRaw))
	_, err := darksideRawRequest("sendrawtransaction", []json.RawMessage{param})
	wantNoTxIDError(t, "sendrawtransaction", err)
	if len(state.incomingTransactions) != 0 {
		t.Errorf("sendrawtransaction kept %d transactions", len(state.incomingTransactions))
	}
}

// wantNoTxIDError fails the test unless err is the error darksideSetTxID
// returns for a v7 transaction whose txid cannot be computed. Checking only
// that some error came back would also pass if that error were dropped and the
// request failed later for another reason, such as not finding a transaction.
func wantNoTxIDError(t *testing.T, what string, err error) {
	t.Helper()
	const want = "cannot compute the txid of a v7 transaction"
	if err == nil {
		t.Errorf("%s: no error", what)
	} else if !strings.Contains(err.Error(), want) {
		t.Errorf("%s: error %q, want one containing %q", what, err, want)
	}
}

// TestDarksideRefusesV7WithoutTxID checks that darkside mode refuses a v7
// transaction whose ZIP 248 txid cannot be computed wherever it can enter,
// and that the requests that read transactions fail rather than invent a txid
// if one gets in anyway.
func TestDarksideRefusesV7WithoutTxID(t *testing.T) {
	// A v7 transaction with an empty effecting bundle of unknown type 99.
	badTx, _ := hex.DecodeString("0700008020a387879230e14264000000" + "00" + "01630000" + "00")
	// A block at height 797905 with a v4 coinbase transaction (the one
	// DarksideStageBlocksCreate uses) followed by badTx.
	coinbase, _ := hex.DecodeString("0400008085202f890100000000000000000000000000000000000000000000000000" +
		"00000000000000ffffffff2a03d12c0c00043855975e464b8896790758f824ceac97836" +
		"22c17ed38f1669b8a45ce1da857dbbe7950e2ffffffff02a0ebce1d000000001976a914" +
		"7ed15946ec14ae0cd8fa8991eb6084452eb3f77c88ac405973070000000017a914e445cf" +
		"a944b6f2bdacefbda904a81d5fdd26d77f8700000000000000000000000000000000000000")
	header, err := (&parser.BlockHeader{RawBlockHeader: &parser.RawBlockHeader{
		Version:  4,
		Solution: make([]byte, 1344),
	}}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	badBlock := append(append(append(header, 2), coinbase...), badTx...)
	if block := parser.NewBlock(); func() bool {
		rest, err := block.ParseFromSlice(badBlock)
		return err != nil || len(rest) != 0 || block.GetHeight() != 797905
	}() {
		t.Fatal("test block does not parse as expected")
	}

	reset := func() {
		mutex.Lock()
		state.cache = NewBlockCache(t.TempDir(), unitTestChain, 100, 0)
		mutex.Unlock()
		if err := DarksideReset(100, "cafe", "test", 0, 0, 0); err != nil {
			t.Fatal(err)
		}
	}
	request := func(method string, params ...string) error {
		var raw []json.RawMessage
		for _, p := range params {
			raw = append(raw, json.RawMessage(p))
		}
		_, err := darksideRawRequest(method, raw)
		return err
	}

	// Every way in refuses it.
	reset()
	wantNoTxIDError(t, "StageTransactions", DarksideStageTransaction(101, badTx))
	wantNoTxIDError(t, "StageBlocksStream",
		DarksideStageBlockStream(hex.EncodeToString(badBlock)))
	wantNoTxIDError(t, "AddAddressTransaction",
		DarksideAddAddressTransaction(&walletrpc.DarksideAddressTransaction{
			Address: "t1x", Data: badTx, Height: 101,
		}))
	if len(state.stagedTransactions) != 0 || len(state.stagedBlocks) != 0 ||
		len(state.getAddressTransactions) != 0 {
		t.Error("a refused transaction or block was kept")
	}

	// If it is already in the state, the requests that read it fail. Each
	// place getrawtransaction searches is checked on its own, with a txid
	// that is not there, so the search reaches the bad transaction.
	missingTxid := `"` + strings.Repeat("11", 32) + `"`
	for _, place := range []struct {
		name string
		put  func()
	}{
		{"active block", func() {
			state.latestHeight = 100
			state.activeBlocks = []*activeBlock{{bytes: badBlock}}
		}},
		{"staged block", func() { state.stagedBlocks = [][]byte{badBlock} }},
		{"staged transaction", func() {
			state.stagedTransactions = []stagedTx{{height: 101, bytes: badTx}}
		}},
		{"address transaction", func() {
			state.getAddressTransactions = []*walletrpc.DarksideAddressTransaction{
				{Address: "t1x", Data: badTx, Height: 101},
			}
		}},
	} {
		reset()
		place.put()
		wantNoTxIDError(t, "getrawtransaction, "+place.name,
			request("getrawtransaction", missingTxid, `1`))
		switch place.name {
		case "active block":
			wantNoTxIDError(t, "getblock", request("getblock", `"100"`, `1`))
		case "staged block", "staged transaction":
			wantNoTxIDError(t, "getrawmempool, "+place.name, request("getrawmempool"))
		case "address transaction":
			wantNoTxIDError(t, "getaddresstxids",
				request("getaddresstxids", `{"addresses":["t1x"],"start":0}`))
		}
	}
}
