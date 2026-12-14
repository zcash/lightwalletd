`GetTaddressTransactions` and `GetTaddressTxids` now stream, validate, and
deduplicate backend txids in first-seen order without materializing an
unbounded intermediate string slice, cap raw replies at 100,000 IDs
(`ResourceExhausted`), observe context cancellation during validation, and
fail with gRPC `Internal` on malformed txid replies.
