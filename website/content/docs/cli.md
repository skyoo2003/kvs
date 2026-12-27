---
title: "CLI Usage"
weight: 2
group: "Getting started"
description: "Every command and flag, and how to set them from a config file or the environment."
---

The `kvs` binary exposes a Cobra-based CLI for interacting with the key-value store.

## Commands

### `serve`

Start the HTTP, gRPC, and RESP servers.

```sh
$ kvs serve
$ kvs serve --http-addr :8080
$ kvs serve --grpc-addr :50051
$ kvs serve --resp-addr :6379
$ kvs serve --resp-addr none
$ kvs serve --data-dir /var/lib/kvs                     # keep the keyspace across restarts
$ kvs serve --data-dir /var/lib/kvs \
            --raft-addr 10.0.0.1:7901 \
            --resp-addr 10.0.0.1:6379                   # first node of a cluster
$ kvs serve --data-dir /var/lib/kvs \
            --raft-addr 10.0.0.2:7901 \
            --resp-addr 10.0.0.2:6379 \
            --join 10.0.0.1:6379                        # join that cluster
$ kvs --config config.yaml serve
```

| Flag | Description | Default |
|------|-------------|---------|
| `--http-addr` | HTTP listen address | `:3456` |
| `--grpc-addr` | gRPC listen address | `:3457` |
| `--resp-addr` | Redis/Valkey (RESP) listen address, `none` to disable | `127.0.0.1:6379` |
| `--data-dir` | Directory to keep the keyspace in; empty keeps it in memory only | — (in memory) |
| `--raft-addr` | Address the other cluster nodes reach this one on; enables clustering | — (no cluster) |
| `--join` | Redis address of a node already in the cluster; omit on the first node. Ignored without `--raft-addr` | — (starts a cluster) |
| `--node-id` | Stable identity, and the address clients are redirected to | `--resp-addr` |
| `--config` | Path to Viper-compatible config file | — |

If the default RESP port is already taken, kvs warns and starts without it. An address you
name yourself has to bind, or `serve` fails.

`--raft-addr` has to name an address the other nodes can actually reach it on, so a bare
`:7901` is refused — `local bind address is not advertisable` — where `127.0.0.1:7901` or
`10.0.0.1:7901` is accepted. It also needs `--data-dir`, because the Raft log has to live
somewhere, and a `--node-id`, which it borrows from `--resp-addr` unless you say otherwise, so
`--resp-addr none` means naming one yourself. All three are refused at startup rather than
surfacing later. What a cluster does and does not promise is on the
[Durability and Clustering](../clustering/) page.

### Configuration without flags

Every `serve` flag has a config file and environment equivalent. The two passwords have **only**
those: a credential passed as an argument is visible to anything that can list processes. Neither
covers the other's listeners, so set both to close all three.

| Setting | Config key | Environment |
|---------|-----------|-------------|
| HTTP address | `http_addr` | `KVS_HTTP_ADDR` |
| gRPC address | `grpc_addr` | `KVS_GRPC_ADDR` |
| RESP address | `resp_addr` | `KVS_RESP_ADDR` |
| RESP password | `resp_password` | `KVS_RESP_PASSWORD` |
| HTTP and gRPC password | `http_grpc_password` | `KVS_HTTP_GRPC_PASSWORD` |
| Data directory | `data_dir` | `KVS_DATA_DIR` |
| Raft address | `raft_addr` | `KVS_RAFT_ADDR` |
| Cluster to join | `join` | `KVS_JOIN` |
| Node identity | `node_id` | `KVS_NODE_ID` |

### `recover`

Make a new cluster out of the data directory of one stopped node, after the majority was lost for good.
Read [When the majority is lost for good](../clustering/#when-the-majority-is-lost-for-good) first: what the
directory does not hold is lost.

```sh
$ kvs recover --data-dir /var/lib/kvs --raft-addr 10.0.0.1:7901 --node-id 10.0.0.1:6379        # only look
$ kvs recover --data-dir /var/lib/kvs --raft-addr 10.0.0.1:7901 --node-id 10.0.0.1:6379 --yes  # do it
```

| Flag | Description | Default |
|------|-------------|---------|
| `--data-dir` | Directory of the node to recover from | — (required) |
| `--raft-addr` | Address the other cluster nodes will reach this one on | — (required) |
| `--node-id` | Identity this node had in the cluster | `resp_addr`, as for `serve` |
| `--yes` | Go ahead; without it the command prints what it would do and changes nothing | off |

The first three have the config keys and environment variables that `serve` has. `--yes` has none. The command
exits 1 and changes no data if the directory is in use, is not a cluster node's, holds no entries, has a format this build
does not know, or belongs to a cluster without that node id.

### `version`

Print the CLI version.

```sh
$ kvs version
$ kvs -v
```

A release binary prints its version without the `v`, such as `1.3.1`. One built from source, with `go install`
too, prints `dev`. `go version -m $(which kvs)` shows the module version of such a binary.

### `completion` and `help`

`kvs completion <shell>` prints a completion script for `bash`, `zsh`, `fish`, or `powershell`.
`kvs help <command>` prints the same text as `--help`.

## Available Flags

| Flag | Description |
|------|-------------|
| `--help`, `-h` | Show help for any command |
| `-v` | Show version information |
| `--config` | Path to config file |

## Further Reading

- [Overview](../overview/) — library usage and installation
- [HTTP API](../http-api/) — REST endpoint details
- [gRPC API](../grpc-api/) — the service, its status codes, and how to call it
- [Redis API](../redis-api/) — supported RESP commands and behaviour notes
- [Durability and Clustering](../clustering/) — what `--data-dir` and `--raft-addr` promise
- [Go package reference](https://pkg.go.dev/github.com/skyoo2003/kvs/pkg/kvs)
