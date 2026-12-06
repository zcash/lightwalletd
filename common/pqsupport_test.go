// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package common

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/pqaddress"
)

// pqProbeStub answers getaddressbalance like a node that accepts PQ addresses
// with the HRP accept, or no PQ address if accept is empty. It records the
// addresses it was asked about.
func pqProbeStub(accept string, asked *[]string) func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
	return func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		if method != "getaddressbalance" {
			testT.Fatal("unexpected method", method)
		}
		var req ZcashdRpcRequestGetaddressbalance
		if err := json.Unmarshal(params[0], &req); err != nil || len(req.Addresses) != 1 {
			testT.Fatal("bad getaddressbalance params", string(params[0]))
		}
		*asked = append(*asked, req.Addresses[0])
		hrp, lock, err := pqaddress.Decode(req.Addresses[0])
		if err != nil || lock != (pqaddress.Lock{Format: 0, Scheme: 1}) {
			testT.Fatal("the probe address is not the zero-commitment PQ address", req.Addresses[0])
		}
		if hrp != accept {
			return nil, &btcjson.RPCError{Code: -5, Message: "Invalid address"}
		}
		return json.Marshal(ZcashdRpcReplyGetaddressbalance{Balance: 0})
	}
}

func TestProbePQSupport(t *testing.T) {
	testT = t
	defer resetGlobals()
	zero := pqaddress.Lock{Format: 0, Scheme: 1}
	for _, tc := range []struct {
		name, chain, accept string
		wantHRP             string
		wantSupported       bool
		wantAsked           []string
	}{
		{"mainnet", "main", pqaddress.HRPMainnet, pqaddress.HRPMainnet, true,
			[]string{pqaddress.Encode(pqaddress.HRPMainnet, zero)}},
		{"testnet", "test", pqaddress.HRPTestnet, pqaddress.HRPTestnet, true,
			[]string{pqaddress.Encode(pqaddress.HRPTestnet, zero)}},
		// Zakura and Zebra report Regtest as "test".
		{"regtest as test", "test", pqaddress.HRPRegtest, pqaddress.HRPRegtest, true,
			[]string{pqaddress.Encode(pqaddress.HRPTestnet, zero), pqaddress.Encode(pqaddress.HRPRegtest, zero)}},
		{"regtest", "regtest", pqaddress.HRPRegtest, pqaddress.HRPRegtest, true,
			[]string{pqaddress.Encode(pqaddress.HRPRegtest, zero)}},
		{"unsupported mainnet", "main", "", pqaddress.HRPMainnet, false,
			[]string{pqaddress.Encode(pqaddress.HRPMainnet, zero)}},
		{"unsupported test", "test", "", pqaddress.HRPTestnet, false,
			[]string{pqaddress.Encode(pqaddress.HRPTestnet, zero), pqaddress.Encode(pqaddress.HRPRegtest, zero)}},
	} {
		SetPQSupport("", !tc.wantSupported)
		var asked []string
		RawRequest = pqProbeStub(tc.accept, &asked)
		if err := ProbePQSupport(context.Background(), tc.chain); err != nil {
			t.Fatalf("%s: ProbePQSupport failed: %v", tc.name, err)
		}
		hrp, supported := PQSupport()
		if hrp != tc.wantHRP || supported != tc.wantSupported {
			t.Errorf("%s: PQSupport() = %q, %v, want %q, %v", tc.name, hrp, supported, tc.wantHRP, tc.wantSupported)
		}
		if !reflect.DeepEqual(asked, tc.wantAsked) {
			t.Errorf("%s: probed %v, want %v", tc.name, asked, tc.wantAsked)
		}
	}
}

// A transport error is not an answer, so the cached support stays.
func TestProbePQSupportKeepsCacheOnTransportError(t *testing.T) {
	testT = t
	defer resetGlobals()
	SetPQSupport(pqaddress.HRPMainnet, true)
	RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("connection refused")
	}
	if err := ProbePQSupport(context.Background(), "main"); err == nil {
		t.Fatal("ProbePQSupport hid a transport error")
	}
	if hrp, supported := PQSupport(); hrp != pqaddress.HRPMainnet || !supported {
		t.Errorf("PQSupport() = %q, %v after a transport error", hrp, supported)
	}
}

func TestDarksideResetReportsPQSupport(t *testing.T) {
	testT = t
	defer resetGlobals()
	cache := NewBlockCache(t.TempDir(), unitTestChain, 100, 0)
	mutex.Lock()
	state.cache = cache
	mutex.Unlock()
	if err := DarksideReset(100, "cafe", "regtest", 0, 0, 0); err != nil {
		t.Fatal("DarksideReset failed:", err)
	}
	if hrp, supported := PQSupport(); hrp != pqaddress.HRPRegtest || !supported {
		t.Errorf("PQSupport() = %q, %v after DarksideReset", hrp, supported)
	}
}
