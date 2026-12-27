---
title: "Durability and Clustering"
weight: 6
group: "Operations"
description: "What --data-dir and --raft-addr promise, what they do not, and how to recover."
---

kvs keeps everything in memory unless you ask it not to. `--data-dir` makes the keyspace
survive a restart; `--raft-addr` on top of that makes it survive losing a machine. Both are
off by default, so a single in-memory node is still what `kvs serve` gives you.

This page is about what those two flags promise and, more usefully, what they do not.

## Durability

Point `--data-dir` at a directory and every change is appended to a log there and replayed at
startup, across all three protocols.

```sh
$ kvs serve --data-dir /var/lib/kvs
$ redis-cli -p 6379 set greeting hello
OK
# restart kvs
$ redis-cli -p 6379 get greeting
"hello"
```

**A write that has returned is on disk.** The log is flushed and `fsync`ed before the command
answers, so an acknowledged write survives a crash and not only a clean shutdown. The cost is
that one client writes no faster than the disk can sync. Writes that arrive while the disk is busy
share the next flush, so many clients together are not held to that rate.

**A value that has been read is on disk too.** A read that finds a value still on its way to the disk
waits for it to arrive, so nobody acts on something a crash could take back. A read of anything older
does not wait.

**A log that fails stops writes.** After a write or a flush fails, as on a full disk, kvs cannot tell
what reached the disk, so it refuses every write until it is restarted. It logs the error and keeps
answering reads of what is known to be on disk.

**A crash loses the write that was in flight and nothing before it.** That write had not been
acknowledged. It is dropped whole, so a transaction, a script or an `MSET` comes back complete or not at
all, and kvs logs how many bytes it dropped.

**A damaged log stops kvs from starting.** Every flush carries a checksum, so kvs can tell a write that a
crash cut short from damage to writes it had acknowledged. Damage to the very last flush is the exception,
because it looks like a crash. For any other damage kvs says where the log is damaged and does not start,
and it leaves the file as it is. Restore the directory from a backup. If you have none, the error also
says at which size to cut the file to go on with only what was written before the damage. Damage to what
the last rewrite left cannot be cut away.

**A damaged log from before v1.3.0 is kept.** Those logs have no checksums, so kvs reads one up to the
first record it cannot read, as it always did. It then keeps the original in the same directory as
`kvs.log.damaged-<time>` and logs that name. Delete the file once you have what you need from it.

**The log is compacted at startup and while running.** kvs rewrites it from the live keyspace every
time it starts, and again whenever the log reaches 64 MiB and twice the size the last rewrite left it
at. Reads and writes carry on meanwhile. The old log stays in charge until the new one is complete, so
a crash part-way through loses nothing, and the disk needs room for both: allow three times what the
keyspace takes in the log, or 64 MiB plus the keyspace if that is more.

How fast it grows between rewrites depends on the writes. A change to a list, hash, set or sorted set
costs what changed rather than the whole of it, except for `LREM` and for anything that sets or clears
an expiry. Before kvs compacted while running, four hours of continuous writes over a
thousand keys — 1,726,455 of them, so every key was overwritten some seventeen hundred times —
left an **87MB log for a keyspace that never exceeded a thousand entries**, at **51 bytes per
write**. That last figure is this workload's, not yours: a record carries the key and the
encoded value, so your own average record is what scales it. The shape is what carries over —
the log grows with writes, not with time and not with how much data you are keeping. Memory
settled over the same four hours, 1.11MB to 1.22MB.

**One process at a time uses a data directory.** kvs locks the `lock` file in `--data-dir` while it runs,
and a second kvs started on the same directory refuses to start. The lock ends with the process, even
one that was killed, so there is nothing to clean up.

**One node means one disk.** Durability is not availability: a lost disk is lost data, and a
stopped process is a stopped service. That is what clustering is for.

### Backing up a single node

Copy the data directory. kvs can keep running and taking writes:

```sh
cp -R /var/lib/kvs /backup/kvs-2026-12-25
```

The copy holds every write that was acknowledged before `cp` started, and may hold some that came
later. To restore it, stop kvs, put the copy in place of the data directory, and start kvs again.
Try a backup before you need it: start kvs on the copy with other ports, and read a few keys.

This is for one node without `--raft-addr`. The files of a cluster node change in place, so stop that
node before you copy its directory.

### Moving between one node and a cluster

A single node keeps its data in `kvs.log`, and a node in a cluster keeps it in `raft`. Neither reads the
other's, so kvs refuses to start with `--raft-addr` on a directory that holds only `kvs.log`, or without
it on one that holds only `raft`. It would otherwise come up empty, as if the data were gone. To move the
data, start the new node or cluster on an empty directory and copy the keys over with a client.

## Clustering

`--raft-addr` puts a node in a [Raft](https://raft.github.io/) cluster. Writes go to whoever is
leader and are acknowledged only once a majority of nodes have them. If the leader dies the rest
elect a new one and writes carry on with nobody doing anything.

```sh
# first node — starts the cluster
$ kvs serve --data-dir /var/lib/kvs1 --raft-addr 127.0.0.1:7901 --resp-addr 127.0.0.1:6381

# the others — join through any node already in
$ kvs serve --data-dir /var/lib/kvs2 --raft-addr 127.0.0.1:7902 --resp-addr 127.0.0.1:6382 \
            --join 127.0.0.1:6381
$ kvs serve --data-dir /var/lib/kvs3 --raft-addr 127.0.0.1:7903 --resp-addr 127.0.0.1:6383 \
            --join 127.0.0.1:6381
```

`--join` takes the **Redis address** of a node already in the cluster, not its Raft address:
joining reuses the RESP listener through a `KVS.JOIN` command, so there is no second port and no
second way to authenticate. A joining node keeps asking until it is let in, because the node it
asks may not have elected anyone yet.

If the cluster has a `resp_password`, set the same one on every node, for example in `KVS_RESP_PASSWORD`. A
joining node sends its own password to the node it asks, and is refused if the two differ.

### Replacing a node

A dead node still counts towards the majority, because the cluster expects it back. Add a
replacement without removing it and three nodes become four members, where a second failure stops
writes with two nodes still running. So remove the node that is not coming back, then start the
new one:

```sh
$ redis-cli -p 6381 KVS.LEAVE 127.0.0.1:6383     # on the leader, with the dead node's --node-id
OK
$ kvs serve --data-dir /var/lib/kvs4 --raft-addr 127.0.0.1:7904 --resp-addr 127.0.0.1:6384 \
            --join 127.0.0.1:6381
```

Stop the node before removing it, and do not start it again: one started with `--join` puts itself
back. The leader refuses to remove itself, so stop it first and ask the leader that takes over.
Removing a member needs a majority like any write, so do it before a second node fails. A member
that moves to another `--raft-addr` has to be removed first too.

### When the first node loses its disk

The first node has no `--join` in its command. If its data directory is empty, that command starts a new
cluster, and kvs logs that it does. While the other nodes are up and it has taken no write, they take it
back. If it comes up before them, it is a cluster of its own, and it acknowledges writes the others will
never have.

Every cluster has an id, so the two do not mix. The nodes of one refuse messages and `KVS.JOIN` from the
other, and both sides log it. To repair it, stop the emptied node and delete its data directory. Then
remove it from the real cluster, on that cluster's leader, and start it with `--join`:

```sh
$ redis-cli -p 6382 KVS.LEAVE 127.0.0.1:6381
$ kvs serve --data-dir /var/lib/kvs1 --raft-addr 127.0.0.1:7901 --resp-addr 127.0.0.1:6381 \
            --join 127.0.0.1:6382
```

Do the same for any node that lost its disk, and for the first one before you start it again. `KVS.LEAVE`
matters because a node that comes back empty has forgotten which writes it had agreed to. If it still
counts as a member and another node fails before it has caught up, an acknowledged write can be lost.

A cluster from before there were ids gets one with the first write or `KVS.JOIN` after an upgraded node
becomes the leader, and each node learns it from the leader once that node is upgraded too. Until then it
is not protected.

### When the majority is lost for good

Two of three nodes are gone and will not come back. The one that is left cannot be elected: writes answer
`CLUSTERDOWN`, and after a restart reads answer `LOADING`. `KVS.LEAVE` needs a majority too. `kvs recover`
makes a new cluster out of the data directory of one stopped node.

Use it only if the majority cannot be brought back. If enough of the old nodes can still start with their
directories, start them instead, and nothing is lost.

- **What this node does not hold is lost,** also if it was acknowledged. A majority had it, and this node may
  not have been part of it.
- **A write whose outcome was unknown may become final.** The directory may hold writes the cluster never
  agreed on, and nobody is left to say which.
- **Recover exactly one node.** Two recovered nodes are two clusters with different data.
- **Never use the directories of the other nodes again.** The recovered cluster has a new id and refuses
  them, but a node that never learned the id of its cluster is not protected from joining with old data.

1. Stop every node that is left, and copy their data directories.
2. Find the most advanced one. Without `--yes`, `kvs recover` changes nothing and prints the last entry of a
   directory. The highest term wins, and among equal terms the highest index:

   ```sh
   $ kvs recover --data-dir /var/lib/kvs3 --raft-addr 127.0.0.1:7903 --node-id 127.0.0.1:6383
   ...
   Last entry:       term 4, index 20013
   ```

   `--node-id` is the one the node had, which is its `--resp-addr` if you never set it. If the directory does
   not know it, the command refuses and lists those it does.
3. Run the same command with `--yes` on that node alone. If it is interrupted or fails, do not start the node.
   Run it again.
4. Start that node as before but without `--join`. It takes writes at once.
5. Give each other node an empty data directory and start it with `--join` and the address of the recovered
   node. Two of them make it three nodes again. If an old node still runs, it and the new cluster refuse each
   other and both log it. Stop the old one and empty its directory, not the recovered node's.

**A copy of a stopped follower is a backup of the cluster.** Stop one follower, copy its data directory, and
start it again. The others carry on meanwhile. To restore, run `kvs recover` on the copy with that follower's
`--node-id`, and add nodes as above. The copy holds what that follower had when it stopped, which can be
slightly less than what the cluster had acknowledged. A restored cluster has an id of its own, so it does not
mix with the original if that is still running.

### What it promises

**An acknowledged write survives losing a minority.** A majority has it on disk before the
command answers, so any surviving majority still has it. This is strong consistency, not
eventual: the price is that every write waits for one consensus round. Writes that arrive while a round
is under way share the next one, up to 64 of them.

**Failover needs no person.** Stop the leader and the survivors elect a replacement on their
own.

**Nothing acknowledged was lost over four hours of being knocked down.** In August 2026, just before v1.0.0,
a three-node cluster
took 329,631 writes with one node stopped every thirty seconds and left down for ten — 479
restarts — and **111,516 of those writes were taken while a node was gone**. Each node that came
back was held against the latest acknowledged value of every key before the load was allowed to
write again, and all three were checked once more at the end. Nothing was missing and nothing
crashed. The check is per key rather than per write: an interval that gets through more writes
than there are keys overwrites some of its own, and only the later value is left to compare, so
the run reports how many acknowledged writes were superseded before a check could see them.
Writes were
refused slightly more often than they were taken, which is what asking a follower looks like —
the refusal names the leader — rather than anything being lost: only a write that returns is a
write kvs claims to have. `make soak SOAK=4h` is that run. The way writes are
batched has changed since, so a run today gets through a different number of them.

### What it does not

**Three nodes, not two.** A majority of two is two, so a two-node cluster stops accepting
writes the moment either node goes down — strictly worse than one node. Run an odd number,
three or more.

**Writes stop during an election.** On a three-node cluster on one machine, writes came back
between **1.3 and 3.0 seconds** after the leader was stopped across eight runs in August 2026. There is no way
around the gap; the cluster is deciding who may accept writes, and accepting them meanwhile is
how two nodes end up disagreeing. Expect longer over a real network.

**Reads may be behind.** Any node answers reads, from its own copy, without asking the leader.
A follower that is catching up — or one cut off from the majority entirely — will happily serve
a value the leader has already replaced.

Reading from the leader is nearly always current, but not always. A leader that was cut off or paused
does not know at once that another node took over, and until it does it answers with old values too. For
a value that is certainly current, read it in a transaction that also writes, on the leader:

```
MULTI
SET read-marker 1
GET greeting
EXEC
```

`EXEC` only answers once a majority has agreed to the write, which it does not for a node that is no
longer the leader. This costs a write, so keep it for the reads that need it.

**A node that has just started refuses reads until it has caught up.** Its log may hold writes the cluster
never agreed on, and only a leader can say which. Until it has applied everything up to a point the
leader named, it answers `LOADING` over RESP, `503` over HTTP and `UNAVAILABLE` over gRPC, so a key it has
not loaded yet is never reported as missing. That usually takes moments, but a node that comes back while
there is no majority refuses reads until there is one. If there never will be, see
[When the majority is lost for good](#when-the-majority-is-lost-for-good). Once it has caught up it answers reads for as long
as it runs, also when it loses the majority later. `/readyz` answers `503` until then.

The first node of a cluster is the exception. If it lost its data directory and is started without
`--join`, it cannot tell that there ever was a cluster, so it answers as a new and empty one until the
others reach it.

**The port between the nodes is open to anyone who reaches it.** `--raft-addr` has no password and no
encryption, and neither `resp_password` nor `http_grpc_password` covers it. Whoever can connect to it can
take part in the cluster, which means changing or deleting everything in it. Let only the nodes themselves
reach that port, with a firewall or a private network.

**Only the leader takes writes,** and each protocol says so its own way:

| Protocol | Reply | Carries the leader's address |
|---|---|---|
| RESP | `MOVED 0 <leader>`, or `CLUSTERDOWN` during an election | Yes — the wording Redis Cluster uses, so clients already follow it |
| HTTP | `409 Conflict` | In the `error` message text only |
| gRPC | `FAILED_PRECONDITION` | In the status message text only |

The address a client is sent to is the node's `--node-id`, which defaults to its `--resp-addr`.
Set it explicitly if clients reach the node by some other name.

**A write cut off midway has no known outcome.** A leader that loses the majority after proposing a
write cannot tell whether it will land. It does not send the client elsewhere, because a client
that follows `MOVED` would send the write again and an `INCR` could count twice. RESP answers
`leadership lost mid-write: it may or may not have been applied`, HTTP answers `500`, and gRPC
answers `INTERNAL`. Read the key back before retrying anything that is not safe to repeat.

**One write takes about 8 MiB.** The nodes have to pass a write on within seconds, and one far larger never
gets through and holds up every write behind it. So the leader refuses a write that comes to more than
16 MiB in the encoded form the nodes exchange, and carries on with the others. Plain text of 8 MiB fits.
Other data takes more room: random bytes fit up to about 3 MiB, and text full of quotes or of `<`, `>` and
`&` fits less than plain text does.

A transaction, a script or an `MSET` counts as one write with everything it changes. A change to a list,
hash, set or sorted set counts as the whole of it, because that is what the leader sends. One that is
already over the limit, from an older version, can still be read and deleted. A change that leaves it over
the limit is refused, and so are `EXPIRE` and `RENAME`. A refused write stores nothing, and sending it again
gives the same answer:

| Protocol | Reply |
|---|---|
| RESP | `ERR write too large: ...` |
| HTTP | `413 Request Entity Too Large` |
| gRPC | `INVALID_ARGUMENT` |

Large writes that arrive together are passed on a few at a time, and other writes wait for them meanwhile.
On one laptop running all three nodes, small writes waited up to 4 seconds behind one of 8 MiB, and 32
seconds behind 64. A single node does not have this limit.

The limit does not free a cluster that is already stuck on a far larger write from an older version. Restart
its leader, and another node takes over.

**Do not leave a cluster on mixed versions.** Since v1.1.0 each write records the term its leader worked
it out in, and a node skips one that was logged in a later term, because another leader may have
taken writes in between. A v1.0.0 node ignores that record and applies the write, so
in a cluster left mixed the nodes could disagree about such a write.

**A node that cannot apply a write stops.** If the cluster agreed on a write that one node cannot carry
out, because a newer version wrote it, for example, that node exits and says so instead of going on with
different data. It stops at the same write every time until it is upgraded.

**Publish/subscribe does not cross nodes.** `PUBLISH` reaches the subscribers connected to that
one node. Channels are not keyspace, so they are not replicated, and a `PUBLISH` on the leader
returns `0` while a subscriber sits on a follower. Point publishers and subscribers at the same
node, or use the keyspace.

**`INFO` names the leader; `redis_mode` does not.** A follower reports `role:slave` with
`master_host` and `master_port`, and the leader reports `role:master` with the others counted in
`connected_slaves`, so a client can find where writes go by asking rather than by being refused. Every node
also lists the members and [how far it has come](../redis-api/).
`redis_mode` stays `standalone` and `cluster_enabled` stays `0` on every node: those name the
protocol, and kvs is not Redis Cluster — there are no hash slots to ask about.

**`/healthz` knows nothing about the cluster.** It answers `200` whenever the process is
listening, and the gRPC health service always reports `SERVING`. A node that has lost contact
with the majority and cannot accept a single write still looks healthy to both. They are
liveness checks; treat them as "this process is up", not "this node is useful". `/readyz` is the check
for that. It answers `503` on a node that can neither take a write nor name the leader, and on one that
has not caught up since it started.

**No sharding.** Every node holds the whole keyspace, so the cluster is as large as one node can
hold. All writes go through the one leader: this is built for staying up, not for throughput.

**A node that restarts faster than it can snapshot never truncates its log.** Raft discards log
entries only once a snapshot covers them. It considers taking one every two to four minutes, and
takes it only if 8,192 entries have arrived since the last — at the write rate of the August 2026 run above that is
another five or six minutes — then keeps the most recent 10,240 entries anyway. In the run above
each node was going down every ninety seconds and so never lived long enough to take one:
after four hours every node held **126MB of Raft log for a thousand keys**, none of it
discardable. The same four hours with each node restarted instantly instead of kept down took
558,813 writes rather than 329,631 and reached **202MB a node**: it grows with writes, not with
time. A node in a crash loop fills its disk while looking like it is merely restarting. A node that
stays up snapshots normally and none of this arises.

**Memory holds under that churn, including when the node comes back instantly.** Across those
four hours the heap of the one process holding all three nodes ended where it began, 4.3MB once
settled and 4.0MB after 479 restarts. A second four hours, also in August 2026, same three nodes and the same 479
restarts but each one brought back the instant it stopped rather than kept down for ten seconds,
ended at 7.0MB against 6.7MB once settled, moving between 5.0MB and 8.6MB along the way and
finishing inside that band. Goroutines went from 26 to 27.

An earlier run of this test reported that condition climbing from 10MB to 139MB, and a heap profile
then put more than half of what was reachable in Raft's own network transport, which holds a 256KB
read buffer and a 256KB write buffer per connection. That measurement predates separating the
harness's load from its fault injection, and it does not survive the fix: at the same restart rate
under the same instant restarts, what it implies across 479 restarts is around 130MB, and what
happens is 0.3MB. The buffers are still there. They do not accumulate.

`make soak SOAK=4h SOAK_DOWN=0` measures the crash-loop condition rather than the paced one.

## Configuration notes

**`--data-dir` is required in a cluster.** The Raft log has to live somewhere. It replaces the
single-node append log rather than adding to it — the same changes written twice would only be
two things to keep in step.

**The data directory carries a format version.** kvs writes a `format` file into `--data-dir`
the first time it uses one, and refuses to start on a directory whose version it does not
recognize — including one written before that file existed. The alternative is a replay reading
bytes laid out by another version, which surfaces much later and looks like corruption rather
than a version mismatch. A build reads the formats before its own that it lists as readable and
restamps them with its own, so upgrading happens in place; a newer format is refused, so
downgrading does not, and means moving the directory aside and loading the data again. To be able to
go back, stop kvs and copy the directory before you upgrade. In a cluster, stop every node before you
copy any, and put all the copies back together. Whatever is written after the upgrade is not in them. Format 2
added revisions, format 3 logs a change to a list, hash, set or sorted set instead of the whole of
it, and format 4 adds checksums. A build that writes format 4 reads all four. During a rolling upgrade an older node cannot install a
snapshot from an upgraded one, so replace the nodes one after another rather than leaving a
cluster mixed. Until they are all replaced, an older node also shows placeholder characters for keys and
values that are not valid UTF-8, and misses writes to a sorted set with an infinite score. It has them
right once it is upgraded. The version covers the Raft store too, so it moves when the consensus library
changes its own layout.

**`--node-id` is required when there is no RESP listener.** It defaults to `--resp-addr`, so
`--resp-addr none` leaves nothing to borrow and `serve` refuses to start rather than join a
cluster under a blank name. It is required too when `--resp-addr` names no host, as `:6379` and
`0.0.0.0:6379` do in a container: every node would borrow the same identity. A new node is refused
at startup; one that already has Raft data under such an identity starts with a warning, because
the identity cannot be changed afterwards. `KVS.JOIN` refuses an identity that is already in the
cluster at another address.

**`--raft-addr` has to be an address, not just a port.** The other nodes are given it to dial, so
a bare `:7901` is refused at startup — `local bind address is not advertisable` — where
`127.0.0.1:7901` or `10.0.0.1:7901` is accepted. Give it the address those nodes can reach this
one on, which inside a container is rarely the one it binds.

**Containers need the Raft port published.** The published image exposes 3456, 3457, and 6379;
a clustered node also has to be reachable on whatever `--raft-addr` you give it, and by an
address the other nodes can actually resolve.

## Further Reading

- [CLI Usage](../cli/) — every flag, config key, and environment variable
- [Redis API](../redis-api/) — supported RESP commands and behaviour notes
- [HTTP API](../http-api/) — REST endpoint details
- [Overview](../overview/) — library usage and installation
