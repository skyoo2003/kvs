# Clustering

Three nodes hold the same keyspace. One leader takes writes, the others answer reads and point
writers at the leader, and when the leader dies the rest elect a new one without losing an
acknowledged write.

## Sub-features

- `cluster-replicate` makes a write on the leader readable on every node.
- `cluster-redirect` refuses a write on a follower and names the leader, over each protocol.
- `cluster-failover` elects a new leader and keeps acknowledged writes.
- `cluster-rejoin` catches a returning node up.
- `cluster-minority` refuses writes, but not reads, without a majority.

## How to get to it (user POV)

- Start the first node with `kvs serve --data-dir <dir> --raft-addr <host:port>`.
- Start the others with the same flags plus `--join <RESP address of a member>`.
- Read `INFO replication` on any node to see its role and the leader.

## Driving it with verify.sh

Preconditions:

- `$V up cluster`, and `export KVS_VERIFY_FEATURE=clustering`.
- `$V leader` prints `0`, which it does on a fresh run.

- **Replicate.** `$V resp 0 SET greeting hello` prints `OK`. `$V resp 1 GET greeting` and `$V resp 2 GET greeting` print `hello`; poll briefly, as followers can lag.
- **Redirect over RESP.** `$V resp 1 SET greeting bye` prints `MOVED 0 127.0.0.1:<node 0's RESP port>` and exits 1.
- **Redirect over HTTP.** `$V http 1 PUT /v1/keys/greeting '{"value":"bye"}'` answers `409` and `{"error":"not the leader, 127.0.0.1:<port> is"}`.
- **Redirect over gRPC.** `$V grpc 1 put greeting bye` exits 1 with `code = FailedPrecondition desc = not the leader, 127.0.0.1:<port> is`.
- **Refused means unwritten.** `$V resp 0 GET greeting` still prints `hello`.
- **Failover.** `$V stop 0 KILL; L=$($V leader); echo $L` prints `1` or `2`. `$V resp $L GET greeting` prints `hello`, and `$V resp $L SET after failover` prints `OK`.
- **Rejoin.** `$V start 0`, then `until $V resp 0 GET after | grep -q failover; do sleep 0.2; done` ends within seconds. `$V resp 0 INFO replication` shows `role:slave` and `master_port` as the new leader's RESP port. `$V doctor` exits 0.
- **Lose the majority.** `for i in 0 1 2; do [ $i = $L ] || $V stop $i; done`, then give the leader about 4 seconds to step down. `$V resp $L SET lonely 1` prints `CLUSTERDOWN No leader has been elected yet` and exits 1. `$V resp $L GET greeting` still prints `hello`, and `$V http $L GET /healthz` still answers `200`.
- **Proof.** `dist/verify/<run>/evidence/clustering.log` has the reads, writes and refusals. Append `$V leader` and `$V doctor` output to it for the failover.

## Gotchas

- Node numbers are not roles. After a failover, use `$V leader`.
- `connected_slaves` counts members, including stopped ones, so it stays `2` after a node dies.
  `doctor` is what says which nodes are running.
- `INFO` ignores its section argument and prints everything.
- A healthy `/healthz` or gRPC health check says nothing about whether a node can take writes.
- Pub/sub does not cross nodes. Subscribe and publish on the same one.
- Losing the majority also takes time to notice, so a write sent straight after stopping the nodes
  can fail differently from `CLUSTERDOWN`.
