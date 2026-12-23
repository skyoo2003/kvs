# gRPC API

The `KVStore` service gets, puts and deletes string values by key on the shared keyspace, and the
standard gRPC health service reports the server's status.

## Sub-features

- `grpc-put`, `grpc-get` and `grpc-delete` work on one key.
- `grpc-errors` maps each failure to a status code.
- `grpc-health` answers the standard health check.

## How to get to it (user POV)

- Call `Get`, `Put` or `Delete` on the service in `api/kvsv1/kvs.proto` at the gRPC address
  (`--grpc-addr`, by default `:3457`), usually through the generated Go client in `api/kvsv1`.
- Call `grpc.health.v1.Health/Check` at the same address.

## Driving it with verify.sh

Preconditions:

- `$V up memory`, and `export KVS_VERIFY_FEATURE=grpc-api`.

- **Health.** `$V grpc 0 health` prints `OK status:SERVING`.
- **Put.** `$V grpc 0 put gk gv` prints `OK`.
- **Get.** `$V grpc 0 get gk` prints `OK`, `key:"gk"` and `value:"gv"`.
- **Shared keyspace.** `$V http 0 GET /v1/keys/gk` shows `{"key":"gk","value":"gv"}`.
- **Delete.** `$V grpc 0 delete gk` prints `OK`, then `$V grpc 0 get gk` exits 1 with `code = NotFound desc = key not found`.
- **No key.** `$V grpc 0 put` exits 1 with `code = InvalidArgument desc = key is required`.
- **Not a string.** After `$V resp 0 HSET h a 1`, `$V grpc 0 get h` exits 1 with `code = Internal desc = stored value is not a string`.
- **Proof.** `dist/verify/<run>/evidence/grpc-api.log` holds all of the above.

## Gotchas

- The server has no reflection, so `grpcurl` needs `-proto api/kvsv1/kvs.proto`. `$V grpc` uses the
  generated client and needs nothing extra.
- The spacing between fields in a printed reply varies from build to build. Match the fields, not
  the whole line.
- `up` builds the client along with the server. After changing the proto and its stubs, `down` and
  `up` again; `doctor` compares only the server binary.
