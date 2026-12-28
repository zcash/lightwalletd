
[![pipeline status](https://gitlab.com/zcash/lightwalletd/badges/master/pipeline.svg)](https://gitlab.com/zcash/lightwalletd/commits/master)
[![codecov](https://codecov.io/gh/zcash/lightwalletd/branch/master/graph/badge.svg)](https://codecov.io/gh/zcash/lightwalletd)

# Disclaimer

lightwalletd is under active development but we are [proposing to deprecate it for NU9](https://forum.zcashcommunity.com/t/proposal-lightwalletd-end-of-support-on-nu9/60576).
Developers considering it for their projects should take that into consideration.
Some features are more stable than others.
The code has not been subjected to a thorough review by an external
auditor, and recent code changes have not yet received security review from
ZODL's security team.

Developers should familiarize themselves with the [wallet app threat
model](https://zcash.readthedocs.io/en/latest/rtd_pages/wallet_threat_model.html),
since it contains important information about the security and privacy
limitations of light wallets that use lightwalletd.

---

# Overview

[lightwalletd](https://github.com/zcash/lightwalletd) is a backend service that provides a bandwidth-efficient interface to the Zcash blockchain. Currently, lightwalletd supports the Sapling protocol version and beyond as its primary concern. The intended purpose of lightwalletd is to support the development and operation of mobile-friendly shielded light wallets.

lightwalletd is a backend service that provides a bandwidth-efficient interface to the Zcash blockchain for mobile and other wallets, such as [Zashi](https://github.com/Electric-Coin-Company/zashi-android) and [Ywallet](https://github.com/hhanh00/zwallet).

To view status of [CI pipeline](https://gitlab.com/zcash/lightwalletd/pipelines)

To view detailed [Codecov](https://codecov.io/gh/zcash/lightwalletd) report

Documentation for lightwalletd clients (the gRPC interface) is in `docs/rtd/index.html`. The current version of this file corresponds to the two `.proto` files; if you change these files, please regenerate the documentation by running `make doc`, which requires docker to be installed. 
# Local/Developer docker-compose Usage

[docs/docker-compose-setup.md](./docs/docker-compose-setup.md)

# Local/Developer Usage

## Zebrad

You must run a local instance of [`zebrad`](https://github.com/ZcashFoundation/zebra) with its JSON-RPC server enabled. Its `zebrad.toml` file (create one with `zebrad generate -o zebrad.toml`) must include the following entries:
```toml
[rpc]
listen_addr = "127.0.0.1:8232"
enable_cookie_auth = false
```

The RPC server is disabled unless `listen_addr` is set; by convention, use port 8232 on mainnet and 18232 on testnet. Cookie authentication must be disabled, because lightwalletd does not read zebrad's cookie file. Do not expose the RPC port beyond localhost.

`zebrad` can be configured to run `Mainnet` or `Testnet` (the `network` section of `zebrad.toml`). If you stop `zebrad` and restart it on a different network, you must also stop and restart lightwalletd.

lightwalletd also supports [Zakura](https://github.com/zakura-core/zakura), a Zcash full node forked from Zebra. lightwalletd recognizes it from the `/Zakura:` token in the node's subversion string and treats it like `zebrad` (see the backend check in [`cmd/root.go`](cmd/root.go)).

Lightwalletd uses the following node RPCs:
- `getinfo`
- `getblockchaininfo`
- `getbestblockhash`
- `getblockhash`
- `z_gettreestate`
- `getblock`
- `getrawtransaction`
- `sendrawtransaction`
- `getrawmempool`
- `getaddresstxids`
- `getaddressbalance`
- `getaddressutxos`

### PQ address history

Point lightwalletd at one `zebrad` instance. PQ history requires a node
that indexes receipts and spends (including spends of older outputs) as
part of best-chain state. Zebra [reads the finalized and best non-finalized
indexes together](https://github.com/ZcashFoundation/zebra/blob/c9cd7db8d810677328873059f9653db6bee95cf2/zebra-state/src/service/read/address/tx_id.rs#L63-L130)
and [rejects oversized results](https://github.com/ZcashFoundation/zebra/blob/c9cd7db8d810677328873059f9653db6bee95cf2/zebra-rpc/src/methods.rs#L3019-L3070).
Its `getaddresstxids` can clamp the range to the node's tip.
[`getblockhash`](https://github.com/ZcashFoundation/zebra/blob/c9cd7db8d810677328873059f9653db6bee95cf2/zebra-rpc/src/methods.rs#L3246-L3272)
checks the same height limit and reads the best-chain state, failing if
the requested height is unavailable.

For `GetTaddressTransactions` and `GetTaddressTxids`, lightwalletd checks
the end block before and after the index and transaction reads, even for
an empty result. A missing or zero end selects the tip once. If the tip
changes but the end block survives, lightwalletd verifies the same answer
at a stable tip within the request deadline. This assumes normal chain
selection: an identical tip hash brackets an unchanged best chain. Do not
round-robin requests between nodes, use an independently lagging index,
or manually invalidate and restore blocks while serving requests. The
node RPCs provide no snapshot token or separate PQ index watermark.

`pqTransparentSupport` requires the node to accept format-0 Bonsai
lookups for history, balances and UTXOs. The probe checks method support;
it cannot detect an index that silently omits matches. The node must
index each accepted scheme or reject the unsupported address.

Clients should wait for final gRPC success and verify the selected end
block on their intended chain before recording coverage. Balances and
UTXOs are live observations, not snapshots at the history end height.

## Lightwalletd

First, install [Go](https://golang.org/dl/#stable) version 1.26.10 or later, as required by [`go.mod`](go.mod). The module's `toolchain` directive selects Go 1.27.4 by default; allow automatic toolchain downloads or install that toolchain before building. You can see your current version by running `go version`.

Clone the [current repository](https://github.com/zcash/lightwalletd) into a local directory that is _not_ within any component of
your `$GOPATH` (`$HOME/go` by default), then build the lightwalletd server binary by running `make`.

## To run SERVER

Assuming you used `make` to build the server, here's a typical developer invocation:

```
./lightwalletd --no-tls-very-insecure --zcash-conf-path ~/.config/zebrad.toml --data-dir . --log-file /dev/stdout
```
Type `./lightwalletd help` to see the full list of options and arguments.

The `--zcash-conf-path` flag accepts either a zebrad `.toml` file (the RPC address is read from `[rpc] listen_addr`) or a zcashd-style `.conf` file; the file extension selects the format. Alternatively, pass the RPC connection parameters directly with `--rpchost`, `--rpcport`, `--rpcuser`, and `--rpcpassword` (all four are required; zebrad ignores the credentials when cookie authentication is disabled).

## Health check

To verify that the server is up, use [grpcurl](https://github.com/fullstorydev/grpcurl) to call the `GetLightdInfo` RPC:

```
grpcurl -plaintext 127.0.0.1:9067 cash.z.wallet.sdk.rpc.CompactTxStreamer/GetLightdInfo
```

A successful reply reports the chain name, block height, and backend node version. Because the server queries the backend node to answer, a successful reply confirms both the gRPC frontend and the connection to `zebrad`.

Omit `-plaintext` when the server runs with TLS. The server enables gRPC reflection at the default log level (`--log-level` 3 or higher), so no `.proto` files are needed; `grpcurl -plaintext 127.0.0.1:9067 list` enumerates the available services.

# Production Usage

Run a local instance of `zebrad` (see above), except do _not_ specify `--no-tls-very-insecure`.
Ensure [Go](https://golang.org/dl/#stable) version 1.17 or later is installed.

**x509 Certificates**
You will need to supply an x509 certificate that connecting clients will have good reason to trust (hint: do not use a self-signed one, our SDK will reject those unless you distribute them to the client out-of-band). We suggest that you be sure to buy a reputable one from a supplier that uses a modern hashing algorithm (NOT md5 or sha1) and that uses Certificate Transparency (OID 1.3.6.1.4.1.11129.2.4.2 will be present in the certificate).

To check a given certificate's (cert.pem) hashing algorithm:
```
openssl x509 -text -in certificate.crt | grep "Signature Algorithm"
```

To check if a given certificate (cert.pem) contains a Certificate Transparency OID:
```
echo "1.3.6.1.4.1.11129.2.4.2 certTransparency Certificate Transparency" > oid.txt
openssl asn1parse -in cert.pem -oid ./oid.txt | grep 'Certificate Transparency'
```

To use Let's Encrypt to generate a free certificate for your frontend, one method is to:
1) Install certbot
2) Open port 80 to your host
3) Point some forward dns to that host (some.forward.dns.com)
4) Run
```
certbot certonly --standalone --preferred-challenges http -d some.forward.dns.com
```
5) Pass the resulting certificate and key to frontend using the -tls-cert and -tls-key options.

## To run production SERVER

Example using server binary built from Makefile:

```
./lightwalletd --tls-cert cert.pem --tls-key key.pem --zcash-conf-path /etc/zebrad/zebrad.toml --log-file /logs/server.log
```

## Block cache

lightwalletd caches all blocks, which takes about an hour the first time it runs
lightwalletd. During this syncing, lightwalletd is fully available,
but block fetches are slower until the download completes.

After syncing, lightwalletd will start almost immediately,
because the blocks are cached in local files (by default, within
`/var/lib/lightwalletd/db`; you can specify a different location using
the `--data-dir` command-line option).

lightwalletd checks the consistency of these files at startup and during
operation as these files may be damaged by, for example, an unclean shutdown.
If the server detects corruption, it will automatically re-download blocks
from `zebrad` from that height, requiring up to an hour again (no manual
intervention is required). But this should occur rarely.

If lightwalletd detects corruption in these cache files, it will log
a message containing the string `CORRUPTION` and also indicate the
nature of the corruption.

## Darksidewalletd & Testing

lightwalletd now supports a mode that enables integration testing of itself and
wallets that connect to it. See the [darksidewalletd
docs](docs/darksidewalletd.md) for more information.

# Pull Requests

We welcome pull requests! We like to keep our Go code neatly formatted in a standard way,
which the standard tool [gofmt](https://golang.org/cmd/gofmt/) can do. Please consider
adding the following to the file `.git/hooks/pre-commit` in your clone:

```
#!/bin/sh

modified_go_files=$(git diff --cached --name-only -- '*.go')
if test "$modified_go_files"
then
    need_formatting=$(gofmt -l $modified_go_files)
    if test "$need_formatting"
    then
        echo files need formatting (then don't forget to git add):
        echo gofmt -w $need_formatting
        exit 1
    fi
fi
```

You'll also need to make this file executable:

```
$ chmod +x .git/hooks/pre-commit
```

Doing this will prevent commits that break the standard formatting. Simply run the
`gofmt` command as indicated and rerun the `git add` and `git commit` commands.
