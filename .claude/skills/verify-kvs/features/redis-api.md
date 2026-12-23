# Redis API

Any RESP2 client, `redis-cli` included, can use kvs as if it were Redis: strings, hashes, lists,
sets, sorted sets, expiry, transactions, Lua scripts and publish/subscribe, optionally behind a
password.

## Sub-features

- `resp-types` stores and reads each data type, and refuses a command for the wrong type.
- `resp-expiry` expires keys.
- `resp-multi` runs a transaction.
- `resp-script` runs a Lua script against the keyspace.
- `resp-pubsub` delivers a published message to a subscriber.
- `resp-auth` requires a password when one is set.
- `resp-unsupported` answers an unimplemented command with an error.

## How to get to it (user POV)

- Point `redis-cli` or any RESP2 client library at the RESP address (`--resp-addr`, by default
  `127.0.0.1:6379`).
- Set `KVS_RESP_PASSWORD`, or `resp_password` in the config file, to require `AUTH`.

## Driving it with verify.sh

Preconditions:

- `$V up memory`, and `export KVS_VERIFY_FEATURE=redis-api`.

- **String and expiry.** `$V resp 0 SET greeting hello EX 100` prints `OK`; `$V resp 0 GET greeting` prints `hello`; `$V resp 0 TTL greeting` prints 100 or slightly less.
- **Expiry fires.** `$V resp 0 SET brief x PX 200`, then after a second `$V resp 0 EXISTS brief` prints `0`.
- **Hash.** `$V resp 0 HSET h a 1 b 2` prints `2`; `$V resp 0 HGETALL h` prints both pairs.
- **List.** `$V resp 0 RPUSH l x y` prints `2`; `$V resp 0 LRANGE l 0 -1` prints `x` then `y`.
- **Set.** `$V resp 0 SADD s m` prints `1`; `$V resp 0 SMEMBERS s` prints `m`.
- **Sorted set.** `$V resp 0 ZADD z 1 one 2 two` prints `2`; `$V resp 0 ZRANGE z 0 -1 WITHSCORES` prints `one 1 two 2`, one per line.
- **Wrong type.** `$V resp 0 LPUSH greeting x` prints `WRONGTYPE Operation against a key holding the wrong kind of value` and exits 1.
- **Transaction.** `printf 'MULTI\nINCR n\nINCR n\nEXEC\n' | $V resp 0` prints `OK`, `QUEUED`, `QUEUED`, `1`, `2`. `$V resp 0 GET n` prints `2`.
- **Script.** `$V resp 0 EVAL "return redis.call('INCRBY', KEYS[1], ARGV[1])" 1 counter 5` prints `5`, and `$V resp 0 GET counter` prints `5`.
- **Pub/sub.** `timeout 3 $V resp 0 SUBSCRIBE news & sleep 1; $V resp 0 PUBLISH news hi; wait`. `PUBLISH` prints `1`, and the subscriber prints `message`, `news`, `hi`.
- **Unsupported command.** `$V resp 0 BLPOP l 1` prints `ERR unknown command 'BLPOP'` and exits 1.
- **Password.** `$V down`, `export KVS_VERIFY_PASSWORD=s3cret`, `$V up memory`. `$V resp 0 PING` prints `PONG`. `KVS_VERIFY_PASSWORD= $V resp 0 PING` prints `NOAUTH Authentication required.` and exits 1. `KVS_VERIFY_PASSWORD=wrong $V resp 0 PING` prints `WRONGPASS`. Then `unset KVS_VERIFY_PASSWORD` once this run is down.
- **Proof.** `dist/verify/<run>/evidence/redis-api.log` holds all of the above.

## Gotchas

- Each `$V resp` call is a new connection. `MULTI`, `WATCH` and `CLIENT SETNAME` need the stdin form.
- A missing key prints an empty line and exits 0. Use `EXISTS` to tell it from an empty string.
- Hash and set order is not stable. Compare as sets.
- `SUBSCRIBE` never returns by itself; keep the `timeout`. Its transcript entry can interleave with
  the publisher's.
- The password covers RESP only. HTTP and gRPC stay open, by design.
