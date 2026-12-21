// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package frontend

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/pqaddress"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// stablePQChain supplies the chain checks for tests of the index and
// transaction replies. The range tests separately exercise tip changes.
func stablePQChain(method string) (json.RawMessage, error) {
	if method == "getblockhash" {
		return json.Marshal(strings.Repeat("ab", 32))
	}
	return json.Marshal(common.ZcashdRpcReplyGetblockchaininfo{Blocks: 300, BestBlockHash: strings.Repeat("cd", 32)})
}

func TestTaddressHistoryDeduplication(t *testing.T) {
	testT = t
	defer resetGlobals()

	const (
		startHt = uint64(100)
		endHt   = uint64(120)
		txidA   = "a1b2c3d400000000000000000000000000000000000000000000000000000001"
		txidB   = "b1c2d3e400000000000000000000000000000000000000000000000000000002"
		txidC   = "c1d2e3f400000000000000000000000000000000000000000000000000000003"
		badHex  = "secret-malformed-txid"
	)
	type rawReply struct {
		data    []byte
		height  int64
		missing bool
	}
	baseRaw := map[string]rawReply{
		// Non-monotonic heights verify first-seen order is preserved.
		txidA: {data: []byte{0x07, 0x01, 0xaa}, height: 105},
		txidB: {data: []byte{0x07, 0x02, 0xbb}, height: 102},
		txidC: {data: []byte{0x07, 0x03, 0xcc}, height: 108},
	}

	cases := []struct {
		name        string
		address     string
		txids       []string
		overrideB   *rawReply
		wantCode    codes.Code
		wantFetches []string
		wantSent    []string
		wantInErr   string
		forbidInErr string
	}{
		{
			name:        "nonconsecutive_mixed_case_duplicates",
			address:     pqAddrRegtest,
			txids:       []string{txidA, strings.ToUpper(txidB), "A1b2C3d4" + txidA[8:], txidC, txidB, strings.ToUpper(txidA)},
			wantCode:    codes.OK,
			wantFetches: []string{txidA, txidB, txidC},
			wantSent:    []string{txidA, txidB, txidC},
		},
		{
			name:        "legacy_taddr_nonconsecutive_mixed_case_duplicates",
			address:     "tmYXBYJj1K7vhejSec5osXK2QsGa5MTisUQ",
			txids:       []string{txidA, strings.ToUpper(txidB), txidA, txidC, txidB},
			wantCode:    codes.OK,
			wantFetches: []string{txidA, txidB, txidC},
			wantSent:    []string{txidA, txidB, txidC},
		},
		{
			name:     "empty_txid_list",
			address:  pqAddrRegtest,
			txids:    []string{},
			wantCode: codes.OK,
		},
		{
			name:        "valid_then_malformed_hex",
			address:     pqAddrRegtest,
			txids:       []string{txidA, badHex},
			wantCode:    codes.Internal,
			wantInErr:   "index 1",
			forbidInErr: badHex,
		},
		{
			name:      "valid_then_short_txid",
			address:   pqAddrRegtest,
			txids:     []string{txidA, strings.Repeat("ab", 31)},
			wantCode:  codes.Internal,
			wantInErr: "index 1",
		},
		{
			name:      "valid_then_long_txid",
			address:   pqAddrRegtest,
			txids:     []string{txidA, strings.Repeat("ab", 33)},
			wantCode:  codes.Internal,
			wantInErr: "index 1",
		},
		{
			name:        "duplicate_then_moved_out_of_range",
			address:     pqAddrRegtest,
			txids:       []string{txidA, strings.ToUpper(txidA), txidB},
			overrideB:   &rawReply{data: []byte{0x07, 0x02, 0xbb}, height: int64(endHt + 1)},
			wantCode:    codes.Aborted,
			wantFetches: []string{txidA, txidB},
			wantSent:    []string{txidA},
		},
		{
			name:        "duplicate_then_missing_tx",
			address:     pqAddrRegtest,
			txids:       []string{txidA, strings.ToUpper(txidA), txidB},
			overrideB:   &rawReply{missing: true},
			wantCode:    codes.NotFound,
			wantFetches: []string{txidA, txidB},
			wantSent:    []string{txidA},
		},
	}

	for _, rpcName := range []string{"GetTaddressTransactions", "GetTaddressTxids"} {
		for _, tc := range cases {
			t.Run(rpcName+"/"+tc.name, func(t *testing.T) {
				lwd, cache := testsetup()
				defer cache.Close()
				common.SetPQSupport(pqaddress.HRPRegtest, true)

				var fetched []string
				common.RawRequest = func(_ context.Context, method string, params []json.RawMessage) (json.RawMessage, error) {
					switch method {
					case "getblockchaininfo", "getblockhash":
						return stablePQChain(method)
					case "getaddresstxids":
						return json.Marshal(tc.txids)
					case "getrawtransaction":
						var txid string
						if err := json.Unmarshal(params[0], &txid); err != nil {
							return nil, err
						}
						fetched = append(fetched, txid)
						fx := baseRaw[txid]
						if txid == txidB && tc.overrideB != nil {
							fx = *tc.overrideB
						}
						if fx.missing {
							return nil, &btcjson.RPCError{Code: btcjson.ErrRPCNoTxInfo, Message: "tx not found"}
						}
						return json.Marshal(&common.ZcashdRpcReplyGetrawtransaction{
							Hex: hex.EncodeToString(fx.data), Height: fx.height,
						})
					default:
						return nil, fmt.Errorf("unexpected method %s", method)
					}
				}

				filter := &walletrpc.TransparentAddressBlockFilter{
					Address: tc.address,
					Range:   &walletrpc.BlockRange{Start: &walletrpc.BlockID{Height: startHt}, End: &walletrpc.BlockID{Height: endHt}},
				}
				collector := &taddrTxCollector{}
				var err error
				if rpcName == "GetTaddressTxids" {
					err = lwd.GetTaddressTxids(filter, collector)
				} else {
					err = lwd.GetTaddressTransactions(filter, collector)
				}
				if status.Code(err) != tc.wantCode {
					t.Fatalf("status = %s (%v), want %s", status.Code(err), err, tc.wantCode)
				}
				if tc.wantInErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantInErr)) {
					t.Fatalf("error %v missing %q", err, tc.wantInErr)
				}
				if tc.forbidInErr != "" && err != nil && strings.Contains(err.Error(), tc.forbidInErr) {
					t.Fatalf("error %q echoed raw value %q", err.Error(), tc.forbidInErr)
				}
				if !slices.Equal(fetched, tc.wantFetches) || len(collector.txs) != len(tc.wantSent) {
					t.Fatalf("fetched=%v (want %v), sent=%d (want %d)", fetched, tc.wantFetches, len(collector.txs), len(tc.wantSent))
				}
				for i, txid := range tc.wantSent {
					want := baseRaw[txid]
					if collector.txs[i].Height != uint64(want.height) || !bytes.Equal(collector.txs[i].Data, want.data) {
						t.Fatalf("tx[%d] = (%d, %x), want (%d, %x)", i, collector.txs[i].Height, collector.txs[i].Data, want.height, want.data)
					}
				}
			})
		}
	}
}

type ctxTaddrTxCollector struct {
	taddrTxCollector
	ctx context.Context
}

func (c *ctxTaddrTxCollector) Context() context.Context { return c.ctx }

func TestTaddressHistoryBoundsAndCancellation(t *testing.T) {
	testT = t
	defer resetGlobals()

	const (
		txidA = "a1b2c3d400000000000000000000000000000000000000000000000000000001"
		txidB = "b1c2d3e400000000000000000000000000000000000000000000000000000002"
	)

	t.Run("enforces_txid_cap_on_duplicate_heavy_reply", func(t *testing.T) {
		prev := maxTaddrTxids
		maxTaddrTxids = 3
		defer func() { maxTaddrTxids = prev }()

		lwd, cache := testsetup()
		defer cache.Close()
		common.SetPQSupport(pqaddress.HRPRegtest, true)

		fetches := 0
		common.RawRequest = func(_ context.Context, method string, _ []json.RawMessage) (json.RawMessage, error) {
			if method == "getblockchaininfo" || method == "getblockhash" {
				return stablePQChain(method)
			}
			if method == "getaddresstxids" {
				return json.Marshal([]string{txidA, txidA, txidA, txidA})
			}
			fetches++
			return nil, fmt.Errorf("unexpected method %s", method)
		}

		filter := &walletrpc.TransparentAddressBlockFilter{
			Address: pqAddrRegtest,
			Range:   &walletrpc.BlockRange{Start: &walletrpc.BlockID{Height: 100}, End: &walletrpc.BlockID{Height: 120}},
		}
		err := lwd.GetTaddressTransactions(filter, &taddrTxCollector{})
		if status.Code(err) != codes.ResourceExhausted {
			t.Fatalf("status = %s (%v), want ResourceExhausted", status.Code(err), err)
		}
		if fetches != 0 {
			t.Fatalf("fetches = %d, want 0", fetches)
		}
	})

	t.Run("accepts_reply_at_exact_cap", func(t *testing.T) {
		prev := maxTaddrTxids
		maxTaddrTxids = 3
		defer func() { maxTaddrTxids = prev }()

		lwd, cache := testsetup()
		defer cache.Close()
		common.SetPQSupport(pqaddress.HRPRegtest, true)

		common.RawRequest = func(_ context.Context, method string, _ []json.RawMessage) (json.RawMessage, error) {
			switch method {
			case "getblockchaininfo", "getblockhash":
				return stablePQChain(method)
			case "getaddresstxids":
				return json.Marshal([]string{txidA, txidB, txidA})
			case "getrawtransaction":
				return json.Marshal(&common.ZcashdRpcReplyGetrawtransaction{Hex: "0701aa", Height: 105})
			default:
				return nil, fmt.Errorf("unexpected method %s", method)
			}
		}

		filter := &walletrpc.TransparentAddressBlockFilter{
			Address: pqAddrRegtest,
			Range:   &walletrpc.BlockRange{Start: &walletrpc.BlockID{Height: 100}, End: &walletrpc.BlockID{Height: 120}},
		}
		collector := &taddrTxCollector{}
		if err := lwd.GetTaddressTransactions(filter, collector); err != nil {
			t.Fatalf("unexpected error at exact cap: %v", err)
		}
		if len(collector.txs) != 2 {
			t.Fatalf("sent = %d, want 2 unique txs", len(collector.txs))
		}
	})

	t.Run("stops_validation_on_context_cancel", func(t *testing.T) {
		lwd, cache := testsetup()
		defer cache.Close()
		common.SetPQSupport(pqaddress.HRPRegtest, true)

		ctx, cancel := context.WithCancel(context.Background())
		fetches := 0
		common.RawRequest = func(_ context.Context, method string, _ []json.RawMessage) (json.RawMessage, error) {
			if method == "getblockchaininfo" || method == "getblockhash" {
				return stablePQChain(method)
			}
			if method == "getaddresstxids" {
				// Simulate client cancellation arriving just as the backend reply finishes.
				cancel()
				return json.Marshal([]string{txidA, txidB})
			}
			fetches++
			return nil, fmt.Errorf("unexpected method %s", method)
		}

		filter := &walletrpc.TransparentAddressBlockFilter{
			Address: pqAddrRegtest,
			Range:   &walletrpc.BlockRange{Start: &walletrpc.BlockID{Height: 100}, End: &walletrpc.BlockID{Height: 120}},
		}
		err := lwd.GetTaddressTransactions(filter, &ctxTaddrTxCollector{ctx: ctx})
		if status.Code(err) != codes.Canceled {
			t.Fatalf("status = %s (%v), want Canceled", status.Code(err), err)
		}
		if fetches != 0 {
			t.Fatalf("fetches = %d, want 0", fetches)
		}
	})

	t.Run("handles_json_null_and_malformed_shapes", func(t *testing.T) {
		got, err := decodeUniqueTxids(context.Background(), json.RawMessage("null"), 10)
		if err != nil || len(got) != 0 {
			t.Fatalf("null: got (%v, %v), want empty nil", got, err)
		}
		for name, raw := range map[string]string{
			"object":           `{}`,
			"truncated_array":  `["` + txidA + `"`,
			"trailing_garbage": `[] 123`,
			"non_string_elem":  `[123]`,
		} {
			if _, err := decodeUniqueTxids(context.Background(), json.RawMessage(raw), 10); status.Code(err) != codes.Unknown {
				t.Errorf("%s: status = %s (%v), want Unknown", name, status.Code(err), err)
			}
		}
	})
}
