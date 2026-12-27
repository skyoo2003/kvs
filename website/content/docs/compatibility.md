---
title: "Compatibility"
weight: 7
group: "Operations"
description: "What v1 will not break, what it leaves out, and the trust boundary."
---

A `v1` tag is a promise: what this page lists will not break until `v2`, and what it does not
list may change in any release. This is the page to read before pinning kvs in something you
have to keep running.

Versions follow [Semantic Versioning](https://semver.org/). Within `v1.x.y`, a new minor
release may add to the list below and a patch release may only fix behaviour that already
contradicts it.

## What v1 covers

### The wire protocols

All three protocols share one keyspace, and that stays true for the type all three can carry: a
string written over HTTP is readable over RESP and gRPC, and the reverse. RESP's lists, hashes,
sets, and sorted sets have no HTTP or gRPC representation, so asking either for a key holding
one is an error rather than a value.

| Protocol | Promised | Details |
|---|---|---|
| HTTP | `PUT`, `GET`, `DELETE` on `/v1/keys/{key}`, `/healthz` and `/readyz` — paths, methods, request and response bodies, status codes | [HTTP API](../http-api/) |
| gRPC | The service defined by the protobuf files under `api/kvsv1`, and the standard gRPC health service | `api/kvsv1` |
| RESP2 and RESP3 | The commands listed on the Redis API page, with the replies documented there | [Redis API](../redis-api/) |

For gRPC the `.proto` file is the contract. The Go identifiers `protoc` generates from it
follow `protoc`'s own rules, so they are promised only insofar as the proto is.

A RESP command that is not on the Redis API page is not promised, even if the server happens
to answer it.

### The command line

Every flag on the [CLI Usage](../cli/) page keeps its name, its meaning, and its default. Each
`kvs serve` setting keeps the config-file key and environment variable that set it too;
`--config`, `--version`, and `--help` have neither, because the CLI answers those itself rather
than passing them to the server. `kvs serve` with no flags
keeps asking for `:3456` for HTTP, `:3457` for gRPC, and `127.0.0.1:6379` for RESP — the
addresses are the promise, not that each one binds, because a default RESP port already taken
is logged and skipped rather than being fatal. `kvs version` keeps printing a version.

New flags may be added. Existing ones will not change under you.

### The Go library

Importing `github.com/skyoo2003/kvs/pkg/kvs` gets you:

The former module-root library path is no longer provided; update imports to this package path.

- `Store` and its constructors `NewStore` and `Open`, with `Get`, `Put`, `Delete`, `Read`,
  `Write`, `WriteRevision`, `Revision`, `Snapshot`, `Speculate`, `Watch`, `SetCodec`, and `Close`
- The transaction types `ReadTx` and `Tx`, and `Watch`
- `Entry`, and the `Codec` interface with `StringCodec`
- The sentinel errors `ErrKeyNotFound`, `ErrNoCodec`, `ErrUnsupportedValue`, and `ErrNotLeader`
  with `NotLeaderError`

The exact signatures live in [`pkg/kvs/testdata/api-surface.txt`][surface], which is generated from
the source and compared against it by a test on every run. Nothing can join or leave that file
without the change showing up in review.

[surface]: https://github.com/skyoo2003/kvs/blob/main/pkg/kvs/testdata/api-surface.txt

## What v1 does not cover

**Plumbing on `Store` and `Tx`.** `SetReplicator`, `SetLoading` and `Loading` with `ErrLoading`,
`ReplaceWith`, `ApplyReplicated`, `Freeze`, and `SpeculateBatch` with its `Speculation` are
exported so `internal/cluster` can reach them across the package boundary, and `SetDelta` with
`DeltaCodec` so `internal/server` can. They are not for callers importing this package, and may
change or disappear in a minor release.

**The RESP codec.** It is private under `internal/resp` because it exists so the server can
speak RESP2 and RESP3, not as a RESP library for other programs. The protocol kvs answers on the wire is
promised; its codec implementation is not.

**Anything under `internal/`.** The Go toolchain already stops you importing it; this is the
same statement in words.

**The on-disk format.** A data directory carries a `format` file naming the version that wrote
it, and kvs refuses to start on a directory whose version it does not recognize rather than
reading it and hoping. That refusal is the promise; the contents are not. Data written by one
release is not promised to be readable by another. v1.3.0 reads the formats every earlier v1 release
wrote and upgrades the directory in place, but those releases refuse the directory afterwards. An upgrade that
cannot read the old format means: drain, start the new version against an empty directory, load
the data again.

**Performance.** Throughput, latency, and memory are not part of the promise. kvs is built for
not losing writes, not for being fast, and a release may trade one for the other. Current
numbers, and how to reproduce them, are on the [performance page](../performance/).

**The Go version.** kvs builds with the Go release named in `go.mod`. A minor release may
require a newer one.

## Breaking it anyway

Something on this page can only be removed or changed in `v2`. Before that it gets deprecated
in a `v1.x` release — still working, marked in its documentation and in the release notes —
and stays that way until the next major.

One exception: a fix for a security vulnerability may break a promise in a minor release. When
that happens the release notes say so explicitly, in those words.

## Trust boundary

**kvs has no authorization and no TLS, and by default none of its listeners asks who you are.** Two
passwords change that, each for its own listeners. Both come from the config file or the environment;
there is deliberately no flag, because a flag puts the password in the process list.

- `resp_password`, or `KVS_RESP_PASSWORD`, makes the RESP listener require `AUTH` before it answers
  anything, cluster joins included, since `--join` goes through that listener rather than a second port
  with its own credentials.
- `http_grpc_password`, or `KVS_HTTP_GRPC_PASSWORD`, makes HTTP and gRPC require the password as a
  [bearer token](../http-api/#authentication). Only `/healthz`, `/readyz` and the gRPC health service
  answer without it.

**`resp_password` does not cover HTTP and gRPC.** All three serve the same data, so with only that one
set, anyone who can open a connection to the other two can read, change, and delete everything in the
keyspace. kvs logs a warning at startup when that is so and either listens beyond loopback.

No listener encrypts anything, so both passwords and all data cross the network in the clear. Where
someone could listen in, put a proxy that speaks TLS in front.

A node in a cluster has a fourth port, `--raft-addr`, for the other nodes. It has no password and no
encryption either, and neither password protects it. Anyone who reaches it can change everything
in the cluster, so only the nodes should.

The defaults reflect that unevenly, and it is worth knowing which is which:

| Listener | Default | Reachable from | Can require a password |
|---|---|---|---|
| HTTP | `:3456` | every interface | Yes, with `http_grpc_password` |
| gRPC | `:3457` | every interface | Yes, with `http_grpc_password` |
| RESP | `127.0.0.1:6379` | loopback only | Yes, with `resp_password` |

RESP defaults to loopback because port 6379 is scanned continuously across the public
internet. HTTP and gRPC do not, so a kvs started with defaults on a machine with a public
address is exposed on two ports.

Run kvs on a network you trust, or put something that authenticates in front of it. Do not put
a listener on a public address.

## Further Reading

- [Overview](../overview/) — installation and library usage
- [CLI Usage](../cli/) — every flag, config key, and environment variable
- [HTTP API](../http-api/) — REST endpoint details
- [Redis API](../redis-api/) — supported RESP commands and behaviour notes
- [Durability and Clustering](../clustering/) — what `--data-dir` and `--raft-addr` promise
- [Release Process](../release/) — how a version gets cut
