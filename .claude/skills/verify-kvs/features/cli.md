# CLI

The `kvs` command prints its version and help, runs the server from flags, a config file or the
environment, and refuses a configuration that cannot work with a message that says why.

## Sub-features

- `cli-version` prints the build version.
- `cli-help` lists commands and flags.
- `cli-config` reads settings from a file and from `KVS_*` variables.
- `cli-refuse` exits 1 with a reason for a bad command, file, address or cluster setup.

## How to get to it (user POV)

- Run `kvs version` or `kvs -v`.
- Run `kvs`, `kvs --help` or `kvs serve --help`.
- Run `kvs serve` with flags, with `--config <file>`, or with `KVS_*` variables set.

## Driving it with verify.sh

Preconditions:

- `$V up memory`, `export KVS_VERIFY_FEATURE=cli`, `S=dist/verify/${KVS_VERIFY_RUN:-default}/scratch`.
- `P=${KVS_VERIFY_PORT:-17379}`, which node 0 is already holding.

- **Version.** `$V cli version` and `$V cli -v` both print `verify-<run>`, the version `up` stamps in.
- **Help.** `$V cli` and `$V cli --help` list `serve`, `recover` and `version`. `$V cli serve --help` lists `--http-addr`, `--grpc-addr`, `--resp-addr`, `--data-dir`, `--raft-addr`, `--join` and `--node-id`.
- **Unknown command.** `$V cli bogus` prints `unknown command "bogus" for "kvs"` and exits 1.
- **Missing config.** `$V cli --config /nonexistent.yaml version` prints `no such file or directory` and exits 1.
- **Flag refusal.** `$V cli serve --raft-addr 127.0.0.1:17999` prints `a cluster needs --data-dir` and exits 1.
- **Config file is read.** `printf 'raft_addr: "127.0.0.1:17999"\n' > $S/c.yaml`, then `$V cli --config $S/c.yaml serve` gives the same refusal, which only the file could have caused.
- **Environment is read.** `KVS_RAFT_ADDR=127.0.0.1:17999 $V cli serve` gives the same refusal.
- **No identity.** `$V cli serve --resp-addr none --data-dir $S/x --raft-addr 127.0.0.1:17999` prints `a cluster needs --node-id` and exits 1.
- **Taken address.** `$V cli serve --resp-addr 127.0.0.1:$P` prints `address already in use` and `pick another --resp-addr`, and exits 1.
- **Proof.** `dist/verify/<run>/evidence/cli.log` holds all of the above.

## Gotchas

- `$V cli serve` with settings that do work starts a real server on the default ports, 3456 and 3457
  on every interface, until the 10 second limit kills it with exit 124. Use `up` for a server that runs.
- There is no password flag, on purpose. The passwords come from `KVS_RESP_PASSWORD` and
  `KVS_HTTP_GRPC_PASSWORD`, or the config file.
- A released binary prints its release version, and a plain `make build` prints `dev`.
