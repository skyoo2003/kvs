---
name: verify-cluster-writes
description: Model-check (TLA+) and test the clustered write path of kvs, so that an acknowledged write is never undone and a refused write never takes effect across elections and restarts. Use before and after changing internal/cluster, Speculate or ApplyReplicated in pkg/kvs, how NotLeaderError reaches clients, or the hashicorp/raft version, and when fixing a lost or doubled write in a cluster.
---

# Verify cluster writes

`Node.Write` in `internal/cluster/cluster.go` works out what a write would change on the leader's
own store (`Speculate`), gets Raft to agree on the resulting values, then every node applies them
(`fsm.Apply`). The entry carries values, not the operation, so a write computed from an old store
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

It takes under a minute. It needs `go`, `git`, `curl`, `shasum` and Java 11 or later; the first
run downloads TLC 1.7.4 and checks its checksum. Everything it writes is in
`dist/verify-cluster-writes/`, which git ignores.

- **Exit 0**: the covered code is unchanged, both properties hold, and every mutant is still caught.
- **Exit 1**: covered code changed since the sync commit, or a result differs from the record.
- **Exit 2**: something could not run. Nothing was verified.

`check.sh` prints the path of the log for each result that differs. For the model runs, read
`dist/verify-cluster-writes/<run>/ClusterWrite.tla` with its `run.cfg` through the pstack
`/statechart` skill, whether the run passed or failed: it gives each violation as its shortest path
in plain words, and draws a chart when the check passes and the model is small enough.

## Known gap

`Node.catchUp` waits for `raft.Barrier` once per term, so a new leader's store holds every earlier
entry before `Speculate` reads it. One order still breaks `AckedWriteKept`, and it needs three
elections, which is outside the bounds of the normal run:

1. Node A catches up and `Speculate` returns, then the write stalls before `raft.Apply`.
2. Another node wins an election and acknowledges a write.
3. A wins the leadership back, and only then does the stalled write reach `raft.Apply`.

The write has to stall for two elections, so the code accepts this with a `shortcut:` comment on
`catchUp`. See "Changing the guard" for the design that closes it.

## What is covered

Sync commit: `1753d3d08a1b723c11f9b0bffd09015db4821c64`

`check.sh` reads that line and this table, and compares each declaration with the working tree.
Keep their format.

| File | Declaration | In the model |
|---|---|---|
| `internal/cluster/cluster.go` | `Write` | `CheckLeader`, `RaftApply`; `applyMu` is `ApplyMu`; `ErrLeadershipLost` becoming `ErrOutcomeUnknown` is `LostIsRefused=FALSE` |
| `internal/cluster/cluster.go` | `catchUp` | `CatchUp`, `CatchUpFails`; `caughtUpTerm` has the same name |
| `internal/cluster/cluster.go` | `Apply` | `FSMApply` |
| `internal/cluster/cluster.go` | `Start` | `Restart`: an empty store, rebuilt from the log |
| `pkg/kvs/kvs.go` | `WriteRevision` | every clustered write goes through `Node.Write` |
| `pkg/kvs/kvs.go` | `Speculate` | `Speculate`: one step, as it holds the store lock throughout |
| `pkg/kvs/kvs.go` | `writeAt` | `Store`: the entry's index becomes the revision |
| `pkg/kvs/replication.go` | `ApplyReplicated` | `FSMApply`: one step under the store lock |
| `pkg/kvs/replication.go` | `applyFrame` | `Store`: values overwrite, they do not merge |
| `internal/server/resp_cluster.go` | `movedTo` | why "refused" invites a retry |
| `go.mod` | `github.com/hashicorp/raft` | `Elect`, `LoseLease`, `Replicate`, `Commit` |

A change also matters if it adds a new path that writes a clustered store or calls `raft.Apply`,
even though no declaration above changed. Search for `raft.Apply`, `Speculate(` and
`SetReplicator(`.

**Bounds.** Three nodes, two writes to one key, two elections and one restart (`no-applyMu`: one
election, no restart). `as-written` checks every order within them. A mutant run stops at its first
violation.

**Assumed, not checked.** Raft itself is correct (`LogsAgree` only checks the model's version of
it). `Speculate` leaves the store as it found it (`pkg/kvs/speculate_test.go`). A committed entry
stays on disk.

**Left out.** Reads, which may be stale by design; snapshots and `ReplaceWith`; membership changes;
expiry; `WATCH`; the 10s `applyTimeout`, encode and decode errors, and disk errors; the single-node
append log. Writes turned away at the first leader check are not modelled, as they touch nothing.
A pass says nothing about these.

## When covered code changed

1. Read the diff that `check.sh` prints. If nothing the table describes changed, such as a comment
   or a rename, go to step 5.
2. Change `ClusterWrite.tla` to match the code, before looking at results. One indivisible step in
   the code is one action. If the code now takes a lock for less time, split the action.
   `ClusterWrite.cfg` must describe the code as it is: `ApplyMu` is whether `Write` holds `applyMu`
   to the end; `Guard` is what stops a stale speculation; `LostIsRefused` is whether
   `ErrLeadershipLost` becomes `NotLeaderError`.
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
.claude/skills/verify-cluster-writes/check.sh try 'Guard="fence"'
```

- `Guard="barrier"` is the code as it is. With `MaxTerm=3 MaxRestarts=0` it shows the known gap.
- `Guard="fence"`: the entry carries the revision `Speculate` read, and `fsm.Apply` skips it on
  every node if the store has moved on. It holds with three elections too, a run of several minutes.
  It changes the Raft entry format, so a mixed-version cluster needs a plan. With a fence, removing
  `applyMu` no longer breaks `AckedWriteKept`, so that mutant has to be replaced.
- `Guard="none"` is the code before `catchUp` existed, kept as the `no-barrier` mutant.

After changing the code, update `ClusterWrite.cfg` and the expected outcomes in `check.sh`, and keep
the old setting as a `MUTANT` that must stay `broken`.
