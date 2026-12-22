`lightwalletd-example.yml` sets `grpc-bind-addr`. It used the old name
`bind-addr`, which is ignored, so a server started from the example listened
on 127.0.0.1:9067 instead of 0.0.0.0:9067. The unused `cache-size` key is
gone, `log-level` is a valid level, and the TLS paths are spelled correctly.
