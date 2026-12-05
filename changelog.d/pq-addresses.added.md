The transparent address methods accept PQ addresses as well as t-addresses:
`GetTaddressTxids`, `GetTaddressTransactions`, `GetTaddressBalance`,
`GetTaddressBalanceStream`, `GetAddressUtxos` and `GetAddressUtxosStream`.

- A PQ address is a ZIP 316 Revision 2 Unified Address whose only data item
  is one PQ receiver (typecode 0x04, provisional). Its human-readable part
  must be the served chain's: `tu` (Mainnet), `turegtest` (Regtest) or
  `tutest` (other test networks).
- Address Expiry items are accepted and ignored. Any other MUST-understand
  item makes the address invalid. A string over 256 characters is rejected
  before decoding.
- An invalid, wrong-network or other Unified Address gets `InvalidArgument`.
- A valid PQ address goes to the node as its canonical string, lowercase and
  without metadata items, so two strings that name one key are sent once.
- `GetLightdInfo` reports `pqTransparentSupport`. Lightwalletd probes the
  node with `getaddressbalance` and a zero-commitment PQ address at startup
  and every minute after; a JSON-RPC error means no support. Without
  support, a valid PQ address gets `Unimplemented` and does not reach the
  node. Darkside mode reports support after `Reset`.
- A UTXO reply for a PQ coin has an empty `script` and sets `pq` to the
  format, scheme and commitment that its address encodes. Its `index` is the
  outpoint index `n + j`.
