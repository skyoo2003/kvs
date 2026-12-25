# HTTP API

A JSON API reads, writes and deletes string values by key, on the same keyspace the Redis and gRPC
APIs use.

## Sub-features

- `http-put`, `http-get` and `http-delete` work on one key.
- `http-errors` answers each bad request with a status and a JSON `error`.
- `http-shared` shows keys written over another protocol.
- `http-health` answers `/healthz`.

## How to get to it (user POV)

- `GET`, `PUT` and `DELETE` on `http://<http-addr>/v1/keys/<key>` (`--http-addr`, by default `:3456`).
- `GET http://<http-addr>/healthz`.

## Driving it with verify.sh

Preconditions:

- `$V up memory`, and `export KVS_VERIFY_FEATURE=http-api`.

- **Health.** `$V http 0 GET /healthz` answers `200` with no body, and so does `$V http 0 GET /readyz`.
- **Put.** `$V http 0 PUT /v1/keys/k '{"value":"v1"}'` answers `204`.
- **Get.** `$V http 0 GET /v1/keys/k` answers `200` and `{"key":"k","value":"v1"}`.
- **Shared keyspace.** `$V resp 0 GET k` prints `v1`. After `$V resp 0 SET fromredis r`, `$V http 0 GET /v1/keys/fromredis` shows `r`.
- **Missing key.** `$V http 0 GET /v1/keys/nope` answers `404` and `{"error":"key not found"}`.
- **Bad body.** `$V http 0 PUT /v1/keys/k '{"nope":1}'` answers `400` and `{"error":"invalid request body"}`. `$V resp 0 GET k` still prints `v1`.
- **No key.** `$V http 0 GET /v1/keys/` answers `400` and `{"error":"key is required"}`.
- **Wrong method.** `$V http 0 POST /v1/keys/k` answers `405` and `{"error":"method not allowed"}`.
- **Not a string.** After `$V resp 0 HSET h a 1`, `$V http 0 GET /v1/keys/h` answers `500` and `{"error":"stored value is not a string"}`.
- **Delete.** `$V http 0 DELETE /v1/keys/k` answers `204`, `$V resp 0 EXISTS k` prints `0`, and a second delete answers `404`.
- **Proof.** `dist/verify/<run>/evidence/http-api.log` holds all of the above.

## Gotchas

- `$V http` exits 0 on a 4xx or 5xx. Assert on the status line.
- `/healthz` says only that the process is listening. It is not proof that writes work.
- The `409` a cluster follower gives is in [clustering](./clustering.md).
