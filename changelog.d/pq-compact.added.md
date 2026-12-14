Compact transactions carry the post-quantum (PQ) inputs and outputs of the
transparent bundle in `pqVin` and `pqVout`. `pqVout[k].index` is the output's
outpoint index `n + j`, where `n` is the legacy output count of the
transparent bundle. `GetBlockRange` and `GetMempoolTx` return them only when
`poolTypes` names `PQ_TRANSPARENT` and `pqCompactSupport` is true, and
`GetBlock` includes them when `pqCompactSupport` is true. `GetLightdInfo`
reports `pqCompactSupport` and `lightwallet-protocol` `v0.7.0-pq.1`.
