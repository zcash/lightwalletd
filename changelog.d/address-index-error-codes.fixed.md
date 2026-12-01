`GetTaddressBalance`, `GetAddressUtxos`, `GetTaddressTransactions` and their
streaming variants now choose a gRPC status from the backend's JSON-RPC error
code instead of its message. A bad address or parameter (codes -5, -8 and
-32602) returns `InvalidArgument`. Before, balance and UTXO requests only got
that with zcashd. A backend timeout or cancel returns its context status.
Other backend failures of `GetTaddressTransactions` now return `Unknown`
rather than `InvalidArgument`.
