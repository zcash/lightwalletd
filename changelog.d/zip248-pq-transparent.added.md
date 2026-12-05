Draft amendment (not yet adopted by ZIP 248; wire-incompatible with stock
ZIP 248 transparent bundles): parse post-quantum transparent input and output
lists (`pq_in_effecting` and `pq_out`) inside the v7 transparent bundle's
effecting data (`valargroup/zips#26`, `zakura-core/common#775@7a69f4f7`), with
`lock_time` present whenever either legacy or PQ transparent inputs are
present.

Compact transactions omit PQ fields until `lightwallet-protocol` adds them,
so `FilterTxPool` currently drops PQ-only transactions from `GetBlockRange`
and `GetMempoolTx` replies even when `PoolType_TRANSPARENT` is requested.
Cached compact blocks containing v7 PQ transactions will require cache
invalidation once compact PQ fields are added.
