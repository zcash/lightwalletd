// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package common

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/pqaddress"
)

// PQProbeInterval is the time between two probes of the node's post-quantum
// (PQ) address support.
const PQProbeInterval = time.Minute

// pqSupport caches whether the node accepts PQ addresses in its address RPCs,
// and the human-readable part (HRP) of PQ addresses on the served chain.
var pqSupport struct {
	sync.Mutex
	hrp       string
	supported bool
}

// PQSupport returns the HRP of PQ addresses on the served chain, and whether
// the node accepts PQ addresses.
func PQSupport() (hrp string, supported bool) {
	pqSupport.Lock()
	defer pqSupport.Unlock()
	if pqSupport.hrp == "" {
		return pqaddress.HRPTestnet, pqSupport.supported
	}
	return pqSupport.hrp, pqSupport.supported
}

// SetPQSupport sets the cached PQ support. Darkside mode and tests use it.
func SetPQSupport(hrp string, supported bool) {
	pqSupport.Lock()
	defer pqSupport.Unlock()
	pqSupport.hrp = hrp
	pqSupport.supported = supported
}

// pqCompactSupport records whether this server extracts and serves
// CompactTx.pqVin and CompactTx.pqVout for v7 transactions in GetBlock,
// GetBlockRange, and GetMempoolTx. It defaults to true (disabled == false)
// because lightwalletd's v7 parser always populates compact PQ fields and
// NewBlockCache rebuilds stale pre-PQ on-disk caches via cacheFormatVersion.
var pqCompactSupport struct {
	sync.Mutex
	disabled bool
}

// PQCompactSupport reports whether compact PQ scanning (PoolType.PQ_TRANSPARENT
// and CompactTx.pqVin/pqVout) is enabled on this server.
func PQCompactSupport() bool {
	pqCompactSupport.Lock()
	defer pqCompactSupport.Unlock()
	return !pqCompactSupport.disabled
}

// SetPQCompactSupport overrides compact PQ support. Tests use it to verify
// PQ_TRANSPARENT UNIMPLEMENTED gating and GetBlockRangeNullifiers stripping.
func SetPQCompactSupport(supported bool) {
	pqCompactSupport.Lock()
	defer pqCompactSupport.Unlock()
	pqCompactSupport.disabled = !supported
}

// ProbePQSupport checks the three node RPCs behind the six transparent
// address methods with a format-0 Bonsai key. This checks capability, not
// index height. Only invalid-address and method-not-found errors clear
// support; transient errors leave the cached answer unchanged.
func ProbePQSupport(ctx context.Context, chain string) error {
	hrp := pqaddress.HRPForChain(chain)
	pqSupport.Lock()
	if pqSupport.hrp == "" {
		pqSupport.hrp = hrp
	}
	pqSupport.Unlock()

	addresses := []string{pqaddress.Encode(hrp, pqaddress.Lock{Format: 0, Scheme: 1})}
	for _, probe := range []struct {
		method  string
		request any
	}{
		{"getaddressbalance", ZcashdRpcRequestGetaddressbalance{Addresses: addresses}},
		{"getaddresstxids", ZcashdRpcRequestGetaddresstxids{Addresses: addresses, Start: 1, End: 1}},
		{"getaddressutxos", ZcashdRpcRequestGetaddressutxos{Addresses: addresses, StartHeight: 1, MaxEntries: 1}},
	} {
		param, err := json.Marshal(probe.request)
		if err != nil {
			return err
		}
		_, err = RawRequest(ctx, probe.method, []json.RawMessage{param})
		if err == nil {
			continue
		}
		var rpcErr *btcjson.RPCError
		if !errors.As(err, &rpcErr) || (rpcErr.Code != btcjson.ErrRPCInvalidAddressOrKey && rpcErr.Code != btcjson.ErrRPCMethodNotFound.Code) {
			return err
		}
		if Log != nil {
			Log.Debugf("PQ address support probe for %s rejected by %s (code %d): %s", hrp, probe.method, rpcErr.Code, rpcErr.Message)
		}
		SetPQSupport(hrp, false)
		return nil
	}
	SetPQSupport(hrp, true)
	return nil
}

// PQProbeLoop probes the node's PQ address support every PQProbeInterval,
// so that lightwalletd notices a node restart with or without PQ support.
func PQProbeLoop(chain string) {
	for {
		Time.Sleep(PQProbeInterval)
		_, before := PQSupport()
		if err := ProbePQSupport(context.Background(), chain); err != nil {
			Log.Warn("PQ address support probe failed, will retry: ", err)
			continue
		}
		if _, after := PQSupport(); after != before {
			Log.Info("PQ address support changed to ", after)
		}
	}
}
