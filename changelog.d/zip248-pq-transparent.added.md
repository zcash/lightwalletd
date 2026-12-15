Parse the post-quantum transparent input and output lists (ZIP 273) in the
v7 transparent bundle (ZIP 248), with `lock_time` present whenever either
legacy or PQ transparent inputs are present.

Compact transactions omit PQ fields until `lightwallet-protocol` adds them,
so `FilterTxPool` currently drops PQ-only transactions from `GetBlockRange`
and `GetMempoolTx` replies even when `PoolType_TRANSPARENT` is requested.
Cached compact blocks containing v7 PQ transactions will require cache
invalidation once compact PQ fields are added.
