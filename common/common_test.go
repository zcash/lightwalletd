// Copyright (c) 2019-2020 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package common

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	dto "github.com/prometheus/client_model/go"
	"github.com/sirupsen/logrus"
	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ------------------------------------------ Setup
//
// This section does some setup things that may (even if not currently)
// be useful across multiple tests.

var (
	testT     *testing.T
	step      int // The various stub callbacks need to sequence through states
	logger    = logrus.New()
	blocks    [][]byte // four test blocks
	testcache *BlockCache
)

const (
	testTxid      = "1234000000000000000000000000000000000000000000000000000000000000"
	testBlockid40 = "0000000000000000000000000000000000000000000000000000000000380640"
	testBlockid41 = "0000000000000000000000000000000000000000000000000000000000380641"
	testBlockid42 = "0000000000000000000000000000000000000000000000000000000000380642"
)

// TestMain does common setup that's shared across multiple tests
func TestMain(m *testing.M) {
	output, err := os.OpenFile("test-log", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		os.Stderr.WriteString(fmt.Sprintf("Cannot open test-log: %v", err))
		os.Exit(1)
	}
	logger.SetOutput(output)
	Log = logger.WithFields(logrus.Fields{
		"app": "test",
	})

	// Several tests need test blocks; read all 4 into memory just once
	// (for efficiency).
	testBlocks, err := os.Open("../testdata/blocks")
	if err != nil {
		os.Stderr.WriteString(fmt.Sprintf("Cannot open testdata/blocks: %v", err))
		os.Exit(1)
	}
	scan := bufio.NewScanner(testBlocks)
	for scan.Scan() { // each line (block)
		blockJSON, _ := json.Marshal(scan.Text())
		blocks = append(blocks, blockJSON)
	}
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, 0)

	// Setup is done; run all tests.
	exitcode := m.Run()

	// cleanup
	os.Remove("test-log")

	os.Exit(exitcode)
}

// Allow tests to verify that sleep has been called (for retries)
var sleepCount int
var sleepDuration time.Duration

func sleepStub(d time.Duration) {
	sleepCount++
	sleepDuration += d
}
func nowStub() time.Time {
	start := time.Time{}
	return start.Add(sleepDuration)
}

// afterStub returns a pre-fired channel so the select case in GetMempool's
// cancel-aware sleep fires immediately, accumulating sleepDuration like
// sleepStub does. Used by tests that exercise GetMempool's wait loop.
func afterStub(d time.Duration) <-chan time.Time {
	sleepCount++
	sleepDuration += d
	ch := make(chan time.Time, 1)
	ch <- time.Time{}
	return ch
}

// resetGlobals restores the package globals that tests replace -- the RPC and
// time stubs, the state those stubs accumulate, and the mempool cache that
// GetMempool maintains -- to the values they have at package initialization.
// Any test that installs a stub or otherwise dirties this state should
// "defer resetGlobals()" so it doesn't leak into later tests, even if the test
// exits early via t.Fatal. Restoring the function pointers to nil (rather than
// to a working implementation) means that a test that forgets to install a
// stub panics rather than silently running against a leftover one.
func resetGlobals() {
	RawRequest = nil
	Time.Sleep = nil
	Time.Now = nil
	Time.After = nil
	step = 0
	sleepCount = 0
	sleepDuration = 0
	DonationAddress = ""
	g_lastBlockChainInfo = &ZcashdRpcReplyGetblockchaininfo{}
	g_lastTime = time.Time{}
	g_txidSeen = map[txid]struct{}{}
	g_txList = nil
	g_refreshing = false
	g_generation = 0
	SetPQSupport("", false)
	SetPQCompactSupport(true)
}

// ------------------------------------------ GetLightdInfo()

func getLightdInfoStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	step++
	switch method {
	case "getinfo":
		r, _ := json.Marshal(&ZcashdRpcReplyGetinfo{})
		return r, nil

	case "getblockchaininfo":
		// Test retry logic (for the moment, it's very simple, just one retry).
		switch step {
		case 1:
			return json.RawMessage{}, errors.New("first failure")
		case 2:
			if sleepCount != 1 || sleepDuration != 15*time.Second {
				testT.Error("unexpected sleeps", sleepCount, sleepDuration)
			}
		}
		r, _ := json.Marshal(&ZcashdRpcReplyGetblockchaininfo{
			Blocks:    9977,
			Chain:     "bugsbunny",
			Consensus: ConsensusInfo{Chaintip: "someid"},
			Upgrades: map[string]Upgradeinfo{
				"a": {
					Name:             "a",
					ActivationHeight: 5,
					Status:           "active",
				},
				"b": {
					Name:             "b",
					ActivationHeight: 6,
					Status:           "pending",
				},
				"c": {
					Name:             "c",
					ActivationHeight: 7,
					Status:           "pending",
				},
			},
		})
		return r, nil
	}
	return nil, nil
}

func TestGetLightdInfo(t *testing.T) {
	testT = t
	RawRequest = getLightdInfoStub
	defer resetGlobals()
	Time.Sleep = sleepStub
	// This calls the getblockchaininfo rpc just to establish connectivity with zcashd
	FirstRPC()

	DonationAddress = "ua1234test"

	// Ensure the retry happened as expected
	logFile, err := os.ReadFile("test-log")
	if err != nil {
		t.Fatal("Cannot read test-log", err)
	}
	logStr := string(logFile)
	if !strings.Contains(logStr, "retrying") {
		t.Fatal("Cannot find retrying in test-log")
	}
	if !strings.Contains(logStr, "retry=1") {
		t.Fatal("Cannot find retry=1 in test-log")
	}

	// Check the success case (second attempt)
	getLightdInfo, err := GetLightdInfo()
	if err != nil {
		t.Fatal("GetLightdInfo failed")
	}
	if getLightdInfo.SaplingActivationHeight != 0 {
		t.Error("unexpected saplingActivationHeight", getLightdInfo.SaplingActivationHeight)
	}
	if getLightdInfo.BlockHeight != 9977 {
		t.Error("unexpected blockHeight", getLightdInfo.BlockHeight)
	}
	if getLightdInfo.ChainName != "bugsbunny" {
		t.Error("unexpected chainName", getLightdInfo.ChainName)
	}
	if getLightdInfo.ConsensusBranchId != "someid" {
		t.Error("unexpected ConsensusBranchId", getLightdInfo.ConsensusBranchId)
	}
	if getLightdInfo.DonationAddress != "ua1234test" {
		t.Error("unexpected DonationAddress", getLightdInfo.DonationAddress)
	}
	// Clients are required to check this before requesting non-default
	// poolTypes, so an empty value tells them transparent data is unavailable
	// even though this server serves it.
	if getLightdInfo.LightwalletProtocolVersion != LightwalletProtocolVersion {
		t.Error("unexpected LightwalletProtocolVersion", getLightdInfo.LightwalletProtocolVersion)
	}
	if getLightdInfo.LightwalletProtocolVersion != "v0.7.0" {
		t.Error("unexpected LightwalletProtocolVersion value", getLightdInfo.LightwalletProtocolVersion)
	}
	if !getLightdInfo.PqCompactSupport {
		t.Error("expected PqCompactSupport to default to true")
	}
	// If more than one network upgrade is pending, the closest
	// (next) should be reported.
	if getLightdInfo.UpgradeName != "b" {
		t.Error("unexpected UpgradeName", getLightdInfo.UpgradeName)
	}
	if getLightdInfo.UpgradeHeight != 6 {
		t.Error("unexpected UpgradeHeight", getLightdInfo.UpgradeHeight)
	}

	if sleepCount != 1 || sleepDuration != 15*time.Second {
		t.Error("unexpected sleeps", sleepCount, sleepDuration)
	}
}

// TestGetLightdInfoNU8Mainnet verifies that GetLightdInfo reports Zakura 1.10.0's
// Mainnet NU8 activation height (3,685,000, branch ID 42e13092) while pending
// and switches ConsensusBranchId to 42e13092 once active.
func TestGetLightdInfoNU8Mainnet(t *testing.T) {
	testT = t
	defer resetGlobals()
	Time.Now = time.Now

	for _, tc := range []struct {
		name           string
		blocks         int
		nu8Status      string
		chaintip       string
		wantUpgrade    string
		wantUpgradeHgt uint64
		wantBranchID   string
	}{
		{
			name:           "pending_mainnet_nu8",
			blocks:         3_600_000,
			nu8Status:      "pending",
			chaintip:       "77190ad9",
			wantUpgrade:    "NU8",
			wantUpgradeHgt: 3_685_000,
			wantBranchID:   "77190ad9",
		},
		{
			name:           "active_mainnet_nu8",
			blocks:         3_685_000,
			nu8Status:      "active",
			chaintip:       "42e13092",
			wantUpgrade:    "",
			wantUpgradeHgt: 0,
			wantBranchID:   "42e13092",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			RawRequest = func(_ context.Context, method string, _ []json.RawMessage) (json.RawMessage, error) {
				switch method {
				case "getinfo":
					return json.Marshal(ZcashdRpcReplyGetinfo{
						Build:      "v1.10.0",
						Subversion: "/Zakura:1.10.0/",
					})
				case "getblockchaininfo":
					return json.Marshal(ZcashdRpcReplyGetblockchaininfo{
						Chain:           "main",
						Blocks:          tc.blocks,
						EstimatedHeight: tc.blocks,
						Consensus: ConsensusInfo{
							Chaintip:  tc.chaintip,
							Nextblock: tc.chaintip,
						},
						Upgrades: map[string]Upgradeinfo{
							"76b809bb": {Name: "Sapling", ActivationHeight: 419_200, Status: "active"},
							"77190ad9": {Name: "NU7", ActivationHeight: 3_543_405, Status: "active"},
							"42e13092": {Name: "NU8", ActivationHeight: 3_685_000, Status: tc.nu8Status},
						},
					})
				}
				t.Fatalf("unexpected RPC method %q", method)
				return nil, nil
			}
			info, err := GetLightdInfo()
			if err != nil {
				t.Fatalf("GetLightdInfo: %v", err)
			}
			if info.ChainName != "main" {
				t.Errorf("ChainName = %q, want main", info.ChainName)
			}
			if info.UpgradeName != tc.wantUpgrade || info.UpgradeHeight != tc.wantUpgradeHgt {
				t.Errorf("Upgrade = (%q, %d), want (%q, %d)",
					info.UpgradeName, info.UpgradeHeight, tc.wantUpgrade, tc.wantUpgradeHgt)
			}
			if info.ConsensusBranchId != tc.wantBranchID {
				t.Errorf("ConsensusBranchId = %q, want %q", info.ConsensusBranchId, tc.wantBranchID)
			}
		})
	}
}

// genesisStub answers GetLightdInfo's RPCs like a node on chain whose genesis
// block hash is genesis. It counts the genesis queries in queries.
func genesisStub(chain, genesis string, queries *int) func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
	return func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getinfo":
			return json.Marshal(ZcashdRpcReplyGetinfo{})
		case "getblockchaininfo":
			return json.Marshal(ZcashdRpcReplyGetblockchaininfo{Chain: chain})
		case "getblockhash":
			*queries++
			if len(params) != 1 || string(params[0]) != "0" {
				testT.Fatal("getblockhash must ask for height 0, got", params)
			}
			if genesis == "" {
				return nil, &btcjson.RPCError{Code: -8, Message: "Block height out of range"}
			}
			return json.Marshal(genesis)
		}
		testT.Fatal("unexpected RPC method", method)
		return nil, nil
	}
}

// Zebra and Zakura report Regtest as "test", like Testnet. GetLightdInfo tells
// the two apart by the genesis block, so a Regtest wallet sees "regtest". The
// node has no PQ address support here: the name must not depend on it.
func TestGetLightdInfoNamesRegtestByGenesis(t *testing.T) {
	testT = t
	defer resetGlobals()
	defer func() { DarksideEnabled = false }()
	const testnetGenesisHash = "05a60a92d99d85997cce3b87616c089f6124d7342af37106edc76126334a2c38"
	for _, tc := range []struct {
		name, chain, genesis string
		darkside             bool
		want                 string
		wantQueries          int
	}{
		{"mainnet", "main", "", false, "main", 0},
		{"testnet", "test", testnetGenesisHash, false, "test", 1},
		{"zebra or zakura regtest", "test", regtestGenesisHash, false, "regtest", 1},
		{"zcashd regtest", "regtest", "", false, "regtest", 0},
		// The darkside test driver sets the name, and darkside has no genesis.
		{"darkside", "test", "", true, "test", 0},
	} {
		Time.Now = time.Now
		DarksideEnabled = tc.darkside
		queries := 0
		RawRequest = genesisStub(tc.chain, tc.genesis, &queries)
		info, err := GetLightdInfo()
		if err != nil {
			t.Fatalf("%s: GetLightdInfo failed: %v", tc.name, err)
		}
		if info.ChainName != tc.want || queries != tc.wantQueries {
			t.Errorf("%s: ChainName = %q after %d genesis queries, want %q after %d",
				tc.name, info.ChainName, queries, tc.want, tc.wantQueries)
		}
	}
}

// A "test" node that does not return its genesis block hash fails
// GetLightdInfo, as a failed getblockchaininfo does, instead of reporting a
// name that may be wrong.
func TestGetLightdInfoFailsWithoutGenesis(t *testing.T) {
	testT = t
	defer resetGlobals()
	Time.Now = time.Now
	queries := 0
	RawRequest = genesisStub("test", "", &queries)
	if info, err := GetLightdInfo(); err == nil {
		t.Fatalf("GetLightdInfo = %v, want the getblockhash error", info)
	}
	if queries != 1 {
		t.Errorf("%d genesis queries, want 1", queries)
	}
}

// ------------------------------------------ BlockIngestor()

func checkSleepMethod(count int, duration time.Duration, expected string, method string) {
	if sleepCount != count {
		testT.Fatal("unexpected sleep count")
	}
	if sleepDuration != duration*time.Second {
		testT.Fatal("unexpected sleep duration")
	}
	if method != expected {
		testT.Error("unexpected method")
	}
}

// There are four test blocks, 0..3
// To make the tests easier to understand, we fake out the hash of the block at height X
// by just prepending "0000" to X in string form. For example, the "hash" of block 380640
// is "0000380640". It may be better to make the (fake) hashes 32 bytes (64 characters),
// and that may be required in the future, but for now this works okay.
func blockIngestorStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	var arg string
	if len(params) > 1 {
		err := json.Unmarshal(params[0], &arg)
		if err != nil {
			testT.Fatal("could not unmarshal", method, "arg:", params[0])
		}
	}
	step++
	// request the first two blocks very quickly (syncing),
	// then next block isn't yet available
	switch step {
	case 1:
		checkSleepMethod(0, 0, "getbestblockhash", method)
		// This hash doesn't matter, won't match anything
		r, _ := json.Marshal(strings.Repeat("01", 32))
		return r, nil
	case 2:
		checkSleepMethod(0, 0, "getblock", method)
		if arg != "380640" {
			testT.Fatal("incorrect height requested")
		}
		// height 380640
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid40 + "\"}"), nil
	case 3:
		checkSleepMethod(0, 0, "getblock", method)
		if arg != testBlockid40 {
			testT.Fatal("incorrect hash requested")
		}
		return blocks[0], nil
	case 4:
		checkSleepMethod(0, 0, "getbestblockhash", method)
		// This hash doesn't matter, won't match anything
		r, _ := json.Marshal(strings.Repeat("01", 32))
		return r, nil
	case 5:
		checkSleepMethod(0, 0, "getblock", method)
		if arg != "380641" {
			testT.Fatal("incorrect height requested")
		}
		// height 380641
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid41 + "\"}"), nil
	case 6:
		checkSleepMethod(0, 0, "getblock", method)
		if arg != testBlockid41 {
			testT.Fatal("incorrect hash requested")
		}
		return blocks[1], nil
	case 7:
		// Return the expected block hash, so we're synced, should
		// then sleep for 2 seconds, then another getbestblockhash
		checkSleepMethod(0, 0, "getbestblockhash", method)
		r, _ := json.Marshal(displayHash(testcache.GetLatestHash()))
		return r, nil
	case 8:
		// Simulate still no new block, still synced, should
		// sleep for 2 seconds, then another getbestblockhash
		checkSleepMethod(1, 2, "getbestblockhash", method)
		r, _ := json.Marshal(displayHash(testcache.GetLatestHash()))
		return r, nil
	case 9:
		// Simulate new block (any non-matching hash will do)
		checkSleepMethod(2, 4, "getbestblockhash", method)
		r, _ := json.Marshal(strings.Repeat("ab", 32))
		return r, nil
	case 10:
		checkSleepMethod(2, 4, "getblock", method)
		if arg != "380642" {
			testT.Fatal("incorrect height requested")
		}
		// height 380642
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid42 + "\"}"), nil
	case 11:
		checkSleepMethod(2, 4, "getblock", method)
		if arg != testBlockid42 {
			testT.Fatal("incorrect hash requested")
		}
		return blocks[2], nil
	case 12:
		// Simulate still no new block, still synced, should
		// sleep for 2 seconds, then another getbestblockhash
		checkSleepMethod(2, 4, "getbestblockhash", method)
		r, _ := json.Marshal(displayHash(testcache.GetLatestHash()))
		return r, nil
	case 13:
		// There are 3 blocks in the cache (380640-642), so let's
		// simulate a 1-block reorg, new version (replacement) of 380642
		checkSleepMethod(3, 6, "getbestblockhash", method)
		// hash doesn't matter, just something that doesn't match
		r, _ := json.Marshal(strings.Repeat("45", 32))
		return r, nil
	case 14:
		// It thinks there may simply be a new block, but we'll say
		// there is no block at this height (380642 was replaced).
		checkSleepMethod(3, 6, "getblock", method)
		if arg != "380643" {
			testT.Fatal("incorrect height requested")
		}
		return nil, errors.New("-8: Block height out of range")
	case 15:
		// It will re-ask the best hash (let's make no change)
		checkSleepMethod(3, 6, "getbestblockhash", method)
		// hash doesn't matter, just something that doesn't match
		r, _ := json.Marshal(strings.Repeat("45", 32))
		return r, nil
	case 16:
		// It should have backed up one block
		checkSleepMethod(3, 6, "getblock", method)
		if arg != "380642" {
			testT.Fatal("incorrect height requested")
		}
		// height 380642
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid42 + "\"}"), nil
	case 17:
		checkSleepMethod(3, 6, "getblock", method)
		if arg != testBlockid42 {
			testT.Fatal("incorrect height requested")
		}
		return blocks[2], nil
	case 18:
		// We're back to the same state as case 9, and this time
		// we'll make it back up 2 blocks (rather than one)
		checkSleepMethod(3, 6, "getbestblockhash", method)
		// hash doesn't matter, just something that doesn't match
		r, _ := json.Marshal(strings.Repeat("56", 32))
		return r, nil
	case 19:
		// It thinks there may simply be a new block, but we'll say
		// there is no block at this height (380642 was replaced).
		checkSleepMethod(3, 6, "getblock", method)
		if arg != "380643" {
			testT.Fatal("incorrect height requested")
		}
		return nil, errors.New("-8: Block height out of range")
	case 20:
		checkSleepMethod(3, 6, "getbestblockhash", method)
		// hash doesn't matter, just something that doesn't match
		r, _ := json.Marshal(strings.Repeat("56", 32))
		return r, nil
	case 21:
		// Like case 13, it should have backed up one block, but
		// this time we'll make it back up one more
		checkSleepMethod(3, 6, "getblock", method)
		if arg != "380642" {
			testT.Fatal("incorrect height requested")
		}
		return nil, errors.New("-8: Block height out of range")
	case 22:
		checkSleepMethod(3, 6, "getbestblockhash", method)
		// hash doesn't matter, just something that doesn't match
		r, _ := json.Marshal(strings.Repeat("56", 32))
		return r, nil
	case 23:
		// It should have backed up one more
		checkSleepMethod(3, 6, "getblock", method)
		if arg != "380641" {
			testT.Fatal("incorrect height requested")
		}
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid41 + "\"}"), nil
	case 24:
		checkSleepMethod(3, 6, "getblock", method)
		if arg != testBlockid41 {
			testT.Fatal("incorrect height requested")
		}
		return blocks[1], nil
	}
	testT.Error("blockIngestorStub called too many times")
	return nil, nil
}

// blockIngestorRetryStub fails getbestblockhash twice (as a node returning
// HTTP 429 under load would), then reports the tip lightwalletd already has.
func blockIngestorRetryStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	step++
	if method != "getbestblockhash" {
		testT.Fatal("unexpected method", method)
	}
	switch step {
	case 1:
		checkSleepMethod(0, 0, "getbestblockhash", method)
		return nil, errors.New("status code: 429, response: \"Too many connections. Please try again later.\"")
	case 2:
		checkSleepMethod(1, 1, "getbestblockhash", method)
		return nil, errors.New("status code: 429, response: \"Too many connections. Please try again later.\"")
	case 3:
		checkSleepMethod(2, 3, "getbestblockhash", method)
		// Matches the (empty) cache's latest hash, so the ingestor considers itself synced.
		r, _ := json.Marshal(hash32.Encode(hash32.Reverse(testcache.GetLatestHash())))
		return r, nil
	}
	testT.Error("blockIngestorRetryStub called too many times")
	return nil, nil
}

func TestBlockIngestorRetriesGetbestblockhash(t *testing.T) {
	testT = t
	RawRequest = blockIngestorRetryStub
	defer resetGlobals()
	Time.Sleep = sleepStub
	Time.Now = nowStub
	os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, -1)
	bestBlockHashLastSuccess.Set(0)
	// Must not exit (Log.Fatal) on the failures; three iterations then return.
	BlockIngestor(testcache, 3)
	if step != 3 {
		t.Error("unexpected final step", step)
	}
	// 1s + 2s backoff, then the 2s synced wait.
	if sleepCount != 3 || sleepDuration != 5*time.Second {
		t.Error("unexpected sleeps", sleepCount, sleepDuration)
	}
	// Set only by the successful call, made after the 1s + 2s backoff.
	var m dto.Metric
	if err := bestBlockHashLastSuccess.Write(&m); err != nil {
		t.Fatal(err)
	}
	if got, expected := m.GetGauge().GetValue(), float64(time.Time{}.Add(3*time.Second).Unix()); got != expected {
		t.Error("unexpected last success timestamp", got, expected)
	}
	os.RemoveAll(unitTestPath)
}

func TestBestBlockHashRetryDelay(t *testing.T) {
	// These are the expected delays on each retry
	expectedList := []time.Duration{1, 1, 2, 4, 8, 16, 30, 30}
	for failures, expected := range expectedList {
		expected *= time.Second
		if got := bestBlockHashRetryDelay(failures); got != expected {
			t.Errorf("bestBlockHashRetryDelay(%d) = %v, expected %v", failures, got, expected)
		}
	}
	// A large failure count must not overflow the shift.
	if got := bestBlockHashRetryDelay(100); got != 30*time.Second {
		t.Errorf("bestBlockHashRetryDelay(100) = %v, expected 30s", got)
	}
}

func TestBestBlockHashLogLevel(t *testing.T) {
	for _, tc := range []struct {
		failingFor time.Duration
		expected   logrus.Level
	}{
		{0, logrus.WarnLevel},
		{bestBlockHashErrorAfter - time.Second, logrus.WarnLevel},
		{bestBlockHashErrorAfter, logrus.ErrorLevel},
		{time.Hour, logrus.ErrorLevel},
	} {
		if got := bestBlockHashLogLevel(tc.failingFor); got != tc.expected {
			t.Errorf("bestBlockHashLogLevel(%v) = %v, expected %v", tc.failingFor, got, tc.expected)
		}
	}
}

func TestBlockIngestor(t *testing.T) {
	testT = t
	RawRequest = blockIngestorStub
	defer resetGlobals()
	Time.Sleep = sleepStub
	Time.Now = nowStub
	os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, -1)
	BlockIngestor(testcache, 11)
	if step != 24 {
		t.Error("unexpected final step", step)
	}
	os.RemoveAll(unitTestPath)
}

// ------------------------------------------ GetBlockRange()

// There are four test blocks, 0..3
// (probably don't need all these cases)
func getblockStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	if method != "getblock" {
		testT.Error("unexpected method")
	}
	var arg string
	err := json.Unmarshal(params[0], &arg)
	if err != nil {
		testT.Fatal("could not unmarshal height")
	}

	step++
	switch step {
	case 1:
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid40 + "\"}"), nil
	case 2:
		if arg != testBlockid40 {
			testT.Error("unexpected hash")
		}
		// Sunny-day
		return blocks[0], nil
	case 3:
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid41 + "\"}"), nil
	case 4:
		if arg != testBlockid41 {
			testT.Error("unexpected hash")
		}
		// Sunny-day
		return blocks[1], nil
	case 5:
		if arg != "380642" {
			testT.Error("unexpected height")
		}
		// Simulate that we're synced (caught up, latest block 380641).
		return nil, errors.New("-8: Block height out of range")
	}
	testT.Error("getblockStub called too many times")
	return nil, nil
}

func TestGetBlockRange(t *testing.T) {
	testT = t
	RawRequest = getblockStub
	defer resetGlobals()
	os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, 0)
	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)
	blockRange := &walletrpc.BlockRange{
		Start: &walletrpc.BlockID{Height: 380640},
		End:   &walletrpc.BlockID{Height: 380642},
	}
	go GetBlockRange(context.Background(), testcache, blockChan, errChan, blockRange)

	// read in block 380640
	select {
	case err := <-errChan:
		// this will also catch context.DeadlineExceeded from the timeout
		t.Fatal("unexpected error:", err)
	case cBlock := <-blockChan:
		if cBlock.Height != 380640 {
			t.Fatal("unexpected Height:", cBlock.Height)
		}
	}

	// read in block 380641
	select {
	case err := <-errChan:
		// this will also catch context.DeadlineExceeded from the timeout
		t.Fatal("unexpected error:", err)
	case cBlock := <-blockChan:
		if cBlock.Height != 380641 {
			t.Fatal("unexpected Height:", cBlock.Height)
		}
	}

	// try to read in block 380642, but this will fail (see case 5 above)
	select {
	case err := <-errChan:
		// this will also catch context.DeadlineExceeded from the timeout
		if !strings.Contains(err.Error(), "newer than the latest block") {
			t.Fatal("unexpected error:", err)
		}
	case <-blockChan:
		t.Fatal("reading height 380642 should have failed")
	}

	if step != 5 {
		t.Fatal("unexpected step:", step)
	}
	os.RemoveAll(unitTestPath)
}

// staleForkCache returns a cache holding a single height-380640 block from a
// fork that the backend has since reorged away from. Its hash is arbitrary;
// all that matters is that it differs from the hash of the real height-380640
// block, which is what the real height-380641 block (blocks[1], served by
// discontinuityStub below) names as its PrevHash.
//
// This is the state described in GHSA-m7j5-wvx3-qj6j: the background ingestor
// hasn't yet rewound the cache, so a range that spans the cache/backend
// boundary would mix two forks.
func staleForkCache(t *testing.T) *BlockCache {
	os.RemoveAll(unitTestPath)
	cache := NewBlockCache(unitTestPath, unitTestChain, 380640, 0)
	err := cache.Add(380640, &walletrpc.CompactBlock{
		Height:   380640,
		Hash:     bytes.Repeat([]byte{0xa1}, 32),
		PrevHash: bytes.Repeat([]byte{0xa0}, 32),
	})
	if err != nil {
		t.Fatal("cache.Add failed:", err)
	}
	return cache
}

// discontinuityStub serves only height 380641; height 380640 is satisfied from
// the cache, so it's never requested from the backend.
func discontinuityStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	if method != "getblock" {
		testT.Error("unexpected method")
	}
	var arg string
	if err := json.Unmarshal(params[0], &arg); err != nil {
		testT.Fatal("could not unmarshal height")
	}

	step++
	switch step {
	case 1:
		if arg != "380641" {
			testT.Error("unexpected height")
		}
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid41 + "\"}"), nil
	case 2:
		if arg != testBlockid41 {
			testT.Error("unexpected hash")
		}
		return blocks[1], nil
	}
	testT.Error("discontinuityStub called too many times")
	return nil, nil
}

// checkDiscontinuity requires that the next thing GetBlockRange produces is the
// discontinuity error, rather than another block.
func checkDiscontinuity(t *testing.T, blockChan <-chan *walletrpc.CompactBlock, errChan <-chan error) {
	t.Helper()
	select {
	case err := <-errChan:
		if status.Code(err) != codes.Aborted {
			t.Fatal("unexpected error code:", status.Code(err), err)
		}
		if !strings.Contains(err.Error(), "chain discontinuity") {
			t.Fatal("unexpected error:", err)
		}
	case cBlock := <-blockChan:
		t.Fatal("streamed a block that doesn't connect, height:", cBlock.Height)
	}
}

// A range that spans a stale cached block and the current backend block must
// fail rather than stream a chain that can't exist.
func TestGetBlockRangeDiscontinuity(t *testing.T) {
	testT = t
	RawRequest = discontinuityStub
	defer resetGlobals()
	testcache = staleForkCache(t)
	defer os.RemoveAll(unitTestPath)

	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)
	blockRange := &walletrpc.BlockRange{
		Start: &walletrpc.BlockID{Height: 380640},
		End:   &walletrpc.BlockID{Height: 380641},
	}
	go GetBlockRange(context.Background(), testcache, blockChan, errChan, blockRange)

	// The stale 380640 goes out before there's anything to compare it
	// against; the mismatch can only be detected once 380641 arrives.
	select {
	case err := <-errChan:
		t.Fatal("unexpected error:", err)
	case cBlock := <-blockChan:
		if cBlock.Height != 380640 {
			t.Fatal("unexpected Height:", cBlock.Height)
		}
	}

	// blocks[1].PrevHash is the real 380640 hash, not the stale one.
	checkDiscontinuity(t, blockChan, errChan)

	if step != 2 {
		t.Fatal("unexpected step:", step)
	}
}

// Same as TestGetBlockRangeDiscontinuity, but with start greater than end, so
// the blocks are compared in the other direction.
func TestGetBlockRangeDiscontinuityReverse(t *testing.T) {
	testT = t
	RawRequest = discontinuityStub
	defer resetGlobals()
	testcache = staleForkCache(t)
	defer os.RemoveAll(unitTestPath)

	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)
	blockRange := &walletrpc.BlockRange{
		Start: &walletrpc.BlockID{Height: 380641},
		End:   &walletrpc.BlockID{Height: 380640},
	}
	go GetBlockRange(context.Background(), testcache, blockChan, errChan, blockRange)

	// read in block 380641 (from the backend, the current fork)
	select {
	case err := <-errChan:
		t.Fatal("unexpected error:", err)
	case cBlock := <-blockChan:
		if cBlock.Height != 380641 {
			t.Fatal("unexpected Height:", cBlock.Height)
		}
	}

	// The stale cached 380640 isn't the block that 380641 descends from.
	checkDiscontinuity(t, blockChan, errChan)

	if step != 2 {
		t.Fatal("unexpected step:", step)
	}
}

// The same cache/backend split, but with a cached block that really is the
// parent of the backend's block: the range must stream normally. Without this,
// nothing covers the happy path across the cache/backend boundary, which is
// every wallet syncing at the cache tip.
func TestGetBlockRangeContiguousReverse(t *testing.T) {
	testT = t
	RawRequest = discontinuityStub
	defer resetGlobals()
	os.RemoveAll(unitTestPath)
	defer os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, 0)

	// Cache the real 380640, the block that the backend's 380641 descends from.
	block := parser.NewBlock()
	var blockHex string
	if err := json.Unmarshal(blocks[0], &blockHex); err != nil {
		t.Fatal("could not unmarshal test block:", err)
	}
	blockBytes, err := hex.DecodeString(blockHex)
	if err != nil {
		t.Fatal("could not decode test block:", err)
	}
	if _, err := block.ParseFromSlice(blockBytes); err != nil {
		t.Fatal("could not parse test block:", err)
	}
	if err := testcache.Add(380640, block.ToCompact()); err != nil {
		t.Fatal("cache.Add failed:", err)
	}

	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)
	blockRange := &walletrpc.BlockRange{
		Start: &walletrpc.BlockID{Height: 380641},
		End:   &walletrpc.BlockID{Height: 380640},
	}
	go GetBlockRange(context.Background(), testcache, blockChan, errChan, blockRange)

	for _, height := range []uint64{380641, 380640} {
		select {
		case err := <-errChan:
			t.Fatal("unexpected error:", err)
		case cBlock := <-blockChan:
			if cBlock.Height != height {
				t.Fatal("unexpected Height:", cBlock.Height)
			}
		}
	}
	if err := <-errChan; err != nil {
		t.Fatal("unexpected error:", err)
	}
}

func TestGetBlockRangeCancelsInFlightRPC(t *testing.T) {
	RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer resetGlobals()
	os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, 0)
	ctx, cancel := context.WithCancel(context.Background())
	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error, 1)
	blockRange := &walletrpc.BlockRange{
		Start: &walletrpc.BlockID{Height: 380640},
		End:   &walletrpc.BlockID{Height: 380640},
	}
	done := make(chan struct{})
	go func() {
		GetBlockRange(ctx, testcache, blockChan, errChan, blockRange)
		close(done)
	}()
	cancel()
	select {
	case <-time.After(2 * time.Second):
		t.Fatal("GetBlockRange did not exit after context cancellation")
	case <-done:
	}
	os.RemoveAll(unitTestPath)
}

// There are four test blocks, 0..3
func getblockStubReverse(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	var arg string
	err := json.Unmarshal(params[0], &arg)
	if err != nil {
		testT.Fatal("could not unmarshal arg")
	}

	step++
	switch step {
	case 1:
		if arg != "380642" {
			testT.Error("unexpected height")
		}
		// Sunny-day
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid42 + "\"}"), nil
	case 2:
		if arg != testBlockid42 {
			testT.Error("unexpected hash")
		}
		return blocks[2], nil
	case 3:
		if arg != "380641" {
			testT.Error("unexpected height")
		}
		// Sunny-day
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid41 + "\"}"), nil
	case 4:
		if arg != testBlockid41 {
			testT.Error("unexpected hash")
		}
		return blocks[1], nil
	case 5:
		if arg != "380640" {
			testT.Error("unexpected height")
		}
		// Sunny-day
		return []byte("{\"Tx\": [\"" + testTxid + "\"], \"Hash\": \"" + testBlockid40 + "\"}"), nil
	case 6:
		if arg != testBlockid40 {
			testT.Error("unexpected hash")
		}
		return blocks[0], nil
	}
	testT.Error("getblockStub called too many times")
	return nil, nil
}

func TestGetBlockRangeReverse(t *testing.T) {
	testT = t
	RawRequest = getblockStubReverse
	defer resetGlobals()
	os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, 0)
	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)

	// Request the blocks in reverse order by specifying start greater than end
	blockRange := &walletrpc.BlockRange{
		Start: &walletrpc.BlockID{Height: 380642},
		End:   &walletrpc.BlockID{Height: 380640},
	}
	go GetBlockRange(context.Background(), testcache, blockChan, errChan, blockRange)

	// read in block 380642
	select {
	case err := <-errChan:
		// this will also catch context.DeadlineExceeded from the timeout
		t.Fatal("unexpected error:", err)
	case cBlock := <-blockChan:
		if cBlock.Height != 380642 {
			t.Fatal("unexpected Height:", cBlock.Height)
		}
	}

	// read in block 380641
	select {
	case err := <-errChan:
		// this will also catch context.DeadlineExceeded from the timeout
		t.Fatal("unexpected error:", err)
	case cBlock := <-blockChan:
		if cBlock.Height != 380641 {
			t.Fatal("unexpected Height:", cBlock.Height)
		}
	}

	// read in block 380640
	select {
	case err := <-errChan:
		// this will also catch context.DeadlineExceeded from the timeout
		t.Fatal("unexpected error:", err)
	case cBlock := <-blockChan:
		if cBlock.Height != 380640 {
			t.Fatal("unexpected Height:", cBlock.Height)
		}
	}
	if step != 6 {
		t.Fatal("unexpected step:", step)
	}
	os.RemoveAll(unitTestPath)
}

func TestGenerateCerts(t *testing.T) {
	cert := GenerateCerts()
	if cert == nil {
		t.Fatal("GenerateCerts returned nil")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
		if err := leaf.VerifyHostname(host); err != nil {
			t.Errorf("generated certificate is invalid for %s: %v", host, err)
		}
	}
}

// ------------------------------------------ GetMempoolStream

// Note that in mocking zcashd's RPC replies here, we don't really need
// actual txids or transactions, or even strings with the correct format
// for those, except that a transaction must be a hex string.
func mempoolStub(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
	step++
	switch step {
	case 1:
		// This will be a getblockchaininfo request
		if method != "getblockchaininfo" {
			testT.Fatal("expecting blockchaininfo")
		}
		r, _ := json.Marshal(&ZcashdRpcReplyGetblockchaininfo{
			BestBlockHash: "010203",
			Blocks:        200,
		})
		return r, nil
	case 2:
		// No new block has arrived.
		if method != "getblockchaininfo" {
			testT.Fatal("expecting blockchaininfo")
		}
		r, _ := json.Marshal(&ZcashdRpcReplyGetblockchaininfo{
			BestBlockHash: "010203",
			Blocks:        200,
		})
		return r, nil
	case 3:
		// Expect a getrawmempool next.
		if method != "getrawmempool" {
			testT.Fatal("expecting getrawmempool")
		}
		// In reality, this would be a hex txid
		r, _ := json.Marshal([]string{
			"mempooltxid-1",
		})
		return r, nil
	case 4:
		// Next, it should ask for this transaction (non-verbose).
		if method != "getrawtransaction" {
			testT.Fatal("expecting getrawtransaction")
		}
		var txid string
		json.Unmarshal(params[0], &txid)
		if txid != "mempooltxid-1" {
			testT.Fatal("unexpected txid")
		}
		r, _ := json.Marshal(map[string]string{"hex": "aabb"})
		return r, nil
	case 5:
		// Simulate that still no new block has arrived ...
		if method != "getblockchaininfo" {
			testT.Fatal("expecting blockchaininfo")
		}
		r, _ := json.Marshal(&ZcashdRpcReplyGetblockchaininfo{
			BestBlockHash: "010203",
			Blocks:        200,
		})
		return r, nil
	case 6:
		// ... but there a second tx has arrived in the mempool
		if method != "getrawmempool" {
			testT.Fatal("expecting getrawmempool")
		}
		// In reality, this would be a hex txid
		r, _ := json.Marshal([]string{
			"mempooltxid-2",
			"mempooltxid-1"})
		return r, nil
	case 7:
		// The new mempool tx (and only that one) gets fetched
		if method != "getrawtransaction" {
			testT.Fatal("expecting getrawtransaction")
		}
		var txid string
		json.Unmarshal(params[0], &txid)
		if txid != "mempooltxid-2" {
			testT.Fatal("unexpected txid")
		}
		r, _ := json.Marshal(map[string]string{"hex": "ccdd"})
		return r, nil
	case 8:
		// A new block arrives, this will cause these two tx to be returned
		if method != "getblockchaininfo" {
			testT.Fatal("expecting blockchaininfo")
		}
		r, _ := json.Marshal(&ZcashdRpcReplyGetblockchaininfo{
			BestBlockHash: "d1d2d3",
			Blocks:        201,
		})
		return r, nil
	}
	testT.Fatal("ran out of cases")
	return nil, nil
}

func TestMempoolStream(t *testing.T) {
	testT = t
	RawRequest = mempoolStub
	defer resetGlobals()
	Time.Sleep = sleepStub
	Time.Now = nowStub
	Time.After = afterStub
	// In real life, wall time is not close to zero, simulate that.
	sleepDuration = 1000 * time.Second

	var replies []*walletrpc.RawTransaction
	// The first request after startup immediately returns an empty list.
	err := GetMempool(context.Background(), func(tx *walletrpc.RawTransaction) error {
		t.Fatal("send to client function called on initial GetMempool call")
		return nil
	})
	if err != nil {
		t.Errorf("GetMempool failed: %v", err)
	}

	// This should return two transactions.
	err = GetMempool(context.Background(), func(tx *walletrpc.RawTransaction) error {
		replies = append(replies, tx)
		return nil
	})
	if err != nil {
		t.Errorf("GetMempool failed: %v", err)
	}
	if len(replies) != 2 {
		t.Fatal("unexpected number of tx")
	}
	// The interface guarantees that the transactions will be returned
	// in the order they entered the mempool.
	if !bytes.Equal([]byte(replies[0].GetData()), []byte{0xaa, 0xbb}) {
		t.Fatal("unexpected tx contents")
	}
	if replies[0].GetHeight() != 0 {
		t.Fatal("unexpected tx height")
	}
	if !bytes.Equal([]byte(replies[1].GetData()), []byte{0xcc, 0xdd}) {
		t.Fatal("unexpected tx contents")
	}
	if replies[1].GetHeight() != 0 {
		t.Fatal("unexpected tx height")
	}

	// Time started at 1000 seconds (since 1970), and just over 4 seconds
	// should have elapsed. The units here are nanoseconds.
	if sleepDuration != 1004400000000 {
		t.Fatal("unexpected end time")
	}
	if step != 8 {
		t.Fatal("unexpected number of zebrad RPCs")
	}
}

func TestZcashdRpcReplyUnmarshalling(t *testing.T) {
	var txinfo0 ZcashdRpcReplyGetrawtransaction
	err0 := json.Unmarshal([]byte("{\"hex\": \"deadbeef\", \"height\": 123456}"), &txinfo0)
	if err0 != nil {
		t.Fatal("Failed to unmarshal tx with known height.")
	}
	if txinfo0.Height != 123456 {
		t.Errorf("Unmarshalled incorrect height: got: %d, want: 123456.", txinfo0.Height)
	}

	var txinfo1 ZcashdRpcReplyGetrawtransaction
	err1 := json.Unmarshal([]byte("{\"hex\": \"deadbeef\", \"height\": -1}"), &txinfo1)
	if err1 != nil {
		t.Fatal("failed to unmarshal tx not in main chain")
	}
	if txinfo1.Height != -1 {
		t.Errorf("Unmarshalled incorrect height: got: %d, want: -1.", txinfo1.Height)
	}

	var txinfo2 ZcashdRpcReplyGetrawtransaction
	err2 := json.Unmarshal([]byte("{\"hex\": \"deadbeef\"}"), &txinfo2)
	if err2 != nil {
		t.Fatal("failed to unmarshal reply lacking height data")
	}
	if txinfo2.Height != 0 {
		t.Errorf("Unmarshalled incorrect height: got: %d, want: 0.", txinfo2.Height)
	}
}

func TestParseRawTransaction(t *testing.T) {
	rt0, err0 := ParseRawTransaction([]byte("{\"hex\": \"deadbeef\", \"height\": 123456}"))
	if err0 != nil {
		t.Fatal("Failed to parse raw transaction response with known height.")
	}
	if rt0.Height != 123456 {
		t.Errorf("Unmarshalled incorrect height: got: %d, expected: 123456.", rt0.Height)
	}

	rt1, err1 := ParseRawTransaction([]byte("{\"hex\": \"deadbeef\", \"height\": -1}"))
	if err1 != nil {
		t.Fatal("Failed to parse raw transaction response for a known tx not in the main chain.")
	}
	// We expect the int64 value `-1` to have been reinterpreted as a uint64 value in order
	// to be representable as a uint64 in `RawTransaction`. The conversion from the twos-complement
	// signed representation should map `-1` to `math.MaxUint64`.
	if rt1.Height != math.MaxUint64 {
		t.Errorf("Unmarshalled incorrect height: got: %d, want: 0x%X.", rt1.Height, uint64(math.MaxUint64))
	}

	rt2, err2 := ParseRawTransaction([]byte("{\"hex\": \"deadbeef\"}"))
	if err2 != nil {
		t.Fatal("Failed to parse raw transaction response for a tx in the mempool.")
	}
	if rt2.Height != 0 {
		t.Errorf("Unmarshalled incorrect height: got: %d, expected: 0.", rt2.Height)
	}
}

// TestMempoolStreamCancelOnEmptyMempool is the regression test for the fix in
// this PR. Without the fix, GetMempool on an empty mempool with stable tip
// hash never observes ctx.Done because sendToClient is never invoked and the
// 200ms Time.Sleep is non-cancellable. With the fix, the cancel-aware select
// at the bottom of the loop returns promptly with ctx.Err().
func TestMempoolStreamCancelOnEmptyMempool(t *testing.T) {
	// Stub RawRequest to return a stable empty-mempool / stable-tip world,
	// so the loop parks at the cancel-aware sleep with no work and no tip
	// change to break out.
	RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		switch method {
		case "getblockchaininfo":
			r, _ := json.Marshal(&ZcashdRpcReplyGetblockchaininfo{
				BestBlockHash: "stable-hash",
				Blocks:        100,
			})
			return r, nil
		case "getrawmempool":
			return json.RawMessage("[]"), nil
		}
		return nil, errors.New("unexpected RPC: " + method)
	}
	defer resetGlobals()
	// Real time for the cancel-aware sleep so ctx.Done has a real race with
	// the 200ms timer. afterStub would fire instantly and the test would not
	// exercise the cancel path deterministically.
	Time.After = time.After
	Time.Sleep = sleepStub
	Time.Now = time.Now

	// Pre-populate the package-global tip cache so the first refresh matches
	// the stubbed tip and does NOT trigger the tip-changed branch (which
	// would break out of the loop immediately).
	g_lastBlockChainInfo = &ZcashdRpcReplyGetblockchaininfo{BestBlockHash: "stable-hash"}
	g_lastTime = time.Time{}
	g_txidSeen = map[txid]struct{}{}
	g_txList = []*walletrpc.RawTransaction{}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- GetMempool(ctx, func(tx *walletrpc.RawTransaction) error {
			t.Error("sendToClient must not be invoked on empty mempool")
			return nil
		})
	}()

	// Let the loop reach the cancel-aware select.
	time.Sleep(100 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("GetMempool did not return within 2s of cancel; the cancel-aware select is not effective")
	}
}

func TestFilterTxPoolIronwood(t *testing.T) {
	tx := &walletrpc.CompactTx{
		Index: 7,
		Txid:  []byte{1, 2, 3},
		Actions: []*walletrpc.CompactOrchardAction{
			{Nullifier: []byte{4}},
		},
		IronwoodActions: []*walletrpc.CompactOrchardAction{
			{Nullifier: []byte{5}},
		},
	}

	orchardOnly := FilterTxPool(tx, []walletrpc.PoolType{walletrpc.PoolType_ORCHARD})
	if orchardOnly == nil || len(orchardOnly.Actions) != 1 || len(orchardOnly.IronwoodActions) != 0 {
		t.Fatal("orchard-only filter returned unexpected actions")
	}

	ironwoodOnly := FilterTxPool(tx, []walletrpc.PoolType{walletrpc.PoolType_IRONWOOD})
	if ironwoodOnly == nil || len(ironwoodOnly.Actions) != 0 || len(ironwoodOnly.IronwoodActions) != 1 {
		t.Fatal("ironwood-only filter returned unexpected actions")
	}

	defaultFiltered := filterBlockPool([]*walletrpc.CompactTx{tx}, nil)
	if len(defaultFiltered) != 1 || len(defaultFiltered[0].IronwoodActions) != 1 {
		t.Fatal("default shielded filter should keep ironwood actions")
	}
}

func TestFilterTxPoolPQTransparent(t *testing.T) {
	tx := &walletrpc.CompactTx{
		Index:   3,
		Txid:    []byte{1, 2, 3},
		Vin:     []*walletrpc.CompactTxIn{{PrevoutTxid: []byte{4}, PrevoutIndex: 0}},
		Vout:    []*walletrpc.TxOut{{Value: 5}},
		Actions: []*walletrpc.CompactOrchardAction{{Nullifier: []byte{6}}},
		PqVin:   []*walletrpc.CompactTxIn{{PrevoutTxid: []byte{7}, PrevoutIndex: 1}},
		PqVout:  []*walletrpc.CompactPqTxOut{{Index: 1, Value: 8, Scheme: 1, Commitment: []byte{9}}},
	}
	pq := FilterTxPool(tx, []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT})
	if pq == nil || len(pq.PqVin) != 1 || len(pq.PqVout) != 1 ||
		len(pq.Vin) != 0 || len(pq.Vout) != 0 || len(pq.Actions) != 0 {
		t.Fatalf("PQ_TRANSPARENT must select pqVin and pqVout only: %v", pq)
	}
	transparent := FilterTxPool(tx, []walletrpc.PoolType{walletrpc.PoolType_TRANSPARENT})
	if transparent == nil || len(transparent.Vin) != 1 || len(transparent.Vout) != 1 ||
		len(transparent.PqVin) != 0 || len(transparent.PqVout) != 0 {
		t.Fatalf("TRANSPARENT must not select PQ data: %v", transparent)
	}
	shielded := filterBlockPool([]*walletrpc.CompactTx{tx}, nil)
	if len(shielded) != 1 || len(shielded[0].PqVin) != 0 || len(shielded[0].PqVout) != 0 {
		t.Fatalf("the default filter must not select PQ data: %v", shielded)
	}

	// A transaction with only a PQ output is returned for PQ_TRANSPARENT
	// and dropped for any other pool.
	receive := &walletrpc.CompactTx{Index: 1, PqVout: tx.PqVout}
	if FilterTxPool(receive, []walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT}) == nil {
		t.Fatal("a PQ receive was dropped")
	}
	if got := FilterTxPool(receive, []walletrpc.PoolType{
		walletrpc.PoolType_TRANSPARENT, walletrpc.PoolType_SAPLING,
	}); got != nil {
		t.Fatalf("a PQ-only transaction was returned without PQ_TRANSPARENT: %v", got)
	}

	// PQ_TRANSPARENT is a known pool type, so canonicalization keeps it
	// apart from unknown values.
	if got := CanonicalPoolTypes([]walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT, 99, 100}); !slices.Equal(got,
		[]walletrpc.PoolType{walletrpc.PoolType_PQ_TRANSPARENT, 99}) {
		t.Fatalf("canonical pool types %v", got)
	}
}

func TestCanonicalPoolTypes(t *testing.T) {
	S, O := walletrpc.PoolType_SAPLING, walletrpc.PoolType_ORCHARD
	invalid := walletrpc.PoolType_POOL_TYPE_INVALID
	many := make([]walletrpc.PoolType, 1_000_000)
	for i := range many {
		many[i] = S
	}
	manyUnknown := make([]walletrpc.PoolType, 1_000_000)
	for i := range manyUnknown {
		manyUnknown[i] = walletrpc.PoolType(100 + i)
	}
	for _, tc := range []struct {
		name     string
		in       []walletrpc.PoolType
		expected []walletrpc.PoolType
	}{
		{"empty stays empty", nil, []walletrpc.PoolType{}},
		{"repeats removed", []walletrpc.PoolType{S, S, O, S}, []walletrpc.PoolType{S, O}},
		{"invalid kept", []walletrpc.PoolType{invalid, S, invalid}, []walletrpc.PoolType{invalid, S}},
		{"unknown kept", []walletrpc.PoolType{99}, []walletrpc.PoolType{99}},
		{"unknowns collapse", []walletrpc.PoolType{99, 100, S, 101}, []walletrpc.PoolType{99, S}},
		{"a million repeats", many, []walletrpc.PoolType{S}},
		{"a million distinct unknowns", manyUnknown, []walletrpc.PoolType{100}},
	} {
		if got := CanonicalPoolTypes(tc.in); !slices.Equal(got, tc.expected) {
			t.Errorf("%s: got %v, expected %v", tc.name, got, tc.expected)
		}
	}
}

// Canonicalizing must not change which parts of a transaction are returned.
func TestCanonicalPoolTypesKeepsFiltering(t *testing.T) {
	tx := &walletrpc.CompactTx{
		Vout:            []*walletrpc.TxOut{{Value: 1}},
		Outputs:         []*walletrpc.CompactSaplingOutput{{}},
		Actions:         []*walletrpc.CompactOrchardAction{{}},
		IronwoodActions: []*walletrpc.CompactOrchardAction{{}},
	}
	shape := func(vtx []*walletrpc.CompactTx) string {
		if len(vtx) == 0 {
			return "none"
		}
		x := vtx[0]
		return fmt.Sprint(len(x.Vout), len(x.Outputs), len(x.Actions), len(x.IronwoodActions))
	}
	for _, in := range [][]walletrpc.PoolType{
		nil,
		{walletrpc.PoolType_SAPLING, walletrpc.PoolType_SAPLING},
		{walletrpc.PoolType_TRANSPARENT, walletrpc.PoolType_IRONWOOD, walletrpc.PoolType_TRANSPARENT},
		{99},
		{99, walletrpc.PoolType_ORCHARD, 100},
	} {
		before := shape(filterBlockPool([]*walletrpc.CompactTx{tx}, in))
		after := shape(filterBlockPool([]*walletrpc.CompactTx{tx}, CanonicalPoolTypes(in)))
		if before != after {
			t.Errorf("pool types %v: filtering changed from %s to %s", in, before, after)
		}
	}
}

func TestGetBlockRangeCanonicalizesPoolTypes(t *testing.T) {
	testT = t
	RawRequest = getblockStub
	defer resetGlobals()
	os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, 0)
	defer os.RemoveAll(unitTestPath)
	poolTypes := make([]walletrpc.PoolType, 100_000)
	for i := range poolTypes {
		poolTypes[i] = walletrpc.PoolType_SAPLING
	}
	span := &walletrpc.BlockRange{
		Start:     &walletrpc.BlockID{Height: 380640},
		End:       &walletrpc.BlockID{Height: 380640},
		PoolTypes: poolTypes,
	}
	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)
	go GetBlockRange(context.Background(), testcache, blockChan, errChan, span)
	<-blockChan
	if err := <-errChan; err != nil {
		t.Fatal(err)
	}
	if len(span.PoolTypes) != 1 {
		t.Fatalf("GetBlockRange filtered against %d pool types, expected 1", len(span.PoolTypes))
	}
}

// A bad getbestblockhash reply is retried like a failed call, not fatal.
func TestBlockIngestorRetriesBadGetbestblockhashReply(t *testing.T) {
	testT = t
	RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		step++
		switch step {
		case 1:
			checkSleepMethod(0, 0, "getbestblockhash", method)
			return json.RawMessage("123"), nil
		case 2:
			checkSleepMethod(1, 1, "getbestblockhash", method)
			return json.RawMessage(`"abcd"`), nil
		case 3:
			checkSleepMethod(2, 3, "getbestblockhash", method)
			r, _ := json.Marshal(hash32.Encode(hash32.Reverse(testcache.GetLatestHash())))
			return r, nil
		}
		testT.Error("called too many times")
		return nil, nil
	}
	defer resetGlobals()
	Time.Sleep = sleepStub
	Time.Now = nowStub
	os.RemoveAll(unitTestPath)
	testcache = NewBlockCache(unitTestPath, unitTestChain, 380640, -1)
	BlockIngestor(testcache, 3)
	if step != 3 {
		t.Error("unexpected final step", step)
	}
	os.RemoveAll(unitTestPath)
}

func TestGetBlockFromRPCRejectsBadVerboseReply(t *testing.T) {
	for _, tc := range []struct {
		name    string
		verbose string
	}{
		{"not JSON", "{"},
		{"too few txids", `{"Tx": [], "Hash": "` + testBlockid40 + `"}`},
		{"too many txids", `{"Tx": ["` + testTxid + `", "` + testTxid + `", "` + testTxid + `", "` + testTxid + `", "` + testTxid + `"], "Hash": "` + testBlockid40 + `"}`},
	} {
		calls := 0
		RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			calls++
			if calls == 1 {
				return json.RawMessage(tc.verbose), nil
			}
			return blocks[0], nil
		}
		if _, err := getBlockFromRPC(context.Background(), 380640); err == nil {
			t.Errorf("%s: no error", tc.name)
		}
	}
	resetGlobals()
}
