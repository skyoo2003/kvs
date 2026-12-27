---
title: "Overview"
weight: 1
group: "Getting started"
description: "What kvs is, how to install it, and a first run as a server or a Go library."
---

KVS is a lightweight key-value store and server written in Go. Import it as a library, or run it as a server that existing Redis and Valkey clients can connect to. The server answers a [subset of Redis commands](../redis-api/), not all of them, and serves the same keyspace over HTTP and gRPC. The keyspace lives in memory by default, and on disk or across a cluster when asked.

## Features

- **Key-value store** — thread-safe `Store` with `Get`, `Put`, `Delete`; in memory unless given a data directory
- **HTTP server** — JSON REST API at `/v1/keys/{key}` with a liveness check at `/healthz` and a readiness check at `/readyz`
- **gRPC server** — protobuf-based KV service with gRPC health checking
- **Redis/Valkey API** — RESP2 and RESP3 server on `127.0.0.1:6379`, so `redis-cli`, `go-redis`, and `node-redis` connect directly; streams, blocking commands, and ACLs are not implemented
- **Durability** — `--data-dir` appends every change to a log and replays it at startup, so the keyspace survives a restart
- **Clustering** — `--raft-addr` joins a Raft cluster, so losing the leader costs an election rather than a person
- **Cobra/Viper CLI** — `serve` command with configurable listen addresses
- **Library** — import `github.com/skyoo2003/kvs/pkg/kvs` in Go programs for the store itself; the servers and clustering come with the `kvs` binary
- **Docker** — container images published to `ghcr.io/skyoo2003/kvs`

## Installation

### Homebrew

```sh
brew install skyoo2003/tap/kvs
```

### Release binaries

Archives for macOS, Linux, and Windows, with their checksums, are on the
[releases page](https://github.com/skyoo2003/kvs/releases/latest).

### From source

```sh
go install github.com/skyoo2003/kvs/cmd/kvs@latest
```

A binary installed this way prints `dev` for `kvs version`, because only release builds have the version
stamped in. `go version -m $(which kvs)` shows the module version.

### Docker

```sh
docker run -p 3456:3456 -p 3457:3457 -p 6379:6379 \
  -e KVS_RESP_ADDR=:6379 ghcr.io/skyoo2003/kvs:latest-alpine
```

## Quick Start

### CLI

```sh
kvs serve                          # HTTP (:3456), gRPC (:3457), RESP (127.0.0.1:6379)
kvs serve --http-addr :8080        # custom HTTP address
kvs serve --resp-addr :6379        # expose RESP beyond loopback
kvs serve --data-dir /var/lib/kvs  # keep the keyspace across restarts
kvs version                        # print version
```

Every flag, and how to set it from a config file or the environment, is on the
[CLI Usage](../cli/) page. What `--data-dir` and clustering promise is on
[Durability and Clustering](../clustering/).

### Library

Import `github.com/skyoo2003/kvs/pkg/kvs` to use KVS as a library:

```go
package main

import (
	"fmt"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

func main() {
	store := kvs.NewStore()
	_ = store.Put("language", "go")

	value, _ := store.Get("language")
	fmt.Println(value)
}
```

## Compatibility

What `v1` promises not to break, what it deliberately leaves out, and the trust boundary kvs
assumes are on the [Compatibility](../compatibility/) page.

## License

Apache License 2.0. See [LICENSE](https://github.com/skyoo2003/kvs/blob/main/LICENSE) and
[NOTICE](https://github.com/skyoo2003/kvs/blob/main/NOTICE) for details.
