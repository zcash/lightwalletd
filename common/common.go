// Copyright (c) 2019-2020 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package common

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/sirupsen/logrus"
	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// 'make build' will overwrite this string with the output of git-describe (tag)
var (
	Version         = "v0.0.0.0-dev"
	GitCommit       = ""
	Branch          = ""
	BuildDate       = ""
	BuildUser       = ""
	NodeName        = "zebrad"
	DonationAddress = ""
)

// LightwalletProtocolVersion is the version of
// https://github.com/zcash/lightwallet-protocol that this server implements,
// reported to clients in LightdInfo.
//
// It describes the protocol served, not the build, so unlike the variables
// above it is a constant and is not overwritten by 'make build'. Clients rely
// on it to decide whether they may request non-default `poolTypes` (that field
// and this one were added together, in protocol v0.4.0), so it must be updated
// in lockstep with the lightwallet-protocol subtree under
// lightwallet-protocol/ - and only once the server actually serves everything
// the named version specifies.
const LightwalletProtocolVersion = "v0.7.0"

type Options struct {
	GRPCBindAddr             string `json:"grpc_bind_address,omitempty"`
	GRPCLogging              bool   `json:"grpc_logging_insecure,omitempty"`
	GRPCMaxConcurrentStreams uint64 `json:"grpc_max_concurrent_streams,omitempty"`
	MaxConcurrentBlockRange  uint64 `json:"max_concurrent_blockrange,omitempty"`
	ClientStreamIdleTimeout  uint64 `json:"client_stream_idle_timeout,omitempty"`
	MaxConcurrentSendTxMiB   uint64 `json:"max_concurrent_sendtx_mib,omitempty"`
	MaxConcurrentRecv        uint64 `json:"max_concurrent_recv,omitempty"`
	MaxStreamRPCs            uint64 `json:"max_concurrent_stream_rpcs,omitempty"`
	MaxStreamRPCsPerIP       uint64 `json:"max_concurrent_stream_rpcs_per_ip,omitempty"`
	HTTPBindAddr             string `json:"http_bind_address,omitempty"`
	TLSCertPath              string `json:"tls_cert_path,omitempty"`
	TLSKeyPath               string `json:"tls_cert_key,omitempty"`
	LogLevel                 uint64 `json:"log_level,omitempty"`
	LogFile                  string `json:"log_file,omitempty"`
	ZcashConfPath            string `json:"zcash_conf,omitempty"`
	RPCUser                  string `json:"rpcuser"`
	RPCPassword              string `json:"rpcpassword"`
	RPCHost                  string `json:"rpchost"`
	RPCPort                  string `json:"rpcport"`
	NoBackendCheck           bool   `json:"no_backend_check,omitempty"`
	NoTLSVeryInsecure        bool   `json:"no_tls_very_insecure,omitempty"`
	GenCertVeryInsecure      bool   `json:"gen_cert_very_insecure,omitempty"`
	Redownload               bool   `json:"redownload"`
	NoCache                  bool   `json:"nocache"`
	SyncFromHeight           int    `json:"sync_from_height"`
	DataDir                  string `json:"data_dir"`
	PingEnable               bool   `json:"ping_enable"`
	Darkside                 bool   `json:"darkside"`
	DarksideTimeout          uint64 `json:"darkside_timeout"`
}

// RawRequest points to the function to send an RPC request to zcashd;
// in production, it points to frontend.NewContextRawRequest();
// in unit tests it points to a function to mock RPCs to zcashd.
var RawRequest func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error)

// Time allows time-related functions to be mocked for testing,
// so that tests can be deterministic and so they don't require
// real time to elapse. In production, these point to the standard
// library `time` functions; in unit tests they point to mock
// functions (set by the specific test as required).
// More functions can be added later.
var Time struct {
	Sleep func(d time.Duration)
	Now   func() time.Time
	After func(d time.Duration) <-chan time.Time
}

// Log as a global variable simplifies logging
var Log *logrus.Entry

// The following are JSON zcashd rpc requests and replies.
type (
	// zcashd rpc "getblockchaininfo"
	Upgradeinfo struct {
		// unneeded fields can be omitted
		Name             string
		ActivationHeight int
		Status           string // "active"
	}
	ConsensusInfo struct { // consensus branch IDs
		Nextblock string // example: "e9ff75a6" (canopy)
		Chaintip  string // example: "e9ff75a6" (canopy)
	}
	ZcashdRpcReplyGetblockchaininfo struct {
		Chain           string
		Upgrades        map[string]Upgradeinfo
		Blocks          int
		BestBlockHash   string
		Consensus       ConsensusInfo
		EstimatedHeight int
	}

	// zcashd rpc "getinfo"
	// Note, this rpc should not be depended on in the future (being deprecated).
	ZcashdRpcReplyGetinfo struct {
		Build      string
		Subversion string
	}

	// zcashd rpc "getaddresstxids"
	ZcashdRpcRequestGetaddresstxids struct {
		Addresses []string `json:"addresses"`
		Start     uint64   `json:"start"`
		End       uint64   `json:"end,omitempty"`
	}

	// zcashd rpc "z_gettreestate"
	ZcashdRpcReplyGettreestate struct {
		Height  int
		Hash    string
		Time    uint32
		Sapling struct {
			Commitments struct {
				FinalState string
			}
			SkipHash string
		}
		Orchard struct {
			Commitments struct {
				FinalState string
			}
			SkipHash string
		}
		Ironwood struct {
			Commitments struct {
				FinalState string
			}
			SkipHash string
		}
	}

	// zcashd rpc "getrawtransaction txid 1" (1 means verbose), there are
	// many more fields but these are the only ones we current need.
	ZcashdRpcReplyGetrawtransaction struct {
		Hex    string
		Height int64
	}

	// zcashd rpc "getaddressbalance"
	ZcashdRpcRequestGetaddressbalance struct {
		Addresses []string `json:"addresses"`
	}
	ZcashdRpcReplyGetaddressbalance struct {
		Balance int64
	}

	// zcashd rpc "getaddressutxos"
	ZcashdRpcRequestGetaddressutxos struct {
		Addresses []string `json:"addresses"`
		// Optional; a backend that doesn't implement these ignores them.
		StartHeight uint64 `json:"startHeight,omitempty"`
		MaxEntries  uint32 `json:"maxEntries,omitempty"`
	}
	ZcashdRpcReplyGetaddressutxos struct {
		Address     string
		Txid        string
		OutputIndex int64
		Script      string
		Satoshis    uint64
		Height      int
	}

	// reply to getblock verbose=1 (json includes txid list)
	ZcashRpcReplyGetblock1 struct {
		Hash  string
		Tx    []string
		Trees struct {
			Sapling struct {
				Size uint32
			}
			Orchard struct {
				Size uint32
			}
			Ironwood struct {
				Size uint32
			}
		}
	}

	// reply to z_getsubtreesbyindex
	//
	// Each shielded transaction output of a particular shielded pool
	// type (Saping or Orchard) can be considered to have an index,
	// beginning with zero at the start of the chain (genesis block,
	// although there were no Sapling or Orchard transactions until
	// later). Each group of 2^16 (65536) of these is called a subtree.
	//
	// This data structure indicates the merkle root hash, and the
	// block height that the last output of this group falls on.
	// For example, Sapling output number 65535, which is the last
	// output in the first subtree, occurred somewhere within block
	// 558822. This height is returned by z_getsubtreesbyindex 0 1
	// (a request to return the subtree of the first group, and only
	// return one entry rather than all entries to the tip of the chain).
	//
	// Here is that example, except return (up to) 2 entries:
	//
	// $ zcash-cli z_getsubtreesbyindex sapling 0 2
	// {
	//  "pool": "sapling",
	//  "start_index": 0,
	//  "subtrees": [
	//    {
	//      "root": "754bb593ea42d231a7ddf367640f09bbf59dc00f2c1d2003cc340e0c016b5b13",
	//      "end_height": 558822
	//    },
	//    {
	//      "root": "03654c3eacbb9b93e122cf6d77b606eae29610f4f38a477985368197fd68e02d",
	//      "end_height": 670209
	//    }
	//   ]
	// }
	//
	Subtree struct {
		Root       string
		End_height int
	}

	ZcashdRpcReplyGetsubtreebyindex struct {
		Subtrees []Subtree
	}
)

// FirstRPC tests that we can successfully reach zcashd through the RPC
// interface. The specific RPC used here is not important.
func FirstRPC() {
	retryCount := 0
	for {
		_, err := GetBlockChainInfo()
		if err == nil {
			if retryCount > 0 {
				Log.Warn("getblockchaininfo RPC successful")
			}
			break
		}
		retryCount++
		if retryCount > 10 {
			Log.WithFields(logrus.Fields{
				"timeouts": retryCount,
			}).Fatal("unable to issue getblockchaininfo RPC call to zebrad or zcashd node")
		}
		Log.WithFields(logrus.Fields{
			"error": err.Error(),
			"retry": retryCount,
		}).Warn("error with getblockchaininfo rpc, retrying...")
		Time.Sleep(time.Duration(10+retryCount*5) * time.Second) // backoff
	}
}

func GetBlockChainInfo() (*ZcashdRpcReplyGetblockchaininfo, error) {
	return getBlockChainInfo(context.Background())
}

func getBlockChainInfo(ctx context.Context) (*ZcashdRpcReplyGetblockchaininfo, error) {
	result, rpcErr := RawRequest(ctx, "getblockchaininfo", []json.RawMessage{})
	if rpcErr != nil {
		return nil, rpcErr
	}
	var getblockchaininfoReply ZcashdRpcReplyGetblockchaininfo
	err := json.Unmarshal(result, &getblockchaininfoReply)
	if err != nil {
		return nil, err
	}
	return &getblockchaininfoReply, nil
}

// regtestGenesisHash is the hash of the Regtest genesis block, as getblockhash
// returns it. zcashd, Zebra and Zakura share this block.
const regtestGenesisHash = "029f11d80ef9765602235e1bc9727e3eb6ba20839319f761fee920d63401e327"

func GetLightdInfo() (*walletrpc.LightdInfo, error) {
	result, rpcErr := RawRequest(context.Background(), "getinfo", []json.RawMessage{})
	if rpcErr != nil {
		return nil, rpcErr
	}
	var getinfoReply ZcashdRpcReplyGetinfo
	err := json.Unmarshal(result, &getinfoReply)
	if err != nil {
		return nil, err
	}

	result, rpcErr = RawRequest(context.Background(), "getblockchaininfo", []json.RawMessage{})
	if rpcErr != nil {
		return nil, rpcErr
	}
	var getblockchaininfoReply ZcashdRpcReplyGetblockchaininfo
	err = json.Unmarshal(result, &getblockchaininfoReply)
	if err != nil {
		return nil, err
	}
	// If the sapling consensus branch doesn't exist, it must be regtest
	var saplingHeight int
	if saplingJSON, ok := getblockchaininfoReply.Upgrades["76b809bb"]; ok { // Sapling ID
		saplingHeight = saplingJSON.ActivationHeight
	}

	// Find the name and activation height of the next pending network upgrade,
	// or "" and 0 if there is no pending upgrade.
	var upgrade Upgradeinfo
	for _, u := range getblockchaininfoReply.Upgrades {
		if u.Status == "pending" && (upgrade.Status == "" || u.ActivationHeight < upgrade.ActivationHeight) {
			upgrade = u
		}
	}

	// Wallets check chainName against their own network. zcashd reports
	// Regtest as "regtest"; Zebra and Zakura report it as "test", like
	// Testnet. The genesis block tells the two networks apart, so a "test"
	// node with the Regtest genesis block is reported as "regtest". Startup
	// takes the name from here too, so the cache directory, GetTreeState and
	// the PQ address probe use the same name. In darkside mode the test
	// driver sets the name.
	chainName := getblockchaininfoReply.Chain
	if chainName == "test" && !DarksideEnabled {
		result, rpcErr = RawRequest(context.Background(), "getblockhash", []json.RawMessage{json.RawMessage("0")})
		if rpcErr != nil {
			return nil, rpcErr
		}
		var genesisHash string
		err = json.Unmarshal(result, &genesisHash)
		if err != nil {
			return nil, err
		}
		if genesisHash == regtestGenesisHash {
			chainName = "regtest"
		}
	}

	vendor := "ECC LightWalletD"
	if DarksideEnabled {
		vendor = "ECC DarksideWalletD"
	}
	_, pqSupported := PQSupport()
	return &walletrpc.LightdInfo{
		Version:                 Version,
		Vendor:                  vendor,
		TaddrSupport:            true,
		ChainName:               chainName,
		SaplingActivationHeight: uint64(saplingHeight),
		ConsensusBranchId:       getblockchaininfoReply.Consensus.Chaintip,
		BlockHeight:             uint64(getblockchaininfoReply.Blocks),
		GitCommit:               GitCommit,
		Branch:                  Branch,
		BuildDate:               BuildDate,
		BuildUser:               BuildUser,
		EstimatedHeight:         uint64(getblockchaininfoReply.EstimatedHeight),
		ZcashdBuild:             getinfoReply.Build,
		ZcashdSubversion:        getinfoReply.Subversion,
		DonationAddress:         DonationAddress,
		UpgradeName:             upgrade.Name,
		UpgradeHeight:           uint64(upgrade.ActivationHeight),

		LightwalletProtocolVersion: LightwalletProtocolVersion,
		PqTransparentSupport:       pqSupported,
		PqCompactSupport:           PQCompactSupport(),
	}, nil
}

func getBlockFromRPC(ctx context.Context, height int) (*walletrpc.CompactBlock, error) {
	// `block.ParseFromSlice` correctly parses blocks containing v5
	// transactions, but incorrectly computes the IDs of the v5 transactions.
	// We temporarily paper over this bug by fetching the correct txids via a
	// verbose getblock RPC call, which returns the txids.
	//
	// Unfortunately, this RPC doesn't return the raw hex for the block,
	// so a second getblock RPC (non-verbose) is needed (below).
	// https://github.com/zcash/lightwalletd/issues/392

	heightJSON, err := json.Marshal(strconv.Itoa(height))
	if err != nil {
		Log.Fatal("getBlockFromRPC bad height argument", height, err)
	}
	// Fetch the block using the verbose option ("1") because it provides
	// both the list of txids, which we're not yet able to compute for
	// v5 and later transactions, and the block hash (block ID), which
	// we need to fetch the raw data format of the same block. Don't fetch
	// by height in case a reorg occurs between the two getblock calls;
	// using block hash ensures that we're fetching the same block.
	params := []json.RawMessage{heightJSON, json.RawMessage("1")}
	result, rpcErr := RawRequest(ctx, "getblock", params)
	if rpcErr != nil {
		// Check to see if we are requesting a height the zcashd doesn't have yet
		if (strings.Split(rpcErr.Error(), ":"))[0] == "-8" {
			return nil, nil
		}
		return nil, fmt.Errorf("error requesting verbose block: %w", rpcErr)
	}
	var block1 ZcashRpcReplyGetblock1
	err = json.Unmarshal(result, &block1)
	if err != nil {
		return nil, fmt.Errorf("error reading verbose block: %w", err)
	}
	blockHash, err := json.Marshal(block1.Hash)
	if err != nil {
		return nil, fmt.Errorf("bad block hash %q: %w", block1.Hash, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// non-verbose (raw hex) version of block
	params = []json.RawMessage{blockHash, json.RawMessage("0")}
	result, rpcErr = RawRequest(ctx, "getblock", params)

	// For some reason, the error responses are not JSON
	if rpcErr != nil {
		return nil, fmt.Errorf("error requesting block: %w", rpcErr)
	}

	var blockDataHex string
	err = json.Unmarshal(result, &blockDataHex)
	if err != nil {
		return nil, fmt.Errorf("error reading JSON response: %w", err)
	}

	blockData, err := hex.DecodeString(blockDataHex)
	if err != nil {
		return nil, fmt.Errorf("error decoding getblock output: %w", err)
	}

	block := parser.NewBlock()
	rest, err := block.ParseFromSlice(blockData)
	if err != nil {
		return nil, fmt.Errorf("error parsing block: %w", err)
	}
	if len(rest) != 0 {
		return nil, errors.New("received overlong message")
	}
	if block.GetHeight() != height {
		return nil, errors.New("received unexpected height block")
	}
	if len(block1.Tx) != len(block.Transactions()) {
		return nil, fmt.Errorf("verbose block lists %d txids, raw block has %d transactions",
			len(block1.Tx), len(block.Transactions()))
	}
	for i, t := range block.Transactions() {
		txidBigEndian, err := hash32.Decode(block1.Tx[i])
		if err != nil {
			return nil, fmt.Errorf("error decoding getblock txid: %w", err)
		}
		// convert from big-endian
		t.SetTxID(hash32.Reverse(txidBigEndian))
	}
	r := block.ToCompact()
	r.ChainMetadata.SaplingCommitmentTreeSize = block1.Trees.Sapling.Size
	r.ChainMetadata.OrchardCommitmentTreeSize = block1.Trees.Orchard.Size
	r.ChainMetadata.IronwoodCommitmentTreeSize = block1.Trees.Ironwood.Size
	return r, nil
}

var (
	ingestorRunning  bool
	stopIngestorChan = make(chan struct{})
)

func startIngestor(c *BlockCache) {
	if !ingestorRunning {
		ingestorRunning = true
		go BlockIngestor(c, 0)
	}
}
func stopIngestor() {
	if ingestorRunning {
		ingestorRunning = false
		stopIngestorChan <- struct{}{}
	}
}

// bestBlockHashRetryDelay returns the wait before retrying getbestblockhash
// after the given number of consecutive failures: 1s, 2s, 4s, ... capped at 30s.
func bestBlockHashRetryDelay(failures int) time.Duration {
	const maxDelay = 30 * time.Second
	if failures < 1 {
		failures = 1
	}
	if failures > 6 {
		return maxDelay
	}
	delay := time.Second << (failures - 1)
	if delay > maxDelay {
		return maxDelay
	}
	return delay
}

// bestBlockHashErrorAfter is how long getbestblockhash can keep failing
// before the retry log line is raised from Warn to Error.
const bestBlockHashErrorAfter = 5 * time.Minute

// bestBlockHashLogLevel returns the level for a retry log line, given how
// long getbestblockhash has been failing.
func bestBlockHashLogLevel(failingFor time.Duration) logrus.Level {
	if failingFor >= bestBlockHashErrorAfter {
		return logrus.ErrorLevel
	}
	return logrus.WarnLevel
}

var bestBlockHashLastSuccess = promauto.NewGauge(prometheus.GaugeOpts{
	Name: "lightwalletd_getbestblockhash_last_success_timestamp_seconds",
	Help: "Unix time of the last successful getbestblockhash call to the backend.",
})

// parseBestBlockHash decodes a getbestblockhash reply, a big-endian hex hash.
func parseBestBlockHash(result json.RawMessage) (hash32.T, error) {
	var hashHex string
	if err := json.Unmarshal(result, &hashHex); err != nil {
		return hash32.T{}, fmt.Errorf("bad getbestblockhash reply %s: %w", result, err)
	}
	hash, err := hash32.Decode(hashHex)
	if err != nil {
		return hash32.T{}, fmt.Errorf("bad getbestblockhash reply %q: %w", hashHex, err)
	}
	return hash, nil
}

// BlockIngestor runs as a goroutine and polls zcashd for new blocks, adding them
// to the cache. The repetition count, rep, is nonzero only for unit-testing.
func BlockIngestor(c *BlockCache, rep int) {
	lastLog := Time.Now()
	lastHeightLogged := 0
	bestBlockHashFailures := 0
	var firstBestBlockHashFailure time.Time

	// Start listening for new blocks
	for i := 0; rep == 0 || i < rep; i++ {
		// stop if requested
		select {
		case <-stopIngestorChan:
			return
		default:
		}

		var lastBestBlockHashBE hash32.T
		result, err := RawRequest(context.Background(), "getbestblockhash", []json.RawMessage{})
		if err == nil {
			lastBestBlockHashBE, err = parseBestBlockHash(result)
		}
		if err != nil {
			// Retry transient backend errors (e.g. HTTP 429 "Too many connections").
			if bestBlockHashFailures == 0 {
				firstBestBlockHashFailure = Time.Now()
			}
			bestBlockHashFailures++
			delay := bestBlockHashRetryDelay(bestBlockHashFailures)
			failingFor := Time.Now().Sub(firstBestBlockHashFailure)
			Log.WithFields(logrus.Fields{
				"error":       err,
				"failures":    bestBlockHashFailures,
				"failing_for": failingFor.String(),
				"retry_in":    delay.String(),
			}).Log(bestBlockHashLogLevel(failingFor), "error "+NodeName+" getbestblockhash rpc, will retry")
			Time.Sleep(delay)
			continue
		}
		bestBlockHashLastSuccess.Set(float64(Time.Now().Unix()))
		if bestBlockHashFailures > 0 {
			Log.Info(NodeName+" getbestblockhash rpc recovered after ", bestBlockHashFailures, " failures")
			bestBlockHashFailures = 0
		}

		height := c.GetNextHeight()
		if lastBestBlockHashBE == hash32.Reverse(c.GetLatestHash()) {
			// Synced
			c.Sync()
			if lastHeightLogged != height-1 {
				lastHeightLogged = height - 1
				Log.Info("Waiting for block: ", height)
			}
			Time.Sleep(2 * time.Second)
			lastLog = Time.Now()
			continue
		}
		var block *walletrpc.CompactBlock
		var prevHash hash32.T
		block, err = getBlockFromRPC(context.Background(), height)
		if err == nil && block != nil {
			prevHash, err = hash32.FromSlice(block.PrevHash)
		}
		if err != nil {
			Log.Info("getblock ", height, " failed, will retry: ", err)
			Time.Sleep(8 * time.Second)
			continue
		}
		if block != nil && c.HashMatch(prevHash) {
			if err = c.Add(height, block); err != nil {
				Log.Fatal("Cache add failed:", err)
			}
			// Don't log these too often.
			if DarksideEnabled || Time.Now().Sub(lastLog).Seconds() >= 4 {
				lastLog = Time.Now()
				Log.Info("Adding block to cache ", height, " ", displayHash(c.GetLatestHash()))
			}
			continue
		}
		if height == c.GetFirstHeight() {
			c.Sync()
			Log.Info("Waiting for "+NodeName+" height to reach Sapling activation height ",
				"(", c.GetFirstHeight(), ")...")
			Time.Sleep(120 * time.Second)
			continue
		}
		Log.Info("REORG: dropping block ", height-1, " ", displayHash(c.GetLatestHash()))
		c.Reorg(height - 1)
	}
}

// stripCompactBlockPQ removes PQ transparent inputs and outputs from every
// transaction in block in place, matching service.proto when pqCompactSupport
// is false.
func stripCompactBlockPQ(block *walletrpc.CompactBlock) {
	for _, tx := range block.Vtx {
		tx.PqVin = nil
		tx.PqVout = nil
	}
}

// GetBlock returns the compact block at the requested height, first by querying
// the cache, then, if not found, will request the block from zcashd. It returns
// nil if no block exists at this height.
// This returns gRPC-compatible errors.
func GetBlock(ctx context.Context, cache *BlockCache, height int) (*walletrpc.CompactBlock, error) {
	// First, check the cache to see if we have the block
	var block *walletrpc.CompactBlock
	if cache != nil {
		block = cache.Get(height)
	}
	if block == nil {
		// Not in the cache
		var err error
		block, err = getBlockFromRPC(ctx, height)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetBlock: getblock failed, error: %s", err.Error())
		}
		if block == nil {
			// Block height is too large
			return nil, status.Errorf(codes.OutOfRange,
				"GetBlock: block %d is newer than the latest block", height)
		}
	}
	if !PQCompactSupport() {
		stripCompactBlockPQ(block)
	}
	return block, nil
}

// CanonicalPoolTypes drops repeats and collapses unknown values to one (GHSA-8vh8-6jg3-8f5v).
func CanonicalPoolTypes(poolTypes []walletrpc.PoolType) []walletrpc.PoolType {
	seen := make(map[walletrpc.PoolType]bool, len(walletrpc.PoolType_name))
	sawUnknown := false
	r := make([]walletrpc.PoolType, 0, len(walletrpc.PoolType_name)+1)
	for _, p := range poolTypes {
		if _, known := walletrpc.PoolType_name[int32(p)]; !known {
			if !sawUnknown {
				sawUnknown = true
				r = append(r, p)
			}
			continue
		}
		if !seen[p] {
			seen[p] = true
			r = append(r, p)
		}
	}
	return r
}

// ValidatePoolTypes rejects PoolType_POOL_TYPE_INVALID and any numeric value
// outside the defined PoolType enum with gRPC InvalidArgument.
func ValidatePoolTypes(poolTypes []walletrpc.PoolType) error {
	for _, p := range poolTypes {
		if p == walletrpc.PoolType_POOL_TYPE_INVALID {
			return status.Error(codes.InvalidArgument, "invalid pool type requested")
		}
		if _, known := walletrpc.PoolType_name[int32(p)]; !known {
			return status.Errorf(codes.InvalidArgument, "unknown pool type %d requested", int32(p))
		}
	}
	return nil
}

// FilterTxPool returns a new transaction that is a subset of the argument tx
// (which is not modified), with only those parts that are requested by the
// pool type argument. Returns nil if the tx ends up with no components.
func FilterTxPool(tx *walletrpc.CompactTx, poolTypes []walletrpc.PoolType) *walletrpc.CompactTx {
	// We can't struct-copy the argument compact tx because it contains
	// a lock field that isn't allowed to be copied.
	r := &walletrpc.CompactTx{
		Index: tx.Index,
		Txid:  tx.Txid,
		Fee:   tx.Fee,
	}
	if slices.Contains(poolTypes, walletrpc.PoolType_TRANSPARENT) {
		r.Vin, r.Vout = tx.Vin, tx.Vout
	}
	if slices.Contains(poolTypes, walletrpc.PoolType_SAPLING) {
		r.Spends, r.Outputs = tx.Spends, tx.Outputs
	}
	if slices.Contains(poolTypes, walletrpc.PoolType_ORCHARD) {
		r.Actions = tx.Actions
	}
	if slices.Contains(poolTypes, walletrpc.PoolType_IRONWOOD) {
		r.IronwoodActions = tx.IronwoodActions
	}
	if slices.Contains(poolTypes, walletrpc.PoolType_PQ_TRANSPARENT) {
		r.PqVin, r.PqVout = tx.PqVin, tx.PqVout
	}
	if len(r.Vin) > 0 ||
		len(r.Vout) > 0 ||
		len(r.PqVin) > 0 ||
		len(r.PqVout) > 0 ||
		len(r.Spends) > 0 ||
		len(r.Outputs) > 0 ||
		len(r.Actions) > 0 ||
		len(r.IronwoodActions) > 0 {
		return r
	}
	return nil
}

// filterBlockPool takes a slice of transactions and a filter (BlockRange PoolType),
// removes the transaction components that are not present in the filter, and
// returns subset of the transactions that have one or more components (that is,
// don't bother to return empty transactions).
func filterBlockPool(vtx []*walletrpc.CompactTx, poolTypes []walletrpc.PoolType) []*walletrpc.CompactTx {
	if len(poolTypes) == 0 {
		// Return all shielded pools when no explicit pool filter is requested.
		poolTypes = []walletrpc.PoolType{
			walletrpc.PoolType_SAPLING,
			walletrpc.PoolType_ORCHARD,
			walletrpc.PoolType_IRONWOOD,
		}
	}
	trimmedVtx := []*walletrpc.CompactTx{}
	for _, tx := range vtx {
		if ftx := FilterTxPool(tx, poolTypes); ftx != nil {
			trimmedVtx = append(trimmedVtx, ftx)
		}
	}
	return trimmedVtx
}

// GetBlockRange returns a sequence of consecutive blocks in the given range.
//
// The `ctx` parameter is used to abort iteration when the gRPC client cancels
// the stream. Without it, the producer goroutine would block indefinitely on
// the unbuffered `blockOut` send after the consumer (the gRPC handler) returns,
// leaking one goroutine per cancelled stream.
func GetBlockRange(ctx context.Context, cache *BlockCache, blockOut chan<- *walletrpc.CompactBlock, errOut chan<- error, span *walletrpc.BlockRange) {
	span.PoolTypes = CanonicalPoolTypes(span.PoolTypes)
	if err := ValidatePoolTypes(span.PoolTypes); err != nil {
		select {
		case errOut <- err:
		case <-ctx.Done():
		}
		return
	}
	if slices.Contains(span.PoolTypes, walletrpc.PoolType_PQ_TRANSPARENT) {
		if !PQCompactSupport() {
			select {
			case errOut <- status.Error(codes.Unimplemented, "GetBlockRange: post-quantum transparent pool is not supported by this server"):
			case <-ctx.Done():
			}
			return
		}
	}
	// Go over [start, end] inclusive
	low := int(span.Start.Height)
	high := int(span.End.Height)
	backward := low > high
	if backward {
		// reverse the order
		low, high = high, low
	}
	// The hash that the next block must match to prove it's adjacent to the one
	// just sent. Going forward that's the hash of the block just sent, which
	// the next block must name as its parent; going backward it's that block's
	// parent, which the next block must be. Nil before the first block is sent.
	var wantHash []byte
	for i := low; i <= high; i++ {
		j := i
		if backward {
			// reverse the order
			j = high - (i - low)
		}

		block, err := GetBlock(ctx, cache, j)
		if err != nil {
			select {
			case errOut <- err:
			case <-ctx.Done():
			}
			return
		}
		// The field of this block that has to match wantHash (see above).
		gotHash := block.PrevHash
		if backward {
			gotHash = block.Hash
		}
		if wantHash != nil && !bytes.Equal(gotHash, wantHash) {
			// The cache and the backend disagree about the chain, which is the
			// state the node is in while the ingestor repairs a reorg. Fail
			// rather than serve a sequence of blocks that can't exist.
			select {
			case errOut <- status.Error(codes.Aborted,
				"GetBlockRange: chain discontinuity during reorg repair"):
			case <-ctx.Done():
			}
			return
		}
		block.Vtx = filterBlockPool(block.Vtx, span.PoolTypes)

		// Note that we do want to return blocks that have had all of its transactions filtered,
		// as we have done in the past.
		select {
		case blockOut <- block:
		case <-ctx.Done():
			return
		}
		wantHash = block.Hash
		if backward {
			wantHash = block.PrevHash
		}
	}
	select {
	case errOut <- nil:
	case <-ctx.Done():
	}
}

// ParseRawTransaction converts between the JSON result of a `zcashd`
// `getrawtransaction` call and the `RawTransaction` protobuf type.
//
// Due to an error in the original protobuf definition, it is necessary to
// reinterpret the result of the `getrawtransaction` RPC call. Zcashd will
// return the int64 value `-1` for the height of transactions that appear in
// the block index, but which are not mined in the main chain. `service.proto`
// defines the height field of `RawTransaction` to be a `uint64`, and as such
// we must map the response from the zcashd RPC API to be representable within
// this space. Additionally, the `height` field will be absent for transactions
// in the mempool, resulting in the default value of `0` being set. Therefore,
// the meanings of the `Height` field of the `RawTransaction` type are as
// follows:
//
//   - height 0: the transaction is in the mempool
//   - height 0xffffffffffffffff: the transaction has been mined on a fork that
//     is not currently the main chain
//   - any other height: the transaction has been mined in the main chain at the
//     given height
func ParseRawTransaction(message json.RawMessage) (*walletrpc.RawTransaction, error) {
	// Many other fields are returned, but we need only these two.
	var txinfo ZcashdRpcReplyGetrawtransaction
	err := json.Unmarshal(message, &txinfo)
	if err != nil {
		return nil, err
	}
	txBytes, err := hex.DecodeString(txinfo.Hex)
	if err != nil {
		return nil, err
	}

	return &walletrpc.RawTransaction{
		Data:   txBytes,
		Height: uint64(txinfo.Height),
	}, nil
}

func displayHash(hash hash32.T) string {
	return hash32.Encode(hash32.Reverse(hash))
}
