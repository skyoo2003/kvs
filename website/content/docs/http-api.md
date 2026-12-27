---
title: "HTTP API"
weight: 3
group: "APIs"
description: "The JSON endpoints for keys and health checks, with their status codes."
---

The HTTP server exposes a JSON REST API for key-value operations.

## Authentication

The API is open to anyone who can connect unless you set `http_grpc_password` in the config file or
`KVS_HTTP_GRPC_PASSWORD` in the environment. It covers HTTP and gRPC, and is separate from the Redis API's
`resp_password`, which covers neither. There is no flag for it, because an argument is visible to anything
that can list processes.

```sh
KVS_HTTP_GRPC_PASSWORD=s3cret kvs serve
curl -H "Authorization: Bearer s3cret" http://localhost:3456/v1/keys/mykey
```

A request without the right password gets `401`. `/healthz` and `/readyz` never need it. gRPC clients send
the same `Bearer s3cret` in the `authorization` metadata and get `UNAUTHENTICATED` otherwise, except from
the [health service](../grpc-api/#health).

Use printable ASCII with no space at either end, since a header carries nothing else reliably. kvs has no
TLS, so the password crosses the network in the clear: see the [trust boundary](../compatibility/#trust-boundary).

## Endpoints

### `GET /v1/keys/{key}`

Retrieve a value by key.

```sh
curl http://localhost:3456/v1/keys/mykey
```

Response `200`:
```json
{"key": "mykey", "value": "hello"}
```

Response `404`:
```json
{"error": "key not found"}
```

### `PUT /v1/keys/{key}`

Store a value.

```sh
curl -X PUT http://localhost:3456/v1/keys/mykey \
  -H "Content-Type: application/json" \
  -d '{"value": "hello"}'
```

Response `204` (no content). `value` is required; an empty string is a value.
The whole body may be up to 64 MiB; write anything larger over the [Redis API](../redis-api/). In a cluster
one write takes [about 8 MiB](../clustering/#what-it-does-not), whichever API it comes through.

### `DELETE /v1/keys/{key}`

Delete a key.

```sh
curl -X DELETE http://localhost:3456/v1/keys/mykey
```

Response `204` (no content).

Response `404`:
```json
{"error": "key not found"}
```

### `GET /healthz`

Health check endpoint.

```sh
curl http://localhost:3456/healthz
```

Response `200` (no content).

### `GET /readyz`

Whether this node answers reads, and a write sent to it now would be taken. Point a load balancer or a
readiness probe here.

```sh
curl http://localhost:3456/readyz
```

Response `200` (no content) if this node takes writes, or if it is a follower and knows the leader.
Reads work there, and a write is refused with the leader's address.

Response `503` with the reason otherwise. That is a node that is cut off from the majority of its
cluster, one that waits for an election, one that has started and not caught up with its cluster yet, or
one whose log failed and that refuses writes until it is restarted.

## Error Responses

Errors from the endpoints above have a JSON body. Any other path answers `404` in plain text.

```json
{"error": "description of the error"}
```

| Status | Description |
|--------|-------------|
| `400` | Key is missing, request body is invalid, or either is not valid UTF-8 |
| `401` | `http_grpc_password` is set and the request does not carry it |
| `404` | Key not found |
| `405` | Method not allowed |
| `409` | This node is in a cluster and is not the leader, so it cannot take the write |
| `413` | Request body is larger than 64 MiB, or the write is too large for a cluster |
| `503` | This node has started and not caught up with its cluster yet, so it refuses reads. From `/readyz` also: it takes no writes and knows no node that does |
| `500` | Internal server error, or the stored value is not a string or not valid UTF-8. In a cluster, a write may still have been applied |

JSON carries text, so a binary value written over the [Redis API](../redis-api/) has to be read
over it too. gRPC refuses one the same way, with `INTERNAL`.

A `409` names the leader in its message, so a client can be pointed at the node that will take
the write:

```json
{"error": "not the leader, 127.0.0.1:6381 is"}
```

During an election nobody is the leader yet and the message says so instead. Reads are
unaffected: any node that has caught up since it started answers `GET`, though a follower's copy may be
behind the leader. See [Durability and Clustering](../clustering/).

`GET /healthz` reports that this process is listening and nothing more — a node cut off from the
cluster's majority, unable to accept a single write, still answers `200`. `GET /readyz` answers `503` there. Do not restart
a node because of `/readyz`, since a restart brings back neither the majority nor a full disk.
