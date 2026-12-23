// Copyright (c) 2019-2020 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

// Package frontend implements the gRPC handlers called by the wallets.
package frontend

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/parser"
	"github.com/zcash/lightwalletd/pqaddress"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type lwdStreamer struct {
	cache      *common.BlockCache
	chainName  string
	pingEnable bool
	// permits bounds concurrent block-range work; nil means unlimited.
	permits chan struct{}
	// sendTxBudget bounds the transaction bytes in flight; nil means unlimited.
	sendTxBudget *byteBudget
	mutex        sync.Mutex
	walletrpc.UnimplementedCompactTxStreamerServer
}

// blockRangeWait caps how long a request queues for a permit. A variable so
// tests need not wait it out.
var blockRangeWait = 10 * time.Second

// NewLwdStreamer constructs a gRPC context. maxBlockRange bounds how many
// block-range requests may be served at once, and maxSendTxBytes how many
// transaction bytes SendTransaction handles at once; zero means unlimited.
func NewLwdStreamer(cache *common.BlockCache, chainName string, enablePing bool, maxBlockRange, maxSendTxBytes uint64) (walletrpc.CompactTxStreamerServer, error) {
	s := &lwdStreamer{cache: cache, chainName: chainName, pingEnable: enablePing,
		sendTxBudget: newByteBudget(maxSendTxBytes)}
	if maxBlockRange > 0 {
		s.permits = make(chan struct{}, maxBlockRange)
	}
	return s, nil
}

// acquireBlockRange takes a permit for block-range work, waiting for one if
// none is free, and returns the function that gives it back.
func (s *lwdStreamer) acquireBlockRange(ctx context.Context) (func(), error) {
	if s.permits == nil {
		return func() {}, nil
	}
	// Fires at whichever comes first, our cap or the client's own deadline, so
	// a client that set one is never held past it.
	waitCtx, cancel := context.WithTimeout(ctx, blockRangeWait)
	defer cancel()
	select {
	case s.permits <- struct{}{}:
		return func() { <-s.permits }, nil
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			// The client gave up rather than us running out of patience.
			return nil, ctx.Err()
		}
		// Unavailable, not ResourceExhausted: wallet clients retry the former
		// with backoff and surface the latter as a hard error.
		return nil, status.Error(codes.Unavailable,
			"too many concurrent block-range requests; retry shortly")
	}
}

// DarksideStreamer holds the gRPC state for darksidewalletd.
type DarksideStreamer struct {
	cache *common.BlockCache
	walletrpc.UnimplementedDarksideStreamerServer
}

// NewDarksideStreamer constructs a gRPC context for darksidewalletd.
func NewDarksideStreamer(cache *common.BlockCache) (walletrpc.DarksideStreamerServer, error) {
	return &DarksideStreamer{cache: cache}, nil
}

// A t-address is "t" followed by 34 alphanumeric characters. Compiled once,
// since a request can check up to 10,000 addresses.
var taddrRegexp = regexp.MustCompile(`\At[a-zA-Z0-9]{34}\z`)

// pqBonsaiScheme is the ZIP 274 format-0 signature scheme byte (1) probed at
// startup by common.ProbePQSupport. Any other 1-byte format-0 scheme is still
// syntactically valid under ZIP 273; if the backing node does not index it and
// rejects the lookup, lightwalletd returns Unimplemented rather than
// InvalidArgument.
const pqBonsaiScheme uint8 = 1

// parseAddress validates addr's syntax and network, returning its canonical
// form (a t-address unchanged, or the lowercase metadata-free PQ string),
// whether it is a PQ address, and its decoded PQ lock (zero for t-addresses).
// It does not check whether the node supports PQ addresses so batch callers
// can validate every address before checking capability support.
func parseAddress(addr string) (string, bool, pqaddress.Lock, error) {
	if taddrRegexp.MatchString(addr) {
		return addr, false, pqaddress.Lock{}, nil
	}
	hrp, _ := common.PQSupport()
	lock, err := pqaddress.Parse(addr, hrp)
	if err != nil {
		var wrong *pqaddress.WrongNetworkError
		if errors.As(err, &wrong) {
			return "", false, pqaddress.Lock{}, status.Errorf(codes.InvalidArgument, "checkAddress: %q: %s", addr, err)
		}
		return "", false, pqaddress.Lock{}, status.Errorf(codes.InvalidArgument,
			"checkAddress: %q is not a t-address or a PQ address", addr)
	}
	return pqaddress.Encode(hrp, lock), true, lock, nil
}

// backendRejectedUnsupportedPQScheme reports whether rpcErr indicates that the
// backing node rejected a syntactically valid PQ lookup address whose format-0
// scheme it does not index.
func backendRejectedUnsupportedPQScheme(rpcErr error, hasLegacy bool, unknownSchemeAddrs []string) bool {
	if len(unknownSchemeAddrs) == 0 || rpcErr == nil {
		return false
	}
	var jsonErr *btcjson.RPCError
	isAddrReject := errors.As(rpcErr, &jsonErr) && jsonErr.Code == btcjson.ErrRPCInvalidAddressOrKey
	msg := rpcErr.Error()
	lowerMsg := strings.ToLower(msg)
	if !isAddrReject && !strings.Contains(msg, "Invalid address") && !strings.Contains(lowerMsg, "unsupported") {
		return false
	}
	if !hasLegacy {
		return true
	}
	if strings.Contains(lowerMsg, "scheme") || strings.Contains(lowerMsg, "unsupported") {
		return true
	}
	for _, a := range unknownSchemeAddrs {
		if strings.Contains(msg, a) {
			return true
		}
	}
	return false
}

// checkAddress returns addr in the form to send to the node: a t-address
// unchanged, or the canonical string of a post-quantum (PQ) address, which
// is lowercase and has no metadata items. Package pqaddress defines PQ
// addresses. Strings that name the same PQ key therefore become one string,
// so callers that skip repeated addresses count each key once. A PQ address
// must be valid on the served chain. checkAddress returns InvalidArgument for
// an invalid address, and Unimplemented for a valid PQ address when the node
// does not support PQ addresses.
func checkAddress(addr string) (string, error) {
	canonical, isPQ, _, err := parseAddress(addr)
	if err != nil {
		return "", err
	}
	if isPQ {
		if _, supported := common.PQSupport(); !supported {
			return "", status.Errorf(codes.Unimplemented,
				"checkAddress: %q: the node does not support PQ addresses", addr)
		}
	}
	return canonical, nil
}

// GetLatestBlock returns the height and hash of the best chain, according to zcashd.
func (s *lwdStreamer) GetLatestBlock(ctx context.Context, placeholder *walletrpc.ChainSpec) (*walletrpc.BlockID, error) {
	common.Log.Debugf("gRPC GetLatestBlock(%+v)\n", placeholder)

	blockChainInfo, err := common.GetBlockChainInfo()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable,
			"GetLatestBlock: GetBlockChainInfo failed: %s", err.Error())
	}
	bestBlockHashBigEndian, err := hash32.Decode(blockChainInfo.BestBlockHash)
	if err != nil {
		return nil, status.Errorf(codes.Internal,
			"GetLatestBlock: decode block hash %s failed: %s", blockChainInfo.BestBlockHash, err.Error())
	}
	// Binary block hash should always be in little-endian format
	bestBlockHash := hash32.Reverse(bestBlockHashBigEndian)
	r := &walletrpc.BlockID{
		Height: uint64(blockChainInfo.Blocks),
		Hash:   hash32.ToSlice(bestBlockHash)}
	common.Log.Tracef("  return: %+v\n", r)
	return r, nil
}

// maxTaddrTxBlockSpan bounds the height range a single GetTaddressTransactions
// request may scan. It is deliberately generous -- well beyond a full-history
// scan of the current chain -- so it never rejects a legitimate wallet request,
// while still rejecting an absurd End (e.g. near uint64-max) that would
// otherwise be forwarded to zcashd. Together with defaulting a missing End to
// the chain tip, it keeps one request from requesting an unbounded
// address-index scan (GHSA-x4m7-3gpp-xc36, finding 2).
const maxTaddrTxBlockSpan = 10_000_000

func checkHistoryRange(start, end uint64) error {
	if start > end {
		return status.Errorf(codes.InvalidArgument,
			"GetTaddressTransactions: start height %d exceeds end height %d", start, end)
	}
	if end-start > maxTaddrTxBlockSpan {
		return status.Errorf(codes.InvalidArgument,
			"GetTaddressTransactions: block range too wide (%d blocks, limit %d)",
			end-start, maxTaddrTxBlockSpan)
	}
	return nil
}

// GetTaddressTransactions is a streaming RPC that returns transactions that
// have the given transparent address (taddr) as either an input or output.
func (s *lwdStreamer) GetTaddressTransactions(addressBlockFilter *walletrpc.TransparentAddressBlockFilter, resp walletrpc.CompactTxStreamer_GetTaddressTransactionsServer) error {
	common.Log.Debugf("gRPC GetTaddressTransactions(%+v)\n", addressBlockFilter)
	address, isPQ, lock, err := parseAddress(addressBlockFilter.Address)
	if err != nil {
		// This returns a gRPC-compatible error.
		return err
	}
	if isPQ {
		if _, supported := common.PQSupport(); !supported {
			return status.Errorf(codes.Unimplemented,
				"checkAddress: %q: the node does not support PQ addresses", addressBlockFilter.Address)
		}
	}
	if addressBlockFilter.Range == nil {
		return status.Error(codes.InvalidArgument, "GetTaddressTransactions: must specify block range")
	}
	if addressBlockFilter.Range.Start == nil {
		return status.Error(codes.InvalidArgument, "GetTaddressTransactions: must specify a start block height")
	}

	span := addressBlockFilter.Range
	if isPQ && (len(span.Start.Hash) != 0 || len(span.End.GetHash()) != 0) {
		return status.Error(codes.InvalidArgument, "GetTaddressTransactions: PQ history requires heights, not hashes")
	}
	start, end := span.Start.Height, span.End.GetHeight()
	if end != 0 {
		if err := checkHistoryRange(start, end); err != nil {
			return err
		}
	}

	// Cover the index scan, transaction fan-out and PQ chain checks with
	// one deadline, even if the tip moves and we have to verify the answer.
	ctx, cancel := context.WithTimeout(resp.Context(), 30*time.Second)
	defer cancel()
	var view pqHistoryView
	if isPQ {
		view, err = readPQHistoryView(ctx, end)
		if err != nil {
			return err
		}
		end = view.end
		// Genesis has no PQ history. Sending end=0 to the node would
		// turn this into an open-ended scan.
		if end == 0 {
			return nil
		}
	} else if end == 0 {
		info, err := common.GetBlockChainInfo()
		if err != nil {
			return status.Errorf(codes.Unavailable,
				"GetTaddressTransactions: could not determine chain tip: %s", err.Error())
		}
		end = uint64(info.Blocks)
	}
	if span.End.GetHeight() == 0 {
		if start > end {
			return nil // Start is above the selected tip.
		}
		if err := checkHistoryRange(start, end); err != nil {
			return err
		}
	}

	request := common.ZcashdRpcRequestGetaddresstxids{
		Addresses: []string{address},
		Start:     start,
		End:       end,
	}
	if isPQ {
		return s.streamPQHistory(ctx, view, request, lock.Scheme, resp.Send)
	}
	return s.readAddressHistory(ctx, request, false, 0, resp.Send)
}

func (s *lwdStreamer) readAddressHistory(ctx context.Context, request common.ZcashdRpcRequestGetaddresstxids, isPQ bool, scheme uint8, send historySender) error {
	start, end := request.Start, request.End
	param, err := json.Marshal(request)
	if err != nil {
		return status.Errorf(codes.InvalidArgument,
			"GetTaddressTransactions: error marshalling request: %s", err.Error())
	}

	result, rpcErr := common.RawRequest(ctx, "getaddresstxids", []json.RawMessage{param})
	if rpcErr != nil {
		if isPQ && scheme != pqBonsaiScheme && backendRejectedUnsupportedPQScheme(rpcErr, false, request.Addresses) {
			return status.Errorf(codes.Unimplemented,
				"GetTaddressTransactions: PQ scheme %d is not indexed by this server: %s", scheme, rpcErr.Error())
		}
		return status.Errorf(codes.InvalidArgument,
			"GetTaddressTransactions: getaddresstxids failed, error: %s", rpcErr.Error())
	}

	if isPQ && bytes.Equal(bytes.TrimSpace(result), []byte("null")) {
		return status.Error(codes.DataLoss, "GetTaddressTransactions: missing PQ index result")
	}
	uniqueTxids, err := decodeUniqueTxids(ctx, result, maxTaddrTxids)
	result = nil
	if err != nil {
		return err
	}

	for _, txidBigEndian := range uniqueTxids {
		// Txid is read as a string, which is in big-endian order. But when converting
		// to bytes, it should be little-endian
		txHash := hash32.ToSlice(hash32.Reverse(txidBigEndian))
		tx, err := s.GetTransaction(ctx, &walletrpc.TxFilter{Hash: txHash})
		if err != nil {
			return err
		}
		// Chain state can change between the address-index query and this
		// lookup. Only emit transactions still mined in the requested range;
		// zero and MaxUint64 are the mempool and side-chain sentinels.
		if tx.Height == 0 || tx.Height == math.MaxUint64 || tx.Height < start || tx.Height > end {
			return status.Errorf(codes.Aborted,
				"GetTaddressTransactions: transaction %s has height %d inconsistent with mined range [%d, %d]; retry request",
				hash32.Encode(txidBigEndian), tx.Height, start, end)
		}
		if isPQ && len(tx.Data) == 0 {
			return status.Error(codes.DataLoss, "GetTaddressTransactions: missing transaction bytes")
		}
		if err = send(tx); err != nil {
			return err
		}
	}
	return nil
}

// maxTaddrTxids bounds the number of raw txid entries accepted from a single
// getaddresstxids reply. A variable so unit tests can exercise the cap directly.
// Because GetTaddressTransactions performs a serial getrawtransaction fan-out
// within a 30-second deadline, a larger reply cannot complete in one call;
// failing fast bounds per-request memory and CPU while never returning partial
// history.
var maxTaddrTxids = 100_000

// decodeUniqueTxids streams a JSON array of 32-byte hex txids from raw,
// validates every entry, and returns unique decoded txids in first-seen order.
// It enforces limit on raw entries, observes ctx cancellation/deadline during
// decoding, and avoids allocating an intermediate []string slice or
// over-allocating map/slice capacity for duplicate-heavy replies.
func decodeUniqueTxids(ctx context.Context, raw json.RawMessage, limit int) ([]hash32.T, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, status.Errorf(codes.Unknown,
			"GetTaddressTransactions: error unmarshalling getaddresstxids reply: %s", err.Error())
	}
	if tok == nil {
		// JSON null decodes to an empty slice, matching json.Unmarshal.
		if _, err := dec.Token(); err != io.EOF {
			return nil, status.Errorf(codes.Unknown,
				"GetTaddressTransactions: error unmarshalling getaddresstxids reply: unexpected trailing data")
		}
		return nil, nil
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '[' {
		return nil, status.Errorf(codes.Unknown,
			"GetTaddressTransactions: error unmarshalling getaddresstxids reply: expected JSON array")
	}

	seen := make(map[hash32.T]struct{})
	var uniqueTxids []hash32.T
	for i := 0; dec.More(); i++ {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		if i >= limit {
			return nil, status.Errorf(codes.ResourceExhausted,
				"GetTaddressTransactions: too many transaction IDs in range (limit %d); narrow the block range",
				limit)
		}
		var txidstr string
		if err := dec.Decode(&txidstr); err != nil {
			return nil, status.Errorf(codes.Unknown,
				"GetTaddressTransactions: error unmarshalling getaddresstxids reply: %s", err.Error())
		}
		txidBigEndian, err := hash32.Decode(txidstr)
		if err != nil {
			return nil, status.Errorf(codes.Internal,
				"GetTaddressTransactions: invalid txid at index %d in getaddresstxids reply: expected 32-byte hex string",
				i)
		}
		if _, dup := seen[txidBigEndian]; dup {
			continue
		}
		seen[txidBigEndian] = struct{}{}
		uniqueTxids = append(uniqueTxids, txidBigEndian)
	}
	if _, err := dec.Token(); err != nil {
		return nil, status.Errorf(codes.Unknown,
			"GetTaddressTransactions: error unmarshalling getaddresstxids reply: %s", err.Error())
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, status.Errorf(codes.Unknown,
			"GetTaddressTransactions: error unmarshalling getaddresstxids reply: unexpected trailing data")
	}
	return uniqueTxids, nil
}

// This method is deprecated; use GetTaddressTransactions instead. The two functions have the
// same functionality, but the name GetTaddressTxids is misleading, because the method returns
// transactions, not transaction IDs (txids). See https://github.com/zcash/lightwalletd/issues/426
func (s *lwdStreamer) GetTaddressTxids(addressBlockFilter *walletrpc.TransparentAddressBlockFilter, resp walletrpc.CompactTxStreamer_GetTaddressTxidsServer) error {
	common.Log.Debugf("gRPC GetTaddressTxids, deprecated, calling GetTaddressTransactions...\n")
	return s.GetTaddressTransactions(addressBlockFilter, resp)
}

// GetBlock returns the compact block at the requested height. Requesting a
// block by hash is not yet supported.
func (s *lwdStreamer) GetBlock(ctx context.Context, id *walletrpc.BlockID) (*walletrpc.CompactBlock, error) {
	common.Log.Debugf("gRPC GetBlock(%+v)\n", id)
	if id.Height == 0 && id.Hash == nil {
		return nil, status.Error(codes.InvalidArgument,
			"GetBlock: request for unspecified identifier")
	}

	// Precedence: a hash is more specific than a height. If we have it, use it first.
	if id.Hash != nil {
		// TODO: Get block by hash
		// see https://github.com/zcash/lightwalletd/pull/309
		return nil, status.Error(codes.InvalidArgument,
			"GetBlock: Block hash specifier is not yet implemented")
	}
	cBlock, err := common.GetBlock(ctx, s.cache, int(id.Height))

	if err != nil {
		return nil, err
	}
	common.Log.Tracef("  return: %+v\n", cBlock)
	return cBlock, err
}

// pruneCompactBlockToNullifiers prunes the compact block, in place, down to
// the data needed by the nullifier RPCs: Sapling spends (which are already
// nullifier-only) and the nullifiers of Orchard and Ironwood actions.
// Sapling outputs, transparent inputs and outputs, and commitment tree
// sizes are removed to save bandwidth.
func pruneCompactBlockToNullifiers(cBlock *walletrpc.CompactBlock) {
	for _, tx := range cBlock.Vtx {
		for i, action := range tx.Actions {
			tx.Actions[i] = &walletrpc.CompactOrchardAction{Nullifier: action.Nullifier}
		}
		for i, action := range tx.IronwoodActions {
			tx.IronwoodActions[i] = &walletrpc.CompactOrchardAction{Nullifier: action.Nullifier}
		}
		tx.Outputs = nil
		tx.Vin = nil
		tx.Vout = nil
		tx.PqVin = nil
		tx.PqVout = nil
	}
	cBlock.ChainMetadata.SaplingCommitmentTreeSize = 0
	cBlock.ChainMetadata.OrchardCommitmentTreeSize = 0
	cBlock.ChainMetadata.IronwoodCommitmentTreeSize = 0
}

// GetBlockNullifiers is the same as GetBlock except that it returns the compact block
// with actions containing only the nullifiers (a subset of the full compact block).
func (s *lwdStreamer) GetBlockNullifiers(ctx context.Context, id *walletrpc.BlockID) (*walletrpc.CompactBlock, error) {
	common.Log.Debugf("gRPC GetBlockNullifiers(%+v)\n", id)
	if id.Height == 0 && id.Hash == nil {
		return nil, status.Error(codes.InvalidArgument,
			"GetBlockNullifiers: must specify a block height")
	}

	// Precedence: a hash is more specific than a height. If we have it, use it first.
	if id.Hash != nil {
		// TODO: Get block by hash
		// see https://github.com/zcash/lightwalletd/pull/309
		return nil, status.Error(codes.InvalidArgument,
			"GetBlockNullifiers: GetBlock by Hash is not yet implemented")
	}
	cBlock, err := common.GetBlock(ctx, s.cache, int(id.Height))
	if err != nil {
		// GetBlock() returns gRPC-compatible errors.
		return nil, err
	}
	pruneCompactBlockToNullifiers(cBlock)
	common.Log.Tracef("  return: %+v\n", cBlock)
	return cBlock, err
}

// GetBlockRange is a streaming RPC that returns blocks, in compact form,
// (as also returned by GetBlock) from the block height 'start' to height
// 'end' inclusively.
func (s *lwdStreamer) GetBlockRange(span *walletrpc.BlockRange, resp walletrpc.CompactTxStreamer_GetBlockRangeServer) error {
	common.Log.Debugf("gRPC GetBlockRange(%+v)\n", span)
	if span.Start == nil || span.End == nil {
		return status.Error(codes.InvalidArgument,
			"GetBlockRange: must specify start and end heights")
	}
	ctx := resp.Context()
	release, err := s.acquireBlockRange(ctx)
	if err != nil {
		return err
	}
	defer release()
	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)
	go common.GetBlockRange(ctx, s.cache, blockChan, errChan, span)

	for {
		select {
		case <-ctx.Done():
			// Client cancelled / deadline exceeded; the producer's select-on-ctx
			// will unblock its in-flight send and exit.
			return ctx.Err()
		case err := <-errChan:
			// this will also catch context.DeadlineExceeded from the timeout
			return err
		case cBlock := <-blockChan:
			err := resp.Send(cBlock)
			if err != nil {
				return err
			}
		}
	}
}

// GetBlockRangeNullifiers is the same as GetBlockRange except that only
// the actions contain only nullifiers (a subset of the full compact block).
func (s *lwdStreamer) GetBlockRangeNullifiers(span *walletrpc.BlockRange, resp walletrpc.CompactTxStreamer_GetBlockRangeNullifiersServer) error {
	common.Log.Debugf("gRPC GetBlockRangeNullifiers(%+v)\n", span)
	if span.Start == nil || span.End == nil {
		return status.Error(codes.InvalidArgument,
			"GetBlockRangeNullifiers: must specify start and end heights")
	}
	// Remove requests for transparent and PQ transparent elements (use
	// GetBlockRange to get those); this function returns only nullifiers.
	filtered := make([]walletrpc.PoolType, 0)
	for _, poolType := range span.PoolTypes {
		if poolType != walletrpc.PoolType_TRANSPARENT && poolType != walletrpc.PoolType_PQ_TRANSPARENT {
			filtered = append(filtered, poolType)
		}
	}
	span.PoolTypes = filtered
	ctx := resp.Context()
	release, err := s.acquireBlockRange(ctx)
	if err != nil {
		return err
	}
	defer release()
	blockChan := make(chan *walletrpc.CompactBlock)
	errChan := make(chan error)
	go common.GetBlockRange(ctx, s.cache, blockChan, errChan, span)

	for {
		select {
		case <-ctx.Done():
			// Client cancelled / deadline exceeded; the producer's select-on-ctx
			// will unblock its in-flight send and exit.
			return ctx.Err()
		case err := <-errChan:
			// this will also catch context.DeadlineExceeded from the timeout
			return err
		case cBlock := <-blockChan:
			pruneCompactBlockToNullifiers(cBlock)
			if err := resp.Send(cBlock); err != nil {
				return err
			}
		}
	}
}

// GetTreeState returns the note commitment tree state corresponding to the given block.
// See section 3.7 of the Zcash protocol specification. It returns several other useful
// values also (even though they can be obtained using GetBlock).
// blockHashLen is the length in bytes of a Zcash block hash.
const blockHashLen = len(hash32.T{})

// The block can be specified by either height or hash.
func (s *lwdStreamer) GetTreeState(ctx context.Context, id *walletrpc.BlockID) (*walletrpc.TreeState, error) {
	if id.Height == 0 && id.Hash == nil {
		return nil, status.Error(codes.InvalidArgument,
			"GetTreeState: must specify a block height or ID (hash)")
	}
	// The Zcash z_gettreestate rpc accepts either a block height or block hash
	params := make([]json.RawMessage, 1)
	var hashJSON []byte
	if id.Height > 0 {
		heightJSON, err := json.Marshal(strconv.Itoa(int(id.Height)))
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTreeState: cannot parse block height: %s", err.Error())
		}
		common.Log.Debugf("gRPC GetTreeState(height=%+v)\n", id.Height)
		params[0] = heightJSON
	} else {
		// Reject a wrong-length hash before expanding it: the bytes below are
		// hex-encoded (doubling them) and JSON-marshalled before zcashd ever
		// sees them, so without this an unauthenticated client can force large
		// allocations here and parsing work in the backend with input that can
		// only ever be rejected (GHSA-q2c2-hpp9-58hm).
		if len(id.Hash) != blockHashLen {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTreeState: block hash has invalid length: %d", len(id.Hash))
		}
		// id.Hash is big-endian, keep in big-endian for the rpc
		hash := hex.EncodeToString(id.Hash)
		common.Log.Debugf("gRPC GetTreeState(hash=%+v)\n", hash)
		hashJSON, err := json.Marshal(hash)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTreeState: cannot marshal block hash: %s", err.Error())
		}
		params[0] = hashJSON
	}
	var gettreestateReply common.ZcashdRpcReplyGettreestate
	for {
		// Hygiene companion to PR #560: observe client cancel between
		// RawRequest calls. In practice this loop terminates in one iteration
		// on the active chain because zcashd's z_gettreestate hard-stops the
		// SkipHash walk at the Sapling activation height (zcashd
		// src/rpc/blockchain.cpp:1411). This check is for symmetry with the
		// other streaming-RPC ctx-checks, not for DoS defense.
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		result, rpcErr := common.RawRequest(ctx, "z_gettreestate", params)
		if rpcErr != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTreeState: z_gettreestate failed: %s", rpcErr.Error())
		}
		err := json.Unmarshal(result, &gettreestateReply)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTreeState: cannot marshal treestate: %s", err.Error())
		}
		if gettreestateReply.Sapling.Commitments.FinalState != "" {
			break
		}
		if gettreestateReply.Sapling.SkipHash == "" {
			break
		}
		hashJSON, err = json.Marshal(gettreestateReply.Sapling.SkipHash)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTreeState: cannot marshal SkipHash: %s", err.Error())
		}
		params[0] = hashJSON
	}
	if gettreestateReply.Sapling.Commitments.FinalState == "" {
		return nil, status.Error(codes.InvalidArgument,
			"GetTreeState: z_gettreestate did not return treestate")
	}
	r := &walletrpc.TreeState{
		Network:      s.chainName,
		Height:       uint64(gettreestateReply.Height),
		Hash:         gettreestateReply.Hash,
		Time:         gettreestateReply.Time,
		SaplingTree:  gettreestateReply.Sapling.Commitments.FinalState,
		OrchardTree:  gettreestateReply.Orchard.Commitments.FinalState,
		IronwoodTree: gettreestateReply.Ironwood.Commitments.FinalState,
	}
	common.Log.Tracef("  return: %+v\n", r)
	return r, nil
}

func (s *lwdStreamer) GetLatestTreeState(ctx context.Context, in *walletrpc.Empty) (*walletrpc.TreeState, error) {
	common.Log.Debugf("gRPC GetLatestTreeState()\n")
	blockChainInfo, err := common.GetBlockChainInfo()
	if err != nil {
		return nil, status.Errorf(codes.Unavailable,
			"GetLatestTreeState: getblockchaininfo failed, error: %s", err.Error())
	}
	latestHeight := blockChainInfo.Blocks
	r, err := s.GetTreeState(ctx, &walletrpc.BlockID{Height: uint64(latestHeight)})
	if err == nil {
		common.Log.Tracef("  return: %+v\n", r)
	}
	return r, err
}

// GetTransaction returns the raw transaction bytes that are returned
// by the zcashd 'getrawtransaction' RPC.
func (s *lwdStreamer) GetTransaction(ctx context.Context, txf *walletrpc.TxFilter) (*walletrpc.RawTransaction, error) {
	common.Log.Debugf("gRPC GetTransaction(%+v)\n", txf)
	if txf.Hash != nil {
		txid, err := hash32.FromSlice(txf.Hash)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTransaction: transaction ID has invalid length: %d", len(txf.Hash))
		}
		// Convert from little endian to big endian.
		txidHex := hash32.Encode(hash32.Reverse(txid))
		txidJSON, err := json.Marshal(txidHex)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument,
				"GetTransaction: Cannot marshal txid: %s", err.Error())
		}

		params := []json.RawMessage{txidJSON, json.RawMessage("1")}
		result, rpcErr := common.RawRequest(ctx, "getrawtransaction", params)
		if rpcErr != nil {
			// Retain NotFound only for the backend's structured transaction
			// lookup error, not transport failures or other RPC errors.
			if errors.Is(rpcErr, context.Canceled) || errors.Is(rpcErr, context.DeadlineExceeded) {
				return nil, status.FromContextError(rpcErr).Err()
			}
			code := codes.Unknown
			var backendErr *btcjson.RPCError
			if errors.As(rpcErr, &backendErr) && backendErr.Code == btcjson.ErrRPCNoTxInfo {
				code = codes.NotFound
			}
			return nil, status.Errorf(code,
				"GetTransaction: getrawtransaction %s failed: %s", txidHex, rpcErr.Error())
		}
		tx, err := common.ParseRawTransaction(result)
		if err != nil {
			return nil, status.Errorf(codes.Internal,
				"GetTransaction: Cannot parse transaction: %s", err.Error())
		}
		common.Log.Tracef("  return: %+v\n", tx)
		return tx, err
	}

	if txf.Block != nil && txf.Block.Hash != nil {
		return nil, status.Error(codes.InvalidArgument,
			"GetTransaction: specify a txid, not a blockhash+num")
	}
	return nil, status.Error(codes.InvalidArgument,
		"GetTransaction: specify a txid")
}

// GetLightdInfo gets the LightWalletD (this server) info, and includes information
// it gets from its backend zcashd.
func (s *lwdStreamer) GetLightdInfo(ctx context.Context, in *walletrpc.Empty) (*walletrpc.LightdInfo, error) {
	lightdinfo, err := common.GetLightdInfo()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "GetLightdInfo failed: %s", err.Error())
	}
	return lightdinfo, err
}

// GetStandardFee returns the ZIP 317 marginal fee, in zatoshis per
// logical action, via the backend's `getstandardfee` JSON-RPC method.
func (s *lwdStreamer) GetStandardFee(ctx context.Context, in *walletrpc.Empty) (*walletrpc.StandardFee, error) {
	common.Log.Debugf("gRPC GetStandardFee(%+v)\n", in)
	result, err := common.RawRequest(ctx, "getstandardfee", []json.RawMessage{})
	if err != nil {
		// A backend without this RPC fails with JSON-RPC method-not-found.
		// Return Unimplemented (non-retryable), not Unavailable.
		var rpcErr *btcjson.RPCError
		if errors.As(err, &rpcErr) && rpcErr.Code == btcjson.ErrRPCMethodNotFound.Code {
			return nil, status.Errorf(codes.Unimplemented,
				"GetStandardFee: the backend does not support the getstandardfee RPC: %s", err.Error())
		}
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Errorf(codes.Unavailable,
			"GetStandardFee: getstandardfee failed: %s", err.Error())
	}
	var reply struct {
		StandardFee uint64 `json:"standard_fee"`
		Version     uint32 `json:"version"`
	}
	if err := json.Unmarshal(result, &reply); err != nil {
		return nil, status.Errorf(codes.Internal,
			"GetStandardFee: failed to parse getstandardfee reply: %s", err.Error())
	}
	if reply.StandardFee == 0 {
		// A sane backend never reports a zero fee.
		return nil, status.Error(codes.Internal,
			"GetStandardFee: the backend reported a zero standard fee")
	}
	return &walletrpc.StandardFee{
		FeeZat:           reply.StandardFee,
		EstimatorVersion: reply.Version,
	}, nil
}

// maxRawTxSize bounds the raw transaction bytes lightwalletd will forward to
// zcashd. A Zcash transaction cannot exceed the 2,000,000-byte block size
// limit, so anything larger is unminable by definition and there is no reason
// to spend memory expanding it or to make the backend parse it.
const maxRawTxSize = 2000000

// SendTransaction forwards raw transaction bytes to a zcashd instance over JSON-RPC
func (s *lwdStreamer) SendTransaction(ctx context.Context, rawtx *walletrpc.RawTransaction) (*walletrpc.SendResponse, error) {
	common.Log.Debugf("gRPC SendTransaction(%d bytes)\n", len(rawtx.GetData()))
	// sendrawtransaction "hexstring" ( allowhighfees )
	//
	// Submits raw transaction (binary) to local node and network.
	//
	// Result:
	// "hex"             (string) The transaction hash in hex

	// Verify rawtx
	if rawtx == nil || rawtx.Data == nil {
		return nil, status.Error(codes.InvalidArgument, "bad transaction data")
	}
	// Reject an oversized transaction before expanding it: the bytes below are
	// hex-encoded (doubling them) and JSON-marshalled before zcashd ever sees
	// them, so without this an unauthenticated client can force large
	// allocations here and parsing work in the backend with a transaction that
	// can never be mined (GHSA-6ppp-r2gc-9q6v).
	if len(rawtx.Data) > maxRawTxSize {
		return nil, status.Errorf(codes.InvalidArgument,
			"SendTransaction: transaction is too large: %d bytes (limit %d)",
			len(rawtx.Data), maxRawTxSize)
	}
	// Taken before the bytes are expanded (GHSA-xrx5-jc6q-9h8r).
	release, err := s.sendTxBudget.reserve(len(rawtx.Data))
	if err != nil {
		return nil, err
	}
	defer release()

	// Construct raw JSON-RPC params
	params := make([]json.RawMessage, 1)
	txJSON, err := json.Marshal(hex.EncodeToString(rawtx.Data))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "cannot marshal tx: %s", err.Error())
	}
	params[0] = txJSON
	result, rpcErr := common.RawRequest(ctx, "sendrawtransaction", params)

	var errCode int64
	var errMsg string

	// For some reason, the error responses are not JSON
	if rpcErr != nil {
		errParts := strings.SplitN(rpcErr.Error(), ":", 2)
		if len(errParts) < 2 {
			return nil, status.Errorf(codes.Unknown,
				"sendTransaction couldn't parse sendrawtransaction error code, error: %s", rpcErr.Error())
		}
		errMsg = strings.TrimSpace(errParts[1])
		errCode, err = strconv.ParseInt(errParts[0], 10, 32)
		if err != nil {
			// This should never happen. We can't panic here, but it's that class of error.
			// This is why we need integration testing to work better than regtest currently does. TODO.
			return nil, status.Errorf(codes.Unknown,
				"sendTransaction couldn't parse error code, error: %s", err.Error())
		}
	} else {
		// Return the transaction ID (txid) as hex string.
		errMsg = string(result)
	}

	// TODO these are called Error but they aren't at the moment.
	// A success will return code 0 and message txhash.
	r := &walletrpc.SendResponse{
		ErrorCode:    int32(errCode),
		ErrorMessage: errMsg,
	}
	common.Log.Tracef("  return: %+v\n", r)
	return r, nil
}

func getTaddressBalanceZcashdRpc(ctx context.Context, addressList []string) (*walletrpc.Balance, error) {
	// GHSA-x4m7-3gpp-xc36
	if len(addressList) > maxTaddrsPerRequest {
		return nil, status.Errorf(codes.ResourceExhausted,
			"getTaddressBalanceZcashdRpc: too many addresses (limit %d)", maxTaddrsPerRequest)
	}
	// Eliminate duplicate addresses; zcashd sums per list entry, so a repeated
	// address would otherwise inflate the balance it reports.
	// Validate every address before enforcing PQ capability so malformed or
	// wrong-network addresses always fail with InvalidArgument first.
	addresses := make([]string, 0)
	seen := make(map[string]struct{})
	sawPQ := false
	hasLegacy := false
	var unknownSchemeAddrs []string
	for _, addr := range addressList {
		canonical, isPQ, lock, err := parseAddress(addr)
		if err != nil {
			return nil, err
		}
		if isPQ {
			sawPQ = true
		} else {
			hasLegacy = true
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		addresses = append(addresses, canonical)
		if isPQ && lock.Scheme != pqBonsaiScheme {
			unknownSchemeAddrs = append(unknownSchemeAddrs, canonical)
		}
	}
	if sawPQ {
		if _, supported := common.PQSupport(); !supported {
			return nil, status.Error(codes.Unimplemented,
				"getTaddressBalanceZcashdRpc: the node does not support PQ addresses")
		}
	}
	params := make([]json.RawMessage, 1)
	addrList := &common.ZcashdRpcRequestGetaddressbalance{
		Addresses: addresses,
	}
	param, err := json.Marshal(addrList)
	if err != nil {
		return nil, err
	}
	params[0] = param

	result, rpcErr := common.RawRequest(ctx, "getaddressbalance", params)
	if rpcErr != nil {
		if backendRejectedUnsupportedPQScheme(rpcErr, hasLegacy, unknownSchemeAddrs) {
			return nil, status.Errorf(codes.Unimplemented,
				"getTaddressBalanceZcashdRpc: PQ scheme is not indexed by this server: %s", rpcErr.Error())
		}
		code := codes.Unknown
		switch {
		case strings.Contains(rpcErr.Error(), "Invalid address"):
			code = codes.InvalidArgument
		case strings.Contains(rpcErr.Error(), "No information available"):
			code = codes.NotFound
		}
		return nil, status.Errorf(code,
			"getTaddressBalanceZcashdRpc: getaddressbalance error: %s", rpcErr.Error())
	}
	var balanceReply common.ZcashdRpcReplyGetaddressbalance
	err = json.Unmarshal(result, &balanceReply)
	if err != nil {
		return nil, status.Errorf(codes.Unknown,
			"getTaddressBalanceZcashdRpc: failed to unmarshal getaddressbalance reply, error: %s", err.Error())
	}
	return &walletrpc.Balance{ValueZat: balanceReply.Balance}, nil
}

// GetTaddressBalance returns the total balance for a list of taddrs
func (s *lwdStreamer) GetTaddressBalance(ctx context.Context, addresses *walletrpc.AddressList) (*walletrpc.Balance, error) {
	common.Log.Debugf("gRPC GetTaddressBalance(%+v)\n", addresses)
	r, err := getTaddressBalanceZcashdRpc(ctx, addresses.Addresses)
	if err == nil {
		common.Log.Tracef("  return: %+v\n", r)
	}
	return r, err
}

// maxTaddrsPerRequest bounds the number of transparent addresses a single
// request may cause lightwalletd to process, across the transparent-address
// gRPC methods. Without a cap, an unauthenticated client can drive unbounded
// memory growth and backend work: GetTaddressBalanceStream accumulates
// streamed addresses until the process is OOM-killed, and GetAddressUtxos
// forwards the whole list to zcashd and materializes the full result before
// applying client-side limits. Generous for any legitimate wallet
// (GHSA-x4m7-3gpp-xc36).
const maxTaddrsPerRequest = 10000

// GetTaddressBalanceStream returns the total balance for a list of taddrs
func (s *lwdStreamer) GetTaddressBalanceStream(addresses walletrpc.CompactTxStreamer_GetTaddressBalanceStreamServer) error {
	common.Log.Debugf("gRPC GetTaddressBalanceStream(%+v)\n", addresses)
	addressList := make([]string, 0)
	for {
		addr, err := addresses.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return status.Errorf(codes.Internal, "GetTaddressBalanceStream Recv error: %s", err.Error())
		}
		// Validate syntax/network and bound each address as it arrives, rather
		// than accumulating unbounded, unvalidated input (GHSA-x4m7-3gpp-xc36).
		// Defer PQ capability enforcement to getTaddressBalanceZcashdRpc so
		// malformed or wrong-network addresses always fail with InvalidArgument
		// before Unimplemented.
		address, _, _, err := parseAddress(addr.Address)
		if err != nil {
			return err
		}
		if len(addressList) >= maxTaddrsPerRequest {
			return status.Errorf(codes.ResourceExhausted,
				"GetTaddressBalanceStream: too many addresses (limit %d)", maxTaddrsPerRequest)
		}
		addressList = append(addressList, address)
	}
	balance, err := getTaddressBalanceZcashdRpc(addresses.Context(), addressList)
	if err != nil {
		return err
	}
	addresses.SendAndClose(balance)
	common.Log.Tracef("  return: %+v\n", balance)
	return nil
}

func (s *lwdStreamer) GetMempoolStream(_empty *walletrpc.Empty, resp walletrpc.CompactTxStreamer_GetMempoolStreamServer) error {
	common.Log.Debugf("gRPC GetMempoolStream()\n")
	err := common.GetMempool(resp.Context(), func(tx *walletrpc.RawTransaction) error {
		return resp.Send(tx)
	})
	// Backend errors would otherwise reach the client as Unknown.
	if _, ok := status.FromError(err); !ok && !errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) {
		err = status.Errorf(codes.Internal, "GetMempoolStream: %s", err)
	}
	return err
}

// Key is 32-byte txid (as a 64-character string), data is pointer to compact tx
// if the tx has shielded parts, or else it will be a null tx, including a zero-length
// txid. (We do need these entries in the map so we don't fetch the tx again.)
var mempoolMap *map[string]*walletrpc.CompactTx

// Txids in big-endian hex (from the backend)
var mempoolList []string

// Time of the last refresh that published a new copy of the mempool.
var lastMempool time.Time

// mempoolRefreshing is set while one call refreshes the mempool, so others
// serve the cached copy rather than refreshing too.
var mempoolRefreshing bool

// mempoolRefreshTimeout bounds a refresh, which no client can cancel.
var mempoolRefreshTimeout = 30 * time.Second

// mempoolPartial holds what a timed-out refresh fetched, unpublished, so the
// next refresh can carry on from there. Only the refresher uses it.
var mempoolPartial map[string]*walletrpc.CompactTx

// maxExcludeTxidSuffixes bounds the exclude list a client may send to
// GetMempoolTx. The list names transactions the caller already has, so it is
// only ever useful up to the size of the mempool itself; this cap sits well
// above the number of transactions zcashd's default mempool can hold.
const maxExcludeTxidSuffixes = 20000

func (s *lwdStreamer) GetMempoolTx(exclude *walletrpc.GetMempoolTxRequest, resp walletrpc.CompactTxStreamer_GetMempoolTxServer) error {
	common.Log.Debugf("gRPC GetMempoolTx(%+v)\n", exclude)
	// Each suffix is length-checked below, but the number of them was not
	// bounded, so a client could submit a huge list and make the server
	// allocate, hex-encode and sort all of it -- historically while holding
	// s.mutex, and even when the mempool was empty and the response would be
	// empty too (GHSA-4hp3-3494-3f2m). The cap is comfortably larger than the
	// number of transactions zcashd's default mempool can hold, so an exclude
	// list beyond it cannot describe a useful set in any case.
	if len(exclude.ExcludeTxidSuffixes) > maxExcludeTxidSuffixes {
		return status.Errorf(codes.InvalidArgument,
			"GetMempoolTx: too many exclude txid suffixes: %d (limit %d)",
			len(exclude.ExcludeTxidSuffixes), maxExcludeTxidSuffixes)
	}
	for i := 0; i < len(exclude.ExcludeTxidSuffixes); i++ {
		if len(exclude.ExcludeTxidSuffixes[i]) > 32 {
			return status.Errorf(codes.InvalidArgument, "exclude txid %d is larger than 32 bytes", i)
		}
	}
	exclude.PoolTypes = common.CanonicalPoolTypes(exclude.PoolTypes)
	if err := common.ValidatePoolTypes(exclude.PoolTypes); err != nil {
		return err
	}
	if slices.Contains(exclude.PoolTypes, walletrpc.PoolType_PQ_TRANSPARENT) {
		if !common.PQCompactSupport() {
			return status.Error(codes.Unimplemented,
				"GetMempoolTx: post-quantum transparent pool is not supported by this server")
		}
	}
	if len(exclude.PoolTypes) == 0 {
		// Return all shielded pools when no explicit pool filter is requested.
		exclude.PoolTypes = []walletrpc.PoolType{
			walletrpc.PoolType_SAPLING,
			walletrpc.PoolType_ORCHARD,
			walletrpc.PoolType_IRONWOOD,
		}
	}
	// Transform the exclude list before taking the mutex: it depends only on
	// the request, so doing it in the critical section would let one caller's
	// large list stall every other GetMempoolTx caller (GHSA-4hp3-3494-3f2m).
	excludeHex := make([]string, len(exclude.ExcludeTxidSuffixes))
	for i := range exclude.ExcludeTxidSuffixes {
		rev := make([]byte, len(exclude.ExcludeTxidSuffixes[i]))
		for j := range rev {
			rev[j] = exclude.ExcludeTxidSuffixes[i][len(exclude.ExcludeTxidSuffixes[i])-j-1]
		}
		excludeHex[i] = hex.EncodeToString(rev)
	}

	// Hold the mutex only long enough to decide whether this call refreshes
	// the cache, and to snapshot it.
	streamCtx := resp.Context()
	s.mutex.Lock()
	refresh := !mempoolRefreshing && time.Since(lastMempool).Seconds() >= 2
	if refresh {
		mempoolRefreshing = true
	}
	cachedList := mempoolList
	var cachedMap map[string]*walletrpc.CompactTx
	if mempoolMap != nil {
		cachedMap = *mempoolMap
	}
	s.mutex.Unlock()

	if refresh {
		// The refresh is shared, so a caller's cancel mustn't discard it.
		type result struct {
			list []string
			m    map[string]*walletrpc.CompactTx
			err  error
		}
		done := make(chan result, 1)
		go func() {
			list, m, err := s.refreshMempoolTx(context.WithoutCancel(streamCtx), cachedMap)
			done <- result{list, m, err}
		}()
		select {
		case r := <-done:
			if r.err != nil {
				return r.err
			}
			cachedList, cachedMap = r.list, r.m
		case <-streamCtx.Done():
			return status.FromContextError(streamCtx.Err()).Err()
		}
	}
	for _, txid := range MempoolFilter(cachedList, excludeHex) {
		ctx, ok := cachedMap[txid]
		if !ok {
			// The transaction was in getrawmempool's reply but its
			// getrawtransaction failed (it may have been mined or evicted
			// in between); it will be picked up on the next refresh.
			continue
		}
		if ftx := common.FilterTxPool(ctx, exclude.PoolTypes); ftx != nil {
			err := resp.Send(ftx)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// refreshMempoolTx fetches and publishes a new copy of the mempool. The
// caller must have set mempoolRefreshing.
func (s *lwdStreamer) refreshMempoolTx(ctx context.Context, cachedMap map[string]*walletrpc.CompactTx) ([]string, map[string]*walletrpc.CompactTx, error) {
	ctx, cancel := context.WithTimeout(ctx, mempoolRefreshTimeout)
	defer cancel()
	// Only a published refresh moves lastMempool (GHSA-w64p-hjp5-3mj7).
	refreshStart := time.Now()
	known := make(map[string]*walletrpc.CompactTx, len(cachedMap)+len(mempoolPartial))
	maps.Copy(known, cachedMap)
	maps.Copy(known, mempoolPartial)
	list, m, err := fetchMempoolTx(ctx, known)
	mempoolPartial = nil
	if err != nil {
		mempoolPartial = m
	}
	s.mutex.Lock()
	if err == nil {
		mempoolList = list
		mempoolMap = &m
		lastMempool = refreshStart
	}
	mempoolRefreshing = false
	s.mutex.Unlock()
	return list, m, err
}

func fetchMempoolTx(ctx context.Context, cachedMap map[string]*walletrpc.CompactTx) ([]string, map[string]*walletrpc.CompactTx, error) {
	// Refresh our copy of the mempool.
	params := make([]json.RawMessage, 0)
	result, rpcErr := common.RawRequest(ctx, "getrawmempool", params)
	if rpcErr != nil {
		return nil, nil, status.Errorf(codes.Internal, "GetMempoolTx: getrawmempool error: %s", rpcErr.Error())
	}
	var newmempoolList []string
	err := json.Unmarshal(result, &newmempoolList)
	if err != nil {
		return nil, nil, status.Errorf(codes.Unknown,
			"GetMempoolTx: failed to unmarshal getrawmempool reply, error: %s", err.Error())
	}
	newmempoolMap := make(map[string]*walletrpc.CompactTx)
	for _, txidstr := range newmempoolList {
		if err := ctx.Err(); err != nil {
			return nil, newmempoolMap, status.FromContextError(err).Err()
		}
		if ctx, ok := cachedMap[txidstr]; ok {
			// This ctx has already been fetched, copy pointer to it.
			newmempoolMap[txidstr] = ctx
			continue
		}
		txidJSON, err := json.Marshal(txidstr)
		if err != nil {
			return nil, nil, status.Errorf(codes.Unknown,
				"GetMempoolTx: failed to marshal txid, error: %s", err.Error())
		}
		// The "0" is because we only need the raw hex, which is returned as
		// just a hex string, and not even a json string (with quotes).
		params := []json.RawMessage{txidJSON, json.RawMessage("0")}
		result, rpcErr := common.RawRequest(ctx, "getrawtransaction", params)
		if rpcErr != nil {
			// An aborted refresh must not publish a copy missing the rest.
			if err := ctx.Err(); err != nil {
				return nil, newmempoolMap, status.FromContextError(err).Err()
			}
			// Not an error; mempool transactions can disappear
			continue
		}
		tx, err := parseMempoolTx(txidstr, result)
		if err != nil {
			// One bad reply mustn't fail every refresh; it's retried next time.
			common.Log.WithField("txid", txidstr).Warn("GetMempoolTx: skipping transaction: ", err)
			continue
		}
		newmempoolMap[txidstr] = tx.ToCompact( /* index */ 0)
	}
	return newmempoolList, newmempoolMap, nil
}

// parseMempoolTx decodes a getrawtransaction reply for txidstr.
func parseMempoolTx(txidstr string, result json.RawMessage) (*parser.Transaction, error) {
	// strip the quotes
	var txStr string
	if err := json.Unmarshal(result, &txStr); err != nil {
		return nil, fmt.Errorf("failed to unmarshal getrawtransaction reply: %w", err)
	}
	txBytes, err := hex.DecodeString(txStr)
	if err != nil {
		return nil, fmt.Errorf("failed to decode getrawtransaction reply: %w", err)
	}
	tx := parser.NewTransaction()
	txdata, err := tx.ParseFromSlice(txBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse getrawtransaction reply: %w", err)
	}
	if len(txdata) > 0 {
		return nil, errors.New("extra data deserializing transaction")
	}
	txidBigEndian, err := hash32.Decode(txidstr)
	if err != nil {
		return nil, fmt.Errorf("failed to decode txid: %w", err)
	}
	// convert from big endian bytes to little endian and set as the txid
	tx.SetTxID(hash32.Reverse(txidBigEndian))
	return tx, nil
}

// Return the subset of items that aren't excluded, but
// if more than one item matches an exclude entry, return
// all those items. The arguments are not modified: GetMempoolTx passes the
// shared mempoolList, which it reads without holding s.mutex.
func MempoolFilter(items, exclude []string) []string {
	items = slices.Clone(items)
	exclude = slices.Clone(exclude)
	slices.Sort(items)
	slices.Sort(exclude)
	// Determine how many items match each exclude item.
	nmatches := make([]int, len(exclude))
	// is the exclude string less than the item string?
	lessthan := func(e, i string) bool {
		l := min(len(e), len(i))
		return e < i[0:l]
	}
	ei := 0
	for _, item := range items {
		for ei < len(exclude) && lessthan(exclude[ei], item) {
			ei++
		}
		match := ei < len(exclude) && strings.HasPrefix(item, exclude[ei])
		if match {
			nmatches[ei]++
		}
	}

	// Add each item that isn't uniquely excluded to the results.
	tosend := make([]string, 0)
	ei = 0
	for _, item := range items {
		for ei < len(exclude) && lessthan(exclude[ei], item) {
			ei++
		}
		match := ei < len(exclude) && strings.HasPrefix(item, exclude[ei])
		if !match || nmatches[ei] > 1 {
			tosend = append(tosend, item)
		}
	}
	return tosend
}

func getAddressUtxos(ctx context.Context, arg *walletrpc.GetAddressUtxosArg, f func(*walletrpc.GetAddressUtxosReply) error) error {
	// GHSA-x4m7-3gpp-xc36
	if len(arg.Addresses) > maxTaddrsPerRequest {
		return status.Errorf(codes.ResourceExhausted,
			"getAddressUtxos: too many addresses (limit %d)", maxTaddrsPerRequest)
	}
	// Eliminate duplicate addresses; returned UTXO set doesn't change.
	// Validate every address before enforcing PQ capability so malformed or
	// wrong-network addresses always fail with InvalidArgument first.
	addresses := make([]string, 0)
	seen := make(map[string]struct{})
	sawPQ := false
	hasLegacy := false
	var unknownSchemeAddrs []string
	for _, a := range arg.Addresses {
		canonical, isPQ, lock, err := parseAddress(a)
		if err != nil {
			return err
		}
		if isPQ {
			sawPQ = true
		} else {
			hasLegacy = true
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		addresses = append(addresses, canonical)
		if isPQ && lock.Scheme != pqBonsaiScheme {
			unknownSchemeAddrs = append(unknownSchemeAddrs, canonical)
		}
	}
	if sawPQ {
		if _, supported := common.PQSupport(); !supported {
			return status.Error(codes.Unimplemented,
				"getAddressUtxos: the node does not support PQ addresses")
		}
	}
	addrList := &common.ZcashdRpcRequestGetaddressutxos{
		Addresses:   addresses,
		StartHeight: arg.StartHeight,
		MaxEntries:  arg.MaxEntries,
	}
	param, err := json.Marshal(addrList)
	if err != nil {
		return status.Errorf(codes.Unknown,
			"getAddressUtxos: failed to marshal addrList, error: %s", err.Error())
	}
	params := []json.RawMessage{param}
	result, rpcErr := common.RawRequest(ctx, "getaddressutxos", params)
	if rpcErr != nil {
		if backendRejectedUnsupportedPQScheme(rpcErr, hasLegacy, unknownSchemeAddrs) {
			return status.Errorf(codes.Unimplemented,
				"getAddressUtxos: PQ scheme is not indexed by this server: %s", rpcErr.Error())
		}
		code := codes.Unknown
		switch {
		case strings.Contains(rpcErr.Error(), "Invalid address"):
			code = codes.InvalidArgument
		case strings.Contains(rpcErr.Error(), "No information available"):
			code = codes.NotFound
		}
		return status.Errorf(code,
			"getAddressUtxos: getaddressutxos error: %s", rpcErr.Error())
	}
	var utxosReply []common.ZcashdRpcReplyGetaddressutxos
	err = json.Unmarshal(result, &utxosReply)
	if err != nil {
		return status.Errorf(codes.InvalidArgument,
			"getAddressUtxos: failed to unmarshal getaddressutxos reply, error: %s", err.Error())
	}
	n := 0
	for _, utxo := range utxosReply {
		// Re-apply the limits; a backend that ignored them sent everything.
		if uint64(utxo.Height) < arg.StartHeight {
			continue
		}
		n++
		if arg.MaxEntries > 0 && uint32(n) > arg.MaxEntries {
			break
		}

		if utxo.OutputIndex < 0 || utxo.OutputIndex > math.MaxInt32 {
			return status.Errorf(codes.DataLoss,
				"getAddressUtxos: output index %d out of int32 range", utxo.OutputIndex)
		}
		txidBigEndian, err := hash32.Decode(utxo.Txid)
		if err != nil {
			return status.Errorf(codes.Internal,
				"getAddressUtxos: failed decode txid, error: %s", err.Error())
		}
		// When expressed as bytes, a txid must be little-endian.
		reply := &walletrpc.GetAddressUtxosReply{
			Address:  utxo.Address,
			Txid:     hash32.ToSlice(hash32.Reverse(txidBigEndian)),
			Index:    int32(utxo.OutputIndex),
			ValueZat: int64(utxo.Satoshis),
			Height:   uint64(utxo.Height),
		}
		// A PQ coin has no script; its address holds its lock.
		if hrp, lock, err := pqaddress.Decode(utxo.Address); err == nil {
			reply.Address = pqaddress.Encode(hrp, lock)
			reply.Pq = &walletrpc.PqOutputData{
				Format:     uint32(lock.Format),
				Scheme:     uint32(lock.Scheme),
				Commitment: lock.Commitment[:],
			}
		} else if reply.Script, err = hex.DecodeString(utxo.Script); err != nil {
			return status.Errorf(codes.Internal,
				"getAddressUtxos: failed decode utxo script, error: %s", err.Error())
		}
		err = f(reply)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *lwdStreamer) GetAddressUtxos(ctx context.Context, arg *walletrpc.GetAddressUtxosArg) (*walletrpc.GetAddressUtxosReplyList, error) {
	common.Log.Debugf("gRPC GetAddressUtxos(%+v)\n", arg)
	addressUtxos := make([]*walletrpc.GetAddressUtxosReply, 0)
	err := getAddressUtxos(ctx, arg, func(utxo *walletrpc.GetAddressUtxosReply) error {
		addressUtxos = append(addressUtxos, utxo)
		return nil
	})
	if err != nil {
		return nil, err
	}
	r := &walletrpc.GetAddressUtxosReplyList{AddressUtxos: addressUtxos}
	common.Log.Tracef("  return: %+v\n", r)
	return r, nil
}

func (s *lwdStreamer) GetSubtreeRoots(arg *walletrpc.GetSubtreeRootsArg, resp walletrpc.CompactTxStreamer_GetSubtreeRootsServer) error {
	common.Log.Debugf("gRPC GetSubtreeRoots(%+v)\n", arg)
	if common.DarksideEnabled {
		return common.DarksideGetSubtreeRoots(arg, resp)
	}
	switch arg.ShieldedProtocol {
	case walletrpc.ShieldedProtocol_sapling:
	case walletrpc.ShieldedProtocol_orchard:
	case walletrpc.ShieldedProtocol_ironwood:
		break
	default:
		// A bare error would reach the client as codes.Unknown, which wallets retry.
		return status.Errorf(codes.InvalidArgument,
			"GetSubtreeRoots: unrecognized shielded protocol: %s", arg.ShieldedProtocol)
	}
	protocol, err := json.Marshal(arg.ShieldedProtocol.String())
	if err != nil {
		return status.Errorf(codes.InvalidArgument,
			"GetSubtreeRoots: bad shielded protocol specifier error: %s", err.Error())
	}
	startIndexJSON, err := json.Marshal(arg.StartIndex)
	if err != nil {
		return status.Errorf(codes.InvalidArgument,
			"GetSubtreeRoots: bad startIndex, error: %s", err.Error())
	}
	params := []json.RawMessage{
		protocol,
		startIndexJSON,
	}
	if arg.MaxEntries > 0 {
		maxEntriesJSON, err := json.Marshal(arg.MaxEntries)
		if err != nil {
			return status.Errorf(codes.InvalidArgument,
				"GetSubtreeRoots: bad maxEntries, error: %s", err.Error())
		}
		params = append(params, maxEntriesJSON)
	}
	result, rpcErr := common.RawRequest(resp.Context(), "z_getsubtreesbyindex", params)
	if rpcErr != nil {
		return status.Errorf(codes.InvalidArgument,
			"GetSubtreeRoots: z_getsubtreesbyindex, error: %s", rpcErr.Error())
	}
	var reply common.ZcashdRpcReplyGetsubtreebyindex
	err = json.Unmarshal(result, &reply)
	if err != nil {
		return status.Errorf(codes.Unknown,
			"GetSubtreeRoots: failed to unmarshal z_getsubtreesbyindex reply, error: %s", err.Error())
	}
	for i := 0; i < len(reply.Subtrees); i++ {
		if err := resp.Context().Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		subtree := reply.Subtrees[i]
		block, err := common.GetBlock(resp.Context(), s.cache, subtree.End_height)
		if block == nil {
			// It may be worth trying to determine a more specific error code
			return status.Error(codes.Internal, err.Error())
		}
		roothash, err := hex.DecodeString(subtree.Root)
		if err != nil {
			return status.Errorf(codes.Internal,
				"GetSubtreeRoots: failed to decode subtree.Root %s, error: %s", subtree.Root, err.Error())
		}
		blockHash, err := hash32.ReverseSlice(block.Hash)
		if err != nil {
			return status.Errorf(codes.Internal,
				"GetSubtreeRoots: bad block hash at height %d, error: %s", block.Height, err.Error())
		}
		r := walletrpc.SubtreeRoot{
			RootHash:              roothash,
			CompletingBlockHash:   blockHash,
			CompletingBlockHeight: block.Height,
		}
		err = resp.Send(&r)
		if err != nil {
			return err
		}
	}
	return nil // success
}

func (s *lwdStreamer) GetAddressUtxosStream(arg *walletrpc.GetAddressUtxosArg, resp walletrpc.CompactTxStreamer_GetAddressUtxosStreamServer) error {
	common.Log.Debugf("gRPC GetAddressUtxosStream(%+v)\n", arg)
	err := getAddressUtxos(resp.Context(), arg, func(utxo *walletrpc.GetAddressUtxosReply) error {
		return resp.Send(utxo)
	})
	if err != nil {
		return err
	}
	return nil
}

// This rpc is used only for testing.
var concurrent int64

func (s *lwdStreamer) Ping(ctx context.Context, in *walletrpc.Duration) (*walletrpc.PingResponse, error) {
	// This gRPC allows the client to create an arbitrary number of
	// concurrent threads, which could run the server out of resources,
	// so only allow if explicitly enabled.
	if !s.pingEnable {
		return nil, status.Errorf(codes.FailedPrecondition,
			"Ping not enabled, start lightwalletd with --ping-very-insecure")
	}
	var response walletrpc.PingResponse
	response.Entry = atomic.AddInt64(&concurrent, 1)
	time.Sleep(time.Duration(in.IntervalUs) * time.Microsecond)
	response.Exit = atomic.AddInt64(&concurrent, -1)
	return &response, nil
}

var (
	hexRegexp   = regexp.MustCompile(`\A[a-fA-F0-9]+\z`)
	alnumRegexp = regexp.MustCompile(`\A[a-zA-Z0-9]+\z`)
)

// SetMetaState lets the test driver control some GetLightdInfo values.
func (s *DarksideStreamer) Reset(ctx context.Context, ms *walletrpc.DarksideMetaState) (*walletrpc.Empty, error) {
	if !hexRegexp.MatchString(ms.BranchID) {
		return nil, status.Errorf(codes.InvalidArgument,
			"Reset: invalid BranchID (must be hex): %s", ms.BranchID)
	}

	if !alnumRegexp.MatchString(ms.ChainName) {
		return nil, status.Errorf(codes.InvalidArgument,
			"Reset: invalid ChainName (must be alphanumeric): %s", ms.ChainName)
	}
	err := common.DarksideReset(
		int(ms.SaplingActivation),
		ms.BranchID,
		ms.ChainName,
		ms.StartSaplingCommitmentTreeSize,
		ms.StartOrchardCommitmentTreeSize,
		ms.StartIronwoodCommitmentTreeSize,
	)
	if err != nil {
		common.Log.Fatal("Reset failed, error: ", err.Error())
	}
	mempoolMap = nil
	mempoolList = nil
	return &walletrpc.Empty{}, nil
}

func (s *DarksideStreamer) Stop(ctx context.Context, _ *walletrpc.Empty) (*walletrpc.Empty, error) {
	common.Log.Info("Stopping by gRPC request")
	go func() {
		// minor improvement: let the successful reply gets back to the client
		// (otherwise it looks like the Stop request failed when it didn't)
		common.Time.Sleep(1 * time.Second)
		os.Exit(0)
	}()
	return &walletrpc.Empty{}, nil
}

// StageBlocksStream accepts a list of blocks from the wallet test code,
// and makes them available to present from the mock zcashd's GetBlock rpc.
func (s *DarksideStreamer) StageBlocksStream(blocks walletrpc.DarksideStreamer_StageBlocksStreamServer) error {
	for {
		b, err := blocks.Recv()
		if err == io.EOF {
			blocks.SendAndClose(&walletrpc.Empty{})
			return nil
		}
		if err != nil {
			return err
		}
		common.DarksideStageBlockStream(b.Block)
	}
}

// StageBlocks loads blocks from the given URL to the staging area.
func (s *DarksideStreamer) StageBlocks(ctx context.Context, u *walletrpc.DarksideBlocksURL) (*walletrpc.Empty, error) {
	if err := common.DarksideStageBlocks(u.Url); err != nil {
		return nil, status.Errorf(codes.Unknown,
			"StageBlocks: DarksideStageBlocks failed, error: %s", err.Error())
	}
	return &walletrpc.Empty{}, nil
}

// StageBlocksCreate stages a set of synthetic (manufactured on the fly) blocks.
func (s *DarksideStreamer) StageBlocksCreate(ctx context.Context, e *walletrpc.DarksideEmptyBlocks) (*walletrpc.Empty, error) {
	if err := common.DarksideStageBlocksCreate(e.Height, e.Nonce, e.Count); err != nil {
		return nil, status.Errorf(codes.Unknown,
			"StageBlocksCreate: DarksideStageBlocksCreate failed, error: %s", err.Error())
	}
	return &walletrpc.Empty{}, nil
}

// StageTransactionsStream adds the given transactions to the staging area.
func (s *DarksideStreamer) StageTransactionsStream(tx walletrpc.DarksideStreamer_StageTransactionsStreamServer) error {
	// My current thinking is that this should take a JSON array of {height, txid}, store them,
	// then DarksideAddBlock() would "inject" transactions into blocks as its storing
	// them (remembering to update the header so the block hash changes).
	for {
		transaction, err := tx.Recv()
		if err == io.EOF {
			tx.SendAndClose(&walletrpc.Empty{})
			return nil
		}
		if err != nil {
			return status.Errorf(codes.Unknown,
				"StageTransactionsStream: Recv failed, error: %s", err.Error())
		}
		err = common.DarksideStageTransaction(int(transaction.Height), transaction.Data)
		if err != nil {
			return status.Errorf(codes.Unknown,
				"StageTransactionsStream: DarksideStageTransaction failed, error: %s", err.Error())
		}
	}
}

// StageTransactions loads blocks from the given URL to the staging area.
func (s *DarksideStreamer) StageTransactions(ctx context.Context, u *walletrpc.DarksideTransactionsURL) (*walletrpc.Empty, error) {
	if err := common.DarksideStageTransactionsURL(int(u.Height), u.Url); err != nil {
		return nil, status.Errorf(codes.Unknown,
			"StageTransactions: DarksideStageTransactionsURL failed, error: %s", err.Error())
	}
	return &walletrpc.Empty{}, nil
}

// ApplyStaged merges all staged transactions into staged blocks and all staged blocks into the active blockchain.
func (s *DarksideStreamer) ApplyStaged(ctx context.Context, h *walletrpc.DarksideHeight) (*walletrpc.Empty, error) {
	return &walletrpc.Empty{}, common.DarksideApplyStaged(int(h.Height))
}

// GetIncomingTransactions returns the transactions that were submitted via SendTransaction().
func (s *DarksideStreamer) GetIncomingTransactions(in *walletrpc.Empty, resp walletrpc.DarksideStreamer_GetIncomingTransactionsServer) error {
	// Get all of the incoming transactions we're received via SendTransaction()
	for _, txBytes := range common.DarksideGetIncomingTransactions() {
		err := resp.Send(&walletrpc.RawTransaction{Data: txBytes, Height: 0})
		if err != nil {
			return err
		}
	}
	return nil
}

// ClearIncomingTransactions empties the incoming transaction list.
func (s *DarksideStreamer) ClearIncomingTransactions(ctx context.Context, e *walletrpc.Empty) (*walletrpc.Empty, error) {
	common.DarksideClearIncomingTransactions()
	return &walletrpc.Empty{}, nil
}

// AddAddressUtxo adds a UTXO which will be returned by GetAddressUtxos() (above)
func (s *DarksideStreamer) AddAddressUtxo(ctx context.Context, arg *walletrpc.GetAddressUtxosReply) (*walletrpc.Empty, error) {
	txid, err := hash32.FromSlice(arg.Txid)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument,
			"AddAddressUtxo: transaction ID has invalid length: %d", len(arg.Txid))
	}
	utxosReply := common.ZcashdRpcReplyGetaddressutxos{
		Address:     arg.Address,
		Txid:        hash32.Encode(hash32.Reverse(txid)),
		OutputIndex: int64(arg.Index),
		Script:      hex.EncodeToString(arg.Script),
		Satoshis:    uint64(arg.ValueZat),
		Height:      int(arg.Height),
	}
	err = common.DarksideAddAddressUtxo(utxosReply)
	if err != nil {
		return nil, status.Errorf(codes.Unknown,
			"AddAddressUtxo: DarksideAddAddressUtxo failed, error: %s", err.Error())
	}
	return &walletrpc.Empty{}, nil
}

// ClearAddressUtxo removes the list of cached utxo entries
func (s *DarksideStreamer) ClearAddressUtxo(ctx context.Context, arg *walletrpc.Empty) (*walletrpc.Empty, error) {
	err := common.DarksideClearAddressUtxos()
	return &walletrpc.Empty{}, err
}

// AddAddressTransaction adds a (address, transaction, height) entry returned by GetTaddressTransactions
func (s *DarksideStreamer) AddAddressTransaction(ctx context.Context, arg *walletrpc.DarksideAddressTransaction) (*walletrpc.Empty, error) {
	err := common.DarksideAddAddressTransaction(arg)
	if err != nil {
		return nil, status.Errorf(codes.Unknown, "AddAddressTransaction failed: %s", err.Error())
	}
	return &walletrpc.Empty{}, nil
}

// ClearAddressTransactions clears the list of address transaction entries
func (s *DarksideStreamer) ClearAddressTransactions(ctx context.Context, arg *walletrpc.Empty) (*walletrpc.Empty, error) {
	err := common.DarksideClearAddressTransactions()
	return &walletrpc.Empty{}, err
}

// Adds a tree state to the cached tree states
func (s *DarksideStreamer) AddTreeState(ctx context.Context, arg *walletrpc.TreeState) (*walletrpc.Empty, error) {
	tree := common.DarksideTreeState{
		Network:      arg.Network,
		Height:       arg.Height,
		Hash:         arg.Hash,
		Time:         arg.Time,
		SaplingTree:  arg.SaplingTree,
		OrchardTree:  arg.OrchardTree,
		IronwoodTree: arg.IronwoodTree,
	}
	err := common.DarksideAddTreeState(tree)

	return &walletrpc.Empty{}, err
}

// removes a TreeState from the cache if present
func (s *DarksideStreamer) RemoveTreeState(ctx context.Context, arg *walletrpc.BlockID) (*walletrpc.Empty, error) {
	err := common.DarksideRemoveTreeState(arg)
	if err != nil {
		return nil, status.Errorf(codes.Unknown,
			"RemoveTreeState: DarksideRemoveTreeState failed, error: %s", err.Error())
	}
	return &walletrpc.Empty{}, err
}

// Clears all the TreeStates present in the cache.
func (s *DarksideStreamer) ClearAllTreeStates(ctx context.Context, arg *walletrpc.Empty) (*walletrpc.Empty, error) {
	err := common.DarksideClearAllTreeStates()
	if err != nil {
		return nil, status.Errorf(codes.Unknown,
			"ClearAllTreeStates: DarksideClearAllTreeStates failed, error: %s", err.Error())
	}
	return &walletrpc.Empty{}, err
}

func (s *DarksideStreamer) SetSubtreeRoots(ctx context.Context, arg *walletrpc.DarksideSubtreeRoots) (*walletrpc.Empty, error) {
	err := common.DarksideSetSubtreeRoots(arg)
	if err != nil {
		return nil, status.Errorf(codes.Unknown,
			"SetSubtreeRoots: DarksideSetSubtreeRoots failed, error: %s", err.Error())
	}
	return &walletrpc.Empty{}, err
}
