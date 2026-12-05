Add support for parsing ZIP 248 version 7 transactions (`zcash/zips@7ce1d65b`),
including the transparent (with conditional `lock_time`), coinbase (with the
`mLockboxDeposits` map and miner signals), Sapling, Orchard, and Ironwood
effecting bundles, explicit non-coinbase fees (bundle type 5, variant 0),
opaque skipping of unknown bundle types (including ZIP 233 NSM) and authorizing
payloads, and extracting v7 block heights from coinbase bundles. Uses version
group ID `0x8787A320`.
