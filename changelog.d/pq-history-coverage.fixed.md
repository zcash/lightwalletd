`GetTaddressTransactions` and `GetTaddressTxids` now fail PQ address
lookups when the node cannot cover the selected end block or a chain
change invalidates the result, even for empty or partially sent streams.
