`GetLightdInfo` reports `chainName` as `regtest` for a Zebra or Zakura
Regtest node, as it already does for zcashd. These nodes report Regtest as
`test`, like Testnet; lightwalletd tells the two apart by the genesis block
hash. A Regtest wallet checks this name before it signs. Startup takes the
name from `GetLightdInfo`, so such a node's block cache moves from `db/test`
to `db/regtest`, and `GetTreeState` reports `regtest`.
