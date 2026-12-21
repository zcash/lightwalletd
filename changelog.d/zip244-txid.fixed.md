Darkside mode now gives ZIP 225 version 5 transactions their ZIP 244
transaction IDs, which lightwalletd computes itself, instead of a SHA256d
hash of their encoding. If the txid of a v5 transaction cannot be computed,
darkside mode refuses it, as it does for v7. The parser gains
`Transaction.ZIP244TxID`, which computes the txid on demand; parsing does
not compute it, and production lightwalletd still takes txids from the node.
