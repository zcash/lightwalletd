A malformed txid in a backend reply no longer crashes the server through
the mempool refresh, which runs in its own goroutine outside the gRPC
recovery interceptors. The bad entry is now skipped, so the rest of the
refresh succeeds. `GetTaddressTransactions` and `GetAddressUtxos` return
an `Internal` error instead of a recovered panic. This matters when
connecting to a nonstandard backend (`--no-backend-check`).
