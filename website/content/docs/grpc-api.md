---
title: "gRPC API"
weight: 4
group: "APIs"
description: "The KVStore service, its status codes, and how to call it."
---

The gRPC server listens on `:3457` and serves the same keyspace as the [HTTP](../http-api/) and
[Redis](../redis-api/) APIs. The contract is
[`api/kvsv1/kvs.proto`](https://github.com/skyoo2003/kvs/blob/main/api/kvsv1/kvs.proto).

## Methods

The service is `kvsv1.KVStore`.

| Method | Request | Response |
|---|---|---|
| `Get` | `key` | `key`, `value` |
| `Put` | `key`, `value` | empty |
| `Delete` | `key` | empty |

`Put` with no `value` stores an empty string, because proto3 does not tell the two apart. HTTP refuses such a
request.

## Call it from the command line

The server does not support reflection, so give [`grpcurl`](https://github.com/fullstorydev/grpcurl) the proto
file. From a checkout of kvs:

```sh
$ grpcurl -plaintext -import-path api/kvsv1 -proto kvs.proto \
    -d '{"key": "mykey", "value": "hello"}' localhost:3457 kvsv1.KVStore/Put
{}
$ grpcurl -plaintext -import-path api/kvsv1 -proto kvs.proto \
    -d '{"key": "mykey"}' localhost:3457 kvsv1.KVStore/Get
{
  "key": "mykey",
  "value": "hello"
}
```

If `http_grpc_password` is set, add `-H 'authorization: Bearer s3cret'`.

## Call it from Go

```go
package main

import (
	"context"
	"fmt"
	"log"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/skyoo2003/kvs/api/kvsv1"
)

func main() {
	conn, err := grpc.NewClient("localhost:3457",
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()

	client := kvsv1.NewKVStoreClient(conn)
	ctx := context.Background()

	if _, err := client.Put(ctx, &kvsv1.PutRequest{Key: "mykey", Value: "hello"}); err != nil {
		log.Fatal(err)
	}

	reply, err := client.Get(ctx, &kvsv1.GetRequest{Key: "mykey"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(reply.GetValue())
}
```

For another language, generate a client from the proto file.

## Status codes

| Code | When |
|---|---|
| `INVALID_ARGUMENT` | The key is empty, or the write is [too large for a cluster](../clustering/#what-it-does-not) |
| `NOT_FOUND` | `Get` or `Delete` on a key that does not exist |
| `FAILED_PRECONDITION` | This node is in a cluster and is not the leader. The message names the leader, if there is one |
| `UNAVAILABLE` | `Get` on a node that has started and not caught up with its cluster yet |
| `UNAUTHENTICATED` | `http_grpc_password` is set and the request does not carry it |
| `RESOURCE_EXHAUSTED` | The request is larger than 4 MiB |
| `INTERNAL` | The stored value is not a string or not valid UTF-8, or the server failed. In a cluster, a write may still have been applied |

Write a larger value over the [Redis API](../redis-api/), or over HTTP up to 64 MiB. gRPC clients in Go also refuse a
response over 4 MiB unless you raise `grpc.MaxCallRecvMsgSize`.

## Authentication

gRPC and HTTP share one password. Send it as `Bearer <password>` in the `authorization` metadata. See
[HTTP authentication](../http-api/#authentication) for how to set it. kvs has no TLS, so the password crosses the
network in the clear.

## Health

The standard `grpc.health.v1.Health` service answers without a password. It reports `SERVING` for as long as the process
listens, also on a node that has lost the majority of its cluster. To find out whether a node takes reads and writes,
use [`GET /readyz`](../http-api/#get-readyz) over HTTP.
