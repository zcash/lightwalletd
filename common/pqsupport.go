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

// pqProbeHRPs returns the HRPs to probe on chain, the getblockchaininfo chain
// name. Zakura and Zebra report Regtest as "test", so a "test" node may be
// either Testnet (or another test network) or Regtest.
func pqProbeHRPs(chain string) []string {
	if chain == "test" {
		return []string{pqaddress.HRPTestnet, pqaddress.HRPRegtest}
	}
	return []string{pqaddress.HRPForChain(chain)}
}

// ProbePQSupport asks the node whether it accepts PQ addresses, and caches
// the answer. It calls getaddressbalance with the PQ address of an all-zero
// commitment under each HRP that chain allows. The first HRP that the node
// accepts is the served chain's HRP. If the node answers every probe with a
// JSON-RPC error, it does not support PQ addresses. Any other error leaves
// the cached answer unchanged and is returned.
func ProbePQSupport(ctx context.Context, chain string) error {
	hrps := pqProbeHRPs(chain)
	for _, hrp := range hrps {
		addr := pqaddress.Encode(hrp, pqaddress.Lock{Format: 0, Scheme: 1})
		param, err := json.Marshal(ZcashdRpcRequestGetaddressbalance{Addresses: []string{addr}})
		if err != nil {
			return err
		}
		_, err = RawRequest(ctx, "getaddressbalance", []json.RawMessage{param})
		if err == nil {
			SetPQSupport(hrp, true)
			return nil
		}
		var rpcErr *btcjson.RPCError
		if !errors.As(err, &rpcErr) {
			return err
		}
	}
	SetPQSupport(hrps[0], false)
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
