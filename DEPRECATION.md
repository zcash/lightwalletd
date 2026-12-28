# Proposal: Lightwalletd End-of-Support on NU9

Lightwalletd has served the Zcash community infrastructure since the inception of the first Sapling light clients. Created by George Tankersley and actively maintained by Larry Ruane (former ECC engineer and current ZODL contractor) since its [0.1.0 release](https://github.com/zcash/lightwalletd/commit/f143bcf3329a6f3dba8f1e55dad6afa97e884011) on November 8th, 2019, Lightwalletd was the GoLang reference implementation of the Zcash [Light Client Protocol for Payment Detection](https://zips.z.cash/zip-0307) specified in ZIP-307.

Fast forward to December 2026: Lightwalletd has inspired many others to pursue their own indexers like Zinder, Zaino, Zainod, Zstreamer, and even a Rust port called lightwalletd-rs. There’s an interesting [comparison of indexers](https://zinder.zfnd.org/docs/reference/indexer-comparison) by Zinder developers. These implementations carry Lightwalletd’s legacy forward, offering infrastructure for Zcash light clients on memory-safe, performant, and modern architectures prepared for the many changes that the Zcash protocol will go through during its ongoing transition to Post-Quantum cryptography.

In that context, ZODL core and wallet engineers propose the End-of-Support of Lightwalletd upon NU9 activation. ZODL recently completed its OHTTP infrastructure migration from Lightwalletd to [Zinder](https://zinder.zfnd.org), Zcash Foundation’s indexer for wallets and explorers.

Although their main recommendation is to end support for Lightwalletd, ZODL Engineers are open to transfer the maintenance of the project to another group of developers provided that they are well-known reliable actors of the Zcash ecosystem.

## Next steps:

Organizations and teams that wish to continue to maintain their own Lightwalletd under their own GitHub organization are welcome to do so.

ZODL will continue to maintain Lightwalletd throughout the [Sapling withdrawal disablement soft fork](https://forum.zcashcommunity.com/t/proposal-to-disable-sapling-withdrawals-on-jan-12th-until-quantum-recovery-goes-live/60414/12) proposed for mid-January 2027 until NU9 activates. From that moment onward, <https://github.com/zcash/lightwalletd> will reach its End-of-Support release.

Organizations that would like to express interest in continuing to maintain Lightwalletd under the Zcash GitHub organization, please DM @pacu in the forums. ZODL will evaluate any candidates and coordinate with the Zcash Foundation as administrators of the Zcash GitHub organization if needed.
