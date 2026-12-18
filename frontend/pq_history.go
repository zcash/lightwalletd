// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .

package frontend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"strconv"

	"github.com/zcash/lightwalletd/common"
	"github.com/zcash/lightwalletd/hash32"
	"github.com/zcash/lightwalletd/walletrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type pqHistoryView struct {
	end   uint64
	block hash32.T // best-chain block at end
	tip   hash32.T // tip of the node's indexed state
}

// Zebra's getaddresstxids clamps both bounds to its tip. Its PQ index is
// part of the same finalized and best non-finalized state as getblockhash,
// which checks the RPC height limit and fails instead of clamping. Check
// both even for a default end: the RPC tip can lag the state tip.
func readPQHistoryView(ctx context.Context, end uint64) (pqHistoryView, error) {
	raw, err := common.RawRequest(ctx, "getblockchaininfo", nil)
	if err != nil {
		return pqHistoryView{}, status.Errorf(codes.Unavailable, "PQ history: cannot read chain tip: %v", err)
	}
	var info struct {
		Blocks        *uint64
		BestBlockHash string
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.Blocks == nil {
		return pqHistoryView{}, status.Error(codes.DataLoss, "PQ history: invalid chain tip")
	}
	tip, err := hash32.Decode(info.BestBlockHash)
	if err != nil || tip == hash32.Nil {
		return pqHistoryView{}, status.Error(codes.DataLoss, "PQ history: invalid tip hash")
	}
	if end == 0 {
		end = *info.Blocks
	} else if end > *info.Blocks {
		return pqHistoryView{}, status.Errorf(codes.Unavailable, "PQ history: end height %d exceeds chain tip %d", end, *info.Blocks)
	}

	raw, err = common.RawRequest(ctx, "getblockhash", []json.RawMessage{json.RawMessage(strconv.FormatUint(end, 10))})
	if err != nil {
		return pqHistoryView{}, status.Errorf(codes.Unavailable, "PQ history: cannot confirm indexed block at height %d: %v", end, err)
	}
	var hash string
	if err := json.Unmarshal(raw, &hash); err != nil {
		return pqHistoryView{}, status.Error(codes.DataLoss, "PQ history: malformed block hash response")
	}
	block, err := hash32.Decode(hash)
	if err != nil || block == hash32.Nil {
		return pqHistoryView{}, status.Error(codes.DataLoss, "PQ history: invalid end block hash")
	}
	if end == *info.Blocks && block != tip {
		return pqHistoryView{}, status.Error(codes.Aborted, "PQ history: end block changed during tip lookup")
	}
	return pqHistoryView{end, block, tip}, nil
}

type historySender func(*walletrpc.RawTransaction) error

// An unchanged end block alone cannot rule out reading a temporary fork
// that lost to an extension of the original branch. Require a pass at one
// stable tip. On tip movement above end, verify the same bounded answer
// without buffering or resending it. Zebra returns IDs in chain order.
func (s *lwdStreamer) streamPQHistory(ctx context.Context, view pqHistoryView, request common.ZcashdRpcRequestGetaddresstxids, scheme uint8, send historySender) error {
	var sent []byte
	for range 3 {
		digest := sha256.New()
		err := s.readAddressHistory(ctx, request, true, scheme, func(tx *walletrpc.RawTransaction) error {
			var header [16]byte
			binary.LittleEndian.PutUint64(header[:8], tx.Height)
			binary.LittleEndian.PutUint64(header[8:], uint64(len(tx.Data)))
			digest.Write(header[:])
			digest.Write(tx.Data)
			if sent == nil {
				return send(tx)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if sent == nil {
			sent = digest.Sum(nil)
		} else if !bytes.Equal(sent, digest.Sum(nil)) {
			return status.Error(codes.Aborted, "PQ history: result changed during lookup")
		}
		after, err := readPQHistoryView(ctx, view.end)
		if err != nil {
			return err
		}
		if after.block != view.block {
			return status.Errorf(codes.Aborted, "PQ history: block at height %d changed during lookup", view.end)
		}
		if after.tip == view.tip {
			return nil
		}
		view = after
	}
	return status.Error(codes.Aborted, "PQ history: chain tip changed during every read; retry request")
}
