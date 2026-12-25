---
name: verify-cluster-writes
description: Model-check (TLA+) and test the clustered write path of kvs, so that an acknowledged write is never undone and a refused write never takes effect across elections and restarts. Use before and after changing internal/cluster, Speculate or ApplyReplicated in pkg/kvs, how NotLeaderError reaches clients, or the hashicorp/raft version, and when fixing a lost or doubled write in a cluster.
---

# Verify cluster writes

`Node.Write` in `internal/cluster/cluster.go` works out what a write would change on the leader's
own store (`SpeculateBatch`), gets Raft to agree on the resulting values, then every node applies them
(`fsm.Apply`). Writes that wait for each other go as a batch: each is worked out on top of the ones
before it, and gets an entry of its own. The entry carries values, not the operation, so a write computed from an old store
overwrites newer data. This skill checks every order of those steps in a small model, and runs
the regression tests that put the real code in the important orders.

| Property | In plain words | Harm if broken |
|---|---|---|
| `AckedWriteKept` | A write kvs acknowledged is never undone by another write. | Counters go back and data vanishes, with no error anywhere. |
| `RefusedWriteHasNoEffect` | A write refused as "not the leader" never takes effect later. | Clients retry a `MOVED`, `CLUSTERDOWN` or `409`, so an `INCR` or `LPUSH` happens twice. |

## Run

From anywhere in the repo:

```sh
.claude/skills/verify-cluster-writes/check.sh
```

It takes a few minutes. It needs `go`, `git`, `curl`, `shasum` and Java 11 or later; the first
run downloads TLC 1.7.4 and checks its checksum. Everything it writes is in
`dist/verify-cluster-writes/`, which git ignores.

- **Exit 0**: the covered code is unchanged, both properties hold, and every mutant is still caught.
- **Exit 1**: covered code changed since the sync commit, or a result differs from the record.
- **Exit 2**: something could not run. Nothing was verified.

`check.sh` prints the path of the log for each result that differs. For the model runs, read
`dist/verify-cluster-writes/<run>/ClusterWrite.tla` with its `run.cfg` through the pstack
`/statechart` skill, whether the run passed or failed: it gives each violation as its shortest path
in plain words, and draws a chart when the check passes and the model is small enough.

## What stops a stale write

Two guards against another leader's writes, and each needs the other:

- `Node.catchUp` waits for `raft.Barrier` once per term, so a new leader's store holds every earlier
  entry before `Speculate` reads it.
  A leader whose cluster has no id yet also proposes one there. That entry changes no key, so the model
  leaves it out.
- The entry carries that term in `Extensions`, and `fsm.Apply` skips it on every node
  (`errStaleTerm`) if it was logged in another term. This covers a write that stalls after
  `Speculate` while the leadership leaves and comes back.

Within one term, `applyMu` keeps two batches from building on the same state.

Within one batch, a write must not land without the ones before it. The entries go into one log in
order, and `propose` gives `ApplyLog` no timeout, so Raft cannot turn one away and take the next in
the same term. It would do that during a leadership transfer that fails: kvs never asks for one, and
must not start to without another guard here. The `enqueue-timeout` mutant shows the harm.

## What is covered

Sync commit: `39aa65bca322ce0c1512959cefc7ef38d2967455`

`check.sh` reads that line and this table, and compares each declaration with the working tree.
Keep their format.

| File | Declaration | In the model |
|---|---|---|
| `internal/cluster/cluster.go` | `runUntilDone` | `applyMu` is `ApplyMu`, held until every write of the batch has its answer |
| `internal/cluster/cluster.go` | `runBatch` | `CheckLeader`: the batch is any writes not taken yet |
| `internal/cluster/cluster.go` | `readyToLead` | `CheckLeader`, then `CatchUp` |
| `internal/cluster/cluster.go` | `propose` | `Speculate`, then `RaftApply` for each write in order; no timeout is `EnqueueTimeout=FALSE` |
| `internal/cluster/cluster.go` | `outcome` | `ErrLeadershipLost` becoming `ErrOutcomeUnknown` is `LostIsRefused=FALSE` |
| `internal/cluster/cluster.go` | `catchUp` | `CatchUp`, `CatchUpFails`; `caughtUpTerm` has the same name |
| `internal/cluster/cluster.go` | `Apply` | a node that stops there instead is one that is down |
| `internal/cluster/cluster.go` | `apply` | `FSMApply`; the term check is in `Store` |
| `internal/cluster/cluster.go` | `Start` | `Restart`: an empty store, rebuilt from the log |
| `pkg/kvs/kvs.go` | `WriteRevision` | every clustered write goes through `Node.Write` |
| `pkg/kvs/kvs.go` | `SpeculateBatch` | `Speculate`: one step, as it holds the store lock throughout |
| `pkg/kvs/kvs.go` | `writeAt` | `Store`: the entry's index becomes the revision |
| `pkg/kvs/replication.go` | `ApplyReplicated` | `FSMApply`: one step under the store lock |
| `pkg/kvs/replication.go` | `applyFrame` | `Store`: values overwrite, they do not merge |
| `internal/server/resp_cluster.go` | `movedTo` | why "refused" invites a retry |
| `go.mod` | `github.com/hashicorp/raft` | `Elect`, `LoseLease`, `Replicate`, `Commit` |

A change also matters if it adds a new path that writes a clustered store or calls `raft.Apply`,
even though no declaration above changed. Search for `raft.Apply`, `SpeculateBatch(`,
`LeadershipTransfer` and `SetReplicator(`.

**Bounds.** Three nodes, two writes to one key, batched or not, two elections and one restart (`no-applyMu`: one
election, no restart; `no-term-check`: three elections, no restart). `as-written` checks every order within them. A mutant run stops at its first
violation.

**Assumed, not checked.** Raft itself is correct (`LogsAgree` only checks the model's version of
it). `SpeculateBatch` leaves the store as it found it (`pkg/kvs/speculate_test.go`). A committed entry
stays on disk.

**Left out.** Messages between two clusters
(`TestANodeThatLostItsDiskDoesNotSplitTheCluster`). `kvs recover`, which makes entries final that no majority
agreed on (`recover_test.go`). Reads, which may be stale by design; snapshots and `ReplaceWith`; membership changes;
expiry; `WATCH` (`TestABatchDoesNotHideAConflictFromAWatch`); a write that changes nothing, whose answer
depends on the batch it was in (`TestAnAnswerDoesNotOutliveTheBatchItBuiltOn`); a write refused for its
size (`TestAWriteOverTheLimitIsNotSeenByTheRestOfItsBatch`); a node closing
(`TestCloseLeavesNoWriteWaiting`); encode and decode errors, and disk errors; the single-node
append log. Writes turned away at the first leader check are not modelled, as they touch nothing.
A pass says nothing about these.

## When covered code changed

1. Read the diff that `check.sh` prints. If nothing the table describes changed, such as a comment
   or a rename, go to step 5.
2. Change `ClusterWrite.tla` to match the code, before looking at results. One indivisible step in
   the code is one action. If the code now takes a lock for less time, split the action.
   `ClusterWrite.cfg` must describe the code as it is: `ApplyMu` is whether `Write` holds `applyMu`
   to the end; `EnqueueTimeout` is whether `ApplyLog` can give up on an entry; `Guard` is what stops
   a stale speculation; `LostIsRefused` is whether `ErrLeadershipLost` becomes `NotLeaderError`.
3. Run `check.sh` and judge each `DIFFERS` line:
   - `LogsAgree` broken: the model's Raft is wrong. Fix the model.
   - A property broken in the model: follow the steps in the code. If one cannot happen there, fix
     the model. If all can, it is a bug: reproduce it in a test beside the ones in
     `internal/cluster/cluster_test.go`, and report it.
   - A `Test...` broken: a real bug. These run the real code and need no model to believe.
   - A `MUTANT` that holds: the check lost its teeth. Fix that first.
4. Never weaken a property to get a pass. Change one only if the promise in
   `website/content/docs/clustering.md` changed on purpose.
5. Once the model describes the code at a commit, set the sync commit to that commit, and only then.

## Changing the guard

Try a design in the model before writing it. `try` checks both properties over the full bounds:

```sh
.claude/skills/verify-cluster-writes/check.sh try 'Guard="barrier"' MaxTerm=3 MaxRestarts=0
```

- `Guard="term"` is the code as it is. After changing it, also run `try MaxTerm=3 MaxRestarts=0`,
  which takes about a minute: the term check only matters from three elections on.
- `Guard="barrier"` is the code without the term check, kept as the `no-term-check` mutant.
- `Writes="{w1, w2, w3}" MaxRestarts=0` lets another leader take a write between those of a batch. It
  takes several minutes, so `check.sh` leaves it out.
- `Guard="none"` is the code before `catchUp` existed, kept as the `no-barrier` mutant.

Entries without `Extensions`, from before the term check, are applied unconditionally. Keep that:
old logs hold them, and `TestEntryWithoutATermIsApplied` guards it.

After changing the code, update `ClusterWrite.cfg` and the expected outcomes in `check.sh`, and keep
the old setting as a `MUTANT` that must stay `broken`.
