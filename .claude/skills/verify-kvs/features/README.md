# kvs verification map

The maintained source for verifying what a kvs user sees. Read this index, then follow the
matching feature file.

## Baseline preconditions

- `V=.claude/skills/verify-kvs/verify.sh`, run from the repo root.
- `$V up <mode>` returned 0 in the mode the feature file names, and `$V doctor` exits 0.
- The keyspace is empty. Run `down` then `up` to get back there between features.

## Driving conventions

- Set `KVS_VERIFY_FEATURE` to the feature file's name so each feature gets its own transcript.
- Commands are literal. Node numbers are positions in the run, not roles: after a failover, ask
  `$V leader`.
- Poll for a state that takes time. Do not add a fixed sleep and hope.

## Proof and skip reporting

- Capture the action and the state read back afterwards.
- Report a skipped entry point as skipped, with the command tried and what was missing. A result
  over RESP does not prove HTTP or gRPC.
- If an expected result does not appear, report the failure. Do not loosen the step.

## Feature entry contract

Each file has an H1 and a one-paragraph description, then exactly four H2s: `Sub-features`,
`How to get to it (user POV)`, `Driving it with verify.sh`, `Gotchas`. Keep implementation details
out.

## Features

- [Redis API](./redis-api.md): data types, expiry, transactions, scripts, pub/sub, password.
- [HTTP API](./http-api.md): key reads, writes and deletes over JSON, and each error status.
- [gRPC API](./grpc-api.md): the same three operations over gRPC, and its status codes.
- [Durability](./durability.md): what survives a crash, a torn log, and a foreign data directory.
- [Clustering](./clustering.md): replication, redirects, failover, rejoin, loss of the majority.
- [CLI](./cli.md): version, help, config file and environment, refused starts.

Not mapped: the Go library, the published container image, and the documentation site.
