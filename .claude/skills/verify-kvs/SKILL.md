---
name: verify-kvs
description: Launch a disposable kvs server built from this tree and drive it over its real surfaces (Redis/RESP, HTTP, gRPC, the kvs CLI, a three-node Raft cluster), capturing transcripts as proof. Use when asked to verify, prove, reproduce or demo kvs behavior in the running binary, or after changing cmd/, internal/ or pkg/kvs, beyond what go test covers.
---

# Verify kvs

kvs is a key-value server: one binary, `kvs serve`, answering RESP (redis-cli), HTTP and gRPC over
one keyspace. RESP is the primary surface. `verify.sh` builds the tree, runs it on ports of its
own, drives it, and records every exchange.

Run everything from the repo root:

```sh
V=.claude/skills/verify-kvs/verify.sh
$V help
```

Needs `go`, `redis-cli` (7 or later, for `-e`), `curl`, `lsof` and `timeout` on `PATH`. The
embeddable library (`pkg/kvs`) is also a surface, but `go test ./pkg/kvs` is how to exercise it.

## Launch

```sh
$V up durable     # one node with --data-dir. Or: memory (no data dir), cluster (three Raft nodes)
```

It builds into its own scratch directory, so `dist/kvs` is left alone, and starts from an empty
data dir; there is nothing to migrate or seed. When it returns 0 the server is usable: every node
has answered RESP `PING`, HTTP `/healthz` and the gRPC health check, and in `cluster` mode all
three nodes are members. It prints each node's ports and log path. The first build on a cold
module cache takes about half a minute; later ones take seconds.

| Variable | Default | Meaning |
|---|---|---|
| `KVS_VERIFY_RUN` | `default` | Names the run and its directory |
| `KVS_VERIFY_PORT` | `17379` | Base port. Node *i* uses +*i* RESP, +10+*i* HTTP, +20+*i* gRPC, +30+*i* Raft |
| `KVS_VERIFY_FEATURE` | `drive` | Names the transcript the next commands append to |
| `KVS_VERIFY_PASSWORD` | unset | Starts the server with a RESP password, and is what `resp` logs in with |

Two runs can live side by side: give each its own `KVS_VERIFY_RUN` and a `KVS_VERIFY_PORT` at
least 40 apart, and export both for every command of that run. `up` refuses a taken port or an
existing run name. Never drive a kvs or Redis this script did not start, such as one on 6379.

## Doctor

```sh
$V doctor
```

Run it after `up`, and first whenever a result looks odd. It exits 0 only if the running binary
matches the working tree, each node is this run's own process holding its own ports, all three
protocols answer, and a cluster has a leader. After editing Go code it fails with `binary is older
than the working tree`: `down`, then `up`. A node you stopped on purpose shows as a `FAIL` line.

## Drive

```sh
export KVS_VERIFY_FEATURE=redis-api          # transcript name; use the feature file's name
$V resp 0 SET greeting hello                 # redis-cli against node 0
printf 'MULTI\nINCR n\nEXEC\n' | $V resp 0   # no command: stdin lines over one connection
$V http 0 GET /v1/keys/greeting              # curl -i; an optional last argument is the body
$V grpc 0 get greeting                       # get|put|delete|health; grpc.go, as there is no reflection
$V cli version                               # the built binary itself, killed after 10s
$V stop 0 KILL; $V start 0                   # crash and restart a node; TERM is the default signal
$V leader                                    # wait for a leader and print its node number
```

Exit codes: `resp` is 1 on an error reply and `grpc` is 1 on an error status. `http` is 0 for any
HTTP response, so read the status line. `cli` passes the binary's own through.

What to drive is in [features/README.md](features/README.md): pick the matching file and cover
every entry point it lists.

## Evidence

Everything lands in `dist/verify/<run>/evidence/`, which git ignores:

- `<feature>.log` has each `resp`, `http`, `grpc` and `cli` command with a UTC time, its input,
  its output and its exit code.
- `node<i>.log` is each server's own log, copied there by `down`.

`stop`, `start`, `leader` and `doctor` are not in the transcript. Append them when they are part
of the proof: `$V doctor | tee -a dist/verify/<run>/evidence/<feature>.log`.

A proof has to:

- go through a real listener or the real binary, never a Go test hook;
- hold the action and the state it left, with the state read back by a separate command and, for a
  write, over a different protocol where the value is a string;
- restart the node with `stop 0 KILL` then `start 0` for any claim about durability;
- quote the refusal text for any claim that something is rejected.

Nothing here is mocked, and kvs has no dry-run mode.

## Cleanup

```sh
$V down
```

Stops only the processes this run started, by pid and after checking the pid still runs this run's
binary, then deletes `dist/verify/<run>/scratch` (binary, data dirs, pid files). The evidence
stays. Run it after a failed attempt too; it is safe to repeat. `make clean` deletes all of
`dist/`, evidence included, so copy out anything worth keeping first.
