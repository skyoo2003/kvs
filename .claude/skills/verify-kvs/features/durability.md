# Durability

With `--data-dir`, every acknowledged write survives a crash and a restart, whichever protocol it
came through. Without it the keyspace starts empty each time.

## Sub-features

- `durable-crash` keeps acknowledged writes across a SIGKILL.
- `durable-torn` drops a write that a crash cut short, says so, and keeps everything before it.
- `durable-damaged` refuses to start on a log damaged before its last write, and leaves the file alone.
- `durable-format` refuses a data directory of a format it does not understand.
- `durable-off` starts empty in memory mode.

## How to get to it (user POV)

- Run `kvs serve --data-dir <dir>`, or set `KVS_DATA_DIR` or `data_dir` in the config file.
- Restart kvs on the same directory.

## Driving it with verify.sh

Preconditions:

- `$V up durable`, and `export KVS_VERIFY_FEATURE=durability`.
- `S=dist/verify/${KVS_VERIFY_RUN:-default}/scratch`. Node 0's directory is `$S/data0`.

- **Write over each protocol.** `$V resp 0 SET kept yes`, `$V resp 0 SET ttl x EX 500`, `$V resp 0 HSET h f v`, `$V http 0 PUT /v1/keys/viahttp '{"value":"h"}'`, `$V grpc 0 put viagrpc g`.
- **Crash and restart.** `$V stop 0 KILL`, then `$V start 0`. `$V resp 0 MGET kept viahttp viagrpc` prints `yes`, `h`, `g`. `$V resp 0 HGET h f` prints `v`. `$V resp 0 TTL ttl` prints a little under 500, not -1.
- **Torn tail.** `$V stop 0`, `printf torn >> $S/data0/kvs.log`, `$V start 0`. `$S/node0.log` gains a line with `ends in a write that a crash cut short`. `$V resp 0 GET kept` prints `yes`.
- **Damaged log.** `$V stop 0`, `cp $S/data0/kvs.log $S/log.ok`, `printf X | dd of=$S/data0/kvs.log bs=1 seek=30 conv=notrunc`. `$V start 0` exits 1 and shows `is damaged 0 bytes in`. Restore with `cp $S/log.ok $S/data0/kvs.log`, then `$V start 0` and `$V resp 0 GET kept` prints `yes`.
- **Foreign format.** `$V stop 0`, `cp $S/data0/format $S/format.ok`, `echo 999 > $S/data0/format`. `$V start 0` exits 1 and shows `is format 999 and this build understands format`. Restore with `cp $S/format.ok $S/data0/format`, then `$V start 0` and `$V resp 0 GET kept` prints `yes`.
- **Memory mode.** `$V down`, `$V up memory`, `$V resp 0 SET a 1`, `$V stop 0`, `$V start 0`. `$V resp 0 EXISTS a` prints `0`.
- **Proof.** `dist/verify/<run>/evidence/durability.log` has the reads after each restart. The torn-tail and format messages are in `node0.log` beside it once the run is down.

## Gotchas

- Use `stop 0 KILL` for the crash. A plain `stop` is a clean shutdown and proves less.
- SIGKILL proves the write reached the operating system. It does not prove the fsync; only losing
  power does.
- Only edit `$S/data0` while the node is stopped.
- The log is compacted at startup and once it passes 64 MiB, so its size can shrink. That is not data
  loss.
- `down` followed by `up` reuses a run's evidence directory: the transcript is appended to, but
  `node0.log` is overwritten. Use a new `KVS_VERIFY_RUN` for the memory step to keep both.
