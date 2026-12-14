`GetBlockRange` and `GetMempoolTx` now reject unknown numeric `PoolType`
values with gRPC `InvalidArgument` instead of silently ignoring them.
