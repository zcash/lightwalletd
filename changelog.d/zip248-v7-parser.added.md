Add support for parsing ZIP 248 version 7 transactions (`zcash/zips@7ce1d65b`),
including the transparent (with conditional `lock_time`), coinbase (with the
`mLockboxDeposits` map and miner signals), Sapling, Orchard, and Ironwood
effecting bundles, opaque skipping of unknown bundle types and authorizing
payloads, and extracting v7 block heights from coinbase bundles. Uses
provisional version group ID `0xFFFFFFF7` until a deployment ZIP assigns one.
