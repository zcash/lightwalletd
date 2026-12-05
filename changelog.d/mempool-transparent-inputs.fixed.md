`GetMempoolTx` now returns transparent inputs when `PoolType_TRANSPARENT` is
requested. Previously, mempool transactions that only spent transparent inputs
(without transparent outputs) were dropped from `GetMempoolTx` replies, and
other mempool transactions omitted their `vin` entries.
