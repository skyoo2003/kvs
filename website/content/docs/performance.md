---
title: "Performance"
weight: 7
group: "Operations"
description: "Measured throughput and latency in each mode, and how to reproduce the numbers."
---

These numbers are a baseline to compare later changes against, not a promise:
[performance is outside the compatibility promise](../compatibility/), and kvs is built for not
losing writes before it is built for being fast. What the page does promise is that every number
on it can be reproduced from a checkout.

## How it was measured

One machine, an Apple M4 (10 cores, 16 GB, internal SSD) on macOS 27.2.1, on AC power, with Go 1.26.12 and
memtier_benchmark 2.6.2. The code is v1.3.1, measured on 2026-12-27.

**The machine was not quiet.** Other work kept its load average as high as 14 during the runs below, so read
the numbers as what kvs did at least, and expect more from a quiet machine. The disk and the consensus
round set the pace of the durable and cluster writes, so those moved little. The in-memory numbers moved
the most.

The load is `make memtier`: every one of the 100,001 keys is written first, so reads hit rather
than miss, then 4 threads × 50 connections send one `SET` to every ten `GET`s, 32-byte values
at random keys, for 60 seconds. Latencies are in milliseconds and are what the client saw,
queueing included. The three modes took turns, three times over. No run had a connection error or a
missed read.

## Under load

| Mode | Run | Ops/sec | SETs/sec | SET p50 | SET p99 | GET p50 | GET p99 |
|---|---|---:|---:|---:|---:|---:|---:|
| memory | 1 | 105,920 | 9,631 | 1.44 | 11.39 | 1.38 | 11.14 |
| memory | 2 | 132,757 | 12,070 | 1.44 | 4.51 | 1.41 | 4.16 |
| memory | 3 | 126,460 | 11,498 | 1.42 | 6.02 | 1.38 | 5.73 |
| durable | 1 | 122,882 | 11,173 | 6.27 | 12.99 | 1.03 | 4.08 |
| durable | 2 | 126,935 | 11,541 | 6.82 | 11.58 | 0.97 | 3.06 |
| durable | 3 | 100,239 | 9,114 | 7.46 | 18.18 | 1.03 | 8.38 |
| cluster | 1 | 29,638 | 2,697 | 69 | 103 | 0.42 | 0.89 |
| cluster | 2 | 29,265 | 2,664 | 70 | 102 | 0.44 | 0.82 |
| cluster | 3 | 28,446 | 2,589 | 69 | 132 | 0.49 | 2.86 |

**memory** is `kvs serve` with no `--data-dir`. The processor is the limit, and kvs shared it with the load
generator and with the other work on the machine. On a quiet machine the version from before v1.1.0 (`f57bc5b`)
reached 205,000 to 210,000 operations a second in this mode. Run in turns under the same load, v1.3.1 was
not slower than that version.

**durable** adds `--data-dir`, and every write is flushed to disk before it is acknowledged. A flush takes
about 3.7ms here, and writes that arrive during one share the next. So two hundred connections got about
**9,000 to 11,500 writes a second**, and a write took about two flushes at the median. Reads do not wait
for a flush.

**cluster** is three nodes on this one machine with the load on the leader. A round of consensus takes about
21ms (below) and carries up to 64 writes. Two hundred connections fill about three rounds, which is the 69ms
at the median, and it comes to about **2,600 writes a second**. The total is lower than in the other modes
because each connection waits for its own write before it sends its next read. Reads are answered
locally without asking the leader, which is why they are fast and why they
[may be behind](../clustering/).

An earlier set of three runs per mode, with a load average of 7 to 23, came out between 59,000 and 120,000
operations a second in memory, 55,000 and 154,000 durable, and 19,000 and 29,000 in a cluster.

## Per operation

`make bench BENCH_COUNT=6`, the median of the six runs with the range of the times:

| Benchmark | What it is | ns/op | Range | B/op | allocs/op |
|---|---|---:|---:|---:|---:|
| `BenchmarkPut` | in-memory write | 326 | 289–368 | 176 | 2 |
| `BenchmarkPutParallel` | the same, from every core | 556 | 347–652 | 176 | 2 |
| `BenchmarkGet` | in-memory read | 151 | 136–171 | 48 | 1 |
| `BenchmarkGetParallel` | the same, from every core | 146 | 117–166 | 48 | 1 |
| `BenchmarkPutDurable` | write with the append log, one writer | 3,740,000 | 3,710,000–3,770,000 | 1,126 | 12 |
| `BenchmarkPutDurableParallel` | the same, many writers | 148,000 | 146,000–150,000 | 1,054 | 10 |
| `BenchmarkRESPSet` | `SET` through go-redis over loopback | 46,900 | 24,500–52,600 | 761 | 22 |
| `BenchmarkRESPGet` | `GET` through go-redis over loopback | 44,400 | 39,700–76,800 | 432 | 16 |
| `BenchmarkRESPSetParallel` | `SET` from every core, one client pool | 12,300 | 10,200–14,400 | 765 | 22 |
| `BenchmarkClusterPut` | write through a three-node cluster, one writer | 21,400,000 | 20,600,000–22,700,000 | 148,000 | 645 |
| `BenchmarkClusterPutParallel` | the same, 50 writers | 2,430,000 | 2,050,000–2,880,000 | 34,900 | 345 |

The in-memory and RESP times suffered most from the other work. `f57bc5b` on a quiet machine took 103ns for
`BenchmarkPut` and 62ns for `BenchmarkGet`. Compare two builds in alternating runs on your own machine rather than
against this table.

## What v1.2.0 changed

Since v1.2.0, writes that arrive together share a flush, and in a cluster a round of consensus. One client on its
own is no faster, because it still pays for a whole flush or round itself. These compare the build before
those changes with the one after, on the same machine, in alternating runs, with other work going on.
Read them as ratios rather than against the tables above.

| What | Runs | Before | After |
|---|---:|---:|---:|
| durable `SET`, 50 connections | 3 | 256–271 a second | 5,424–6,605 a second |
| durable `GET` p50 during those writes | 3 | 3.9ms | 0.07–0.10ms |
| `BenchmarkPutDurable`, one writer | 6 | 3.7ms | 3.7ms |
| `BenchmarkClusterPutParallel`, 50 writers | 3 | 19–23ms a write | 2.1–2.3ms a write |
| `BenchmarkClusterPut`, one writer | 3 | 22ms | 21–22ms |
| one `RPUSH` to a durable list of 100,000, bytes logged | 3 | 1,589,699 | 74 |
| the pause for a Raft snapshot of 1,000,000 keys | 3 | 1.6–2.1s | 0.07–0.11s |
| `BenchmarkRESPSet`, memory | 6 | 5,611 B, 34 allocs | 795 B, 22 allocs |
| `BenchmarkRESPGet`, memory | 6 | 3,632 B, 24 allocs | 432 B, 16 allocs |

The first two rows come from `redis-benchmark -c 50 -t set` against `kvs serve --data-dir`, with ten more
connections reading for the second. The `RPUSH` row is the growth of `kvs.log` over 100 pushes. The snapshot row is
`BenchmarkFreeze`. `make bench` runs the rest.

In a cluster a change to a collection still sends the whole of it, so a large one is as slow to change as
it was.

## Reproducing it

```sh
brew install memtier_benchmark redis    # memtier, and redis-cli for the readiness check
make memtier BENCH_MODE=memory          # or durable, or cluster; BENCH_TIME=60 by default
make bench BENCH_COUNT=10               # then compare two builds with benchstat
```

`make memtier` builds `dist/kvs`, starts it on port 16379 (`KVS_BENCH_PORT` moves it), waits
until it answers — in cluster mode, until the other two nodes have joined — writes every key
once, and leaves the full result in `dist/memtier-<mode>.json`. It stops every node it started
when it exits.
