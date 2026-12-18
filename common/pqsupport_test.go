// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package common

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/sirupsen/logrus"
	"github.com/zcash/lightwalletd/pqaddress"
)

// pqProbeStub accepts PQ addresses with the HRP accept, or none if accept
// is empty. It records the initial balance probe for each address.
func pqProbeStub(accept string, asked *[]string) func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
	return func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		var req ZcashdRpcRequestGetaddressbalance
		if err := json.Unmarshal(params[0], &req); err != nil || len(req.Addresses) != 1 {
			testT.Fatal("bad probe params", string(params[0]))
		}
		if method == "getaddressbalance" {
			*asked = append(*asked, req.Addresses[0])
		}
		hrp, lock, err := pqaddress.Decode(req.Addresses[0])
		if err != nil || lock != (pqaddress.Lock{Format: 0, Scheme: 1}) {
			testT.Fatal("the probe address is not the zero-commitment PQ address", req.Addresses[0])
		}
		if hrp != accept {
			return nil, &btcjson.RPCError{Code: -5, Message: "Invalid address"}
		}
		if method == "getaddresstxids" || method == "getaddressutxos" {
			return json.RawMessage(`[]`), nil
		}
		return json.Marshal(ZcashdRpcReplyGetaddressbalance{Balance: 0})
	}
}

func TestProbePQSupportRequiresAllAddressRPCs(t *testing.T) {
	defer resetGlobals()
	for _, missing := range []string{"getaddresstxids", "getaddressutxos"} {
		t.Run(missing, func(t *testing.T) {
			SetPQSupport(pqaddress.HRPMainnet, true)
			RawRequest = func(_ context.Context, method string, _ []json.RawMessage) (json.RawMessage, error) {
				if method == missing {
					return nil, &btcjson.RPCError{Code: btcjson.ErrRPCMethodNotFound.Code, Message: "Method not found"}
				}
				if method == "getaddressbalance" {
					return json.RawMessage(`{"balance":0}`), nil
				}
				return json.RawMessage(`[]`), nil
			}
			if err := ProbePQSupport(context.Background(), "main"); err != nil {
				t.Fatal(err)
			}
			if _, supported := PQSupport(); supported {
				t.Fatalf("advertised PQ support without %s", missing)
			}
		})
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
		{"regtest", "regtest", pqaddress.HRPRegtest, pqaddress.HRPRegtest, true,
			[]string{pqaddress.Encode(pqaddress.HRPRegtest, zero)}},
		{"unsupported mainnet", "main", "", pqaddress.HRPMainnet, false,
			[]string{pqaddress.Encode(pqaddress.HRPMainnet, zero)}},
		{"unsupported test", "test", "", pqaddress.HRPTestnet, false,
			[]string{pqaddress.Encode(pqaddress.HRPTestnet, zero)}},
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

// A transport error or a transient JSON-RPC error (other than -5 invalid
// address or -32601 method not found) is not an answer, so the cached support
// stays.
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

func TestProbePQSupportKeepsCacheOnTransientRPCError(t *testing.T) {
	testT = t
	defer resetGlobals()
	for _, code := range []btcjson.RPCErrorCode{
		btcjson.ErrRPCMisc,          // -1 (Zebra state errors)
		btcjson.ErrRPCInWarmup,      // -28
		btcjson.ErrRPCInternal.Code, // -32603
	} {
		SetPQSupport(pqaddress.HRPMainnet, true)
		RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
			return nil, &btcjson.RPCError{Code: code, Message: "transient node error"}
		}
		if err := ProbePQSupport(context.Background(), "main"); err == nil {
			t.Fatalf("code %d: ProbePQSupport hid a transient RPC error", code)
		}
		if hrp, supported := PQSupport(); hrp != pqaddress.HRPMainnet || !supported {
			t.Errorf("code %d: PQSupport() = %q, %v, want %q, true", code, hrp, supported, pqaddress.HRPMainnet)
		}
	}
}

// If the first probe at startup fails, the served chain's HRP must still be
// recorded so mainnet does not fall back to the testnet default prefix.
func TestProbePQSupportSetsPrefixBeforeFailedStartupProbe(t *testing.T) {
	testT = t
	defer resetGlobals()
	SetPQSupport("", false)
	RawRequest = func(ctx context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
		return nil, &btcjson.RPCError{Code: btcjson.ErrRPCMisc, Message: "state unavailable"}
	}
	if err := ProbePQSupport(context.Background(), "main"); err == nil {
		t.Fatal("ProbePQSupport hid a startup RPC error")
	}
	if hrp, supported := PQSupport(); hrp != pqaddress.HRPMainnet || supported {
		t.Errorf("PQSupport() = %q, %v after failed mainnet startup probe, want %q, false", hrp, supported, pqaddress.HRPMainnet)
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

// sharedProbeAddresses returns the zero-commitment PQ address of each
// network from Common's shared vector file, keyed by chain name.
func sharedProbeAddresses(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("../pqaddress/testdata/pq_ua_lookup_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Probe map[string]string `json:"probe"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Probe) != 3 {
		t.Fatalf("shared vectors hold %d probe addresses, want 3", len(v.Probe))
	}
	return v.Probe
}

// With exact chain names, the probe asks one prefix per chain: the chain's own.
func TestProbePQSupportAsksOnePrefixPerChain(t *testing.T) {
	testT = t
	defer resetGlobals()
	probe := sharedProbeAddresses(t)
	for _, chain := range []string{"main", "test", "regtest"} {
		var asked []string
		// The node supports no PQ address, so the probe tries every prefix
		// it would accept.
		RawRequest = pqProbeStub("", &asked)
		if err := ProbePQSupport(context.Background(), chain); err != nil {
			t.Fatalf("%s: ProbePQSupport failed: %v", chain, err)
		}
		if want := []string{probe[chain]}; !reflect.DeepEqual(asked, want) {
			t.Errorf("chain %q probed %v, want only %v", chain, asked, want)
		}
	}
}

// A node that lacks PQ support and a node that rejected the probe address give
// different reasons, so the log keeps the JSON-RPC error code and message of
// the probe.
func TestProbePQSupportLogsTheNodesAnswer(t *testing.T) {
	testT = t
	defer resetGlobals()
	saved := Log
	defer func() { Log = saved }()
	probeLogs := func(code btcjson.RPCErrorCode, message string) string {
		t.Helper()
		var buf bytes.Buffer
		logger := logrus.New()
		logger.SetOutput(&buf)
		logger.SetLevel(logrus.TraceLevel)
		logger.SetFormatter(&logrus.TextFormatter{DisableTimestamp: true})
		Log = logger.WithField("app", "test")
		RawRequest = func(context.Context, string, []json.RawMessage) (json.RawMessage, error) {
			return nil, &btcjson.RPCError{Code: code, Message: message}
		}
		if err := ProbePQSupport(context.Background(), "main"); err != nil {
			t.Fatalf("ProbePQSupport failed: %v", err)
		}
		if _, supported := PQSupport(); supported {
			t.Fatalf("a node that answers %d reports PQ support", code)
		}
		return buf.String()
	}
	missing := probeLogs(btcjson.ErrRPCMethodNotFound.Code, "Method not found")
	rejected := probeLogs(btcjson.ErrRPCInvalidAddressOrKey, "Invalid address")
	for _, tc := range []struct{ logs, code, message string }{
		{missing, "-32601", "Method not found"},
		{rejected, "-5", "Invalid address"},
	} {
		if !strings.Contains(tc.logs, tc.code) || !strings.Contains(tc.logs, tc.message) {
			t.Errorf("a probe answered %s %q logged %q, want the code and the message", tc.code, tc.message, tc.logs)
		}
	}
	if missing == rejected {
		t.Errorf("both answers logged %q", missing)
	}
}
