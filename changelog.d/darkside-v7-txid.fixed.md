Darkside mode now gives ZIP 248 version 7 transactions their ZIP 248
transaction IDs, which lightwalletd computes itself, instead of a SHA256d
hash of their encoding. If a v7 transaction contains a bundle whose effects
digest lightwalletd cannot compute, darkside mode refuses it instead of
giving it a SHA256d txid: staging it in a block or on its own, adding it as
an address transaction, or sending it with `sendrawtransaction` returns an
error. The txids of other transaction versions, including v5, are
unchanged.
