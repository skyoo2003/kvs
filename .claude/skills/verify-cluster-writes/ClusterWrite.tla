---------------------------- MODULE ClusterWrite ----------------------------
(* The clustered write path of kvs: Node.Write and fsm.Apply in                *)
(* internal/cluster/cluster.go, over Speculate and ApplyReplicated in pkg/kvs. *)
(*                                                                             *)
(* Every client write is one INCR-like read-modify-write of the same key. The  *)
(* key's value is modelled as the set of writes it counts, so a lost or        *)
(* unwanted increment has a name. Raft itself (hashicorp/raft) is assumed      *)
(* correct and kept abstract; LogsAgree checks that the abstraction is sane.   *)
(*                                                                             *)
(* Writes that wait for each other go to Raft as a batch: one speculation over *)
(* all of them, each on top of the ones before it, then one entry for each.    *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
  Nodes, Writes,
  MaxTerm,       \* elections stop at this term
  MaxRestarts,   \* process restarts, over all nodes
  ApplyMu,       \* TRUE: Write holds n.applyMu from the leader check to its return
  Guard,         \* what stops a stale speculation: "none", "barrier" or "term" (barrier and term check)
  LostIsRefused, \* TRUE: ErrLeadershipLost reaches the client as NotLeaderError
  EnqueueTimeout \* TRUE: ApplyLog may give up on one entry and take the next one of the batch

ASSUME Guard \in {"none", "barrier", "term"}

VARIABLES
  \* Raft, per node
  role, term, log, commit, match,
  applied,       \* how much of the log fsm.Apply has put in the store
  agreed,        \* the longest log prefix any leader ever committed (bookkeeping)
  restarts,
  caughtUpTerm,  \* Node.caughtUpTerm
  \* Node.Write, per client write
  pc,            \* "new", "checked", "caughtUp", "speculated", "applying", "done"
  at,            \* the node that took it
  batch,         \* the writes it was batched with, itself included, in order
  frame,         \* what Speculate returned
  result         \* "none", "acked", "refused", "unknown"

raftVars  == <<role, term, log, commit, match, agreed>>
writeVars == <<pc, at, batch, frame, result>>
nodeVars  == <<restarts, caughtUpTerm>>
vars == <<raftVars, applied, nodeVars, writeVars>>

NoFrame  == [val |-> {}, in |-> 0]
Noop(t)  == [term |-> t, write |-> "noop", val |-> {}, in |-> 0]
Quorum   == {Q \in SUBSET Nodes : 2 * Cardinality(Q) > Cardinality(Nodes)}
Max(S)   == CHOOSE x \in S : \A y \in S : y <= x
Min(a,b) == IF a < b THEN a ELSE b

(* The store after applying the first k entries: ApplyReplicated overwrites    *)
(* the key with the frame's value and takes the entry's index as its revision. *)
(* An entry worked out in another term than its own is skipped (errStaleTerm).  *)
RECURSIVE Store(_, _)
Store(l, k) ==
  IF k = 0 THEN [val |-> {}, rev |-> 0]
  ELSE LET before == Store(l, k - 1) IN
       IF \/ l[k].write = "noop"
          \/ Guard = "term" /\ l[k].in # l[k].term
       THEN before
       ELSE [val |-> l[k].val, rev |-> k]

Has(l, w)   == \E i \in 1..Len(l) : l[i].write = w
Index(l, w) == CHOOSE i \in 1..Len(l) : l[i].write = w
InWrite(n)  == {w \in Writes : at[w] = n /\ pc[w] \in {"checked", "caughtUp", "speculated", "applying"}}

Init ==
  /\ role = [n \in Nodes |-> "follower"]
  /\ term = [n \in Nodes |-> 0]
  /\ log = [n \in Nodes |-> <<>>]
  /\ commit = [n \in Nodes |-> 0]
  /\ match = [n \in Nodes |-> [m \in Nodes |-> 0]]
  /\ applied = [n \in Nodes |-> 0]
  /\ agreed = <<>>
  /\ restarts = 0
  /\ caughtUpTerm = [n \in Nodes |-> 0]
  /\ pc = [w \in Writes |-> "new"]
  /\ at = [w \in Writes |-> "nowhere"]
  /\ batch = [w \in Writes |-> <<>>]
  /\ frame = [w \in Writes |-> NoFrame]
  /\ result = [w \in Writes |-> "none"]

(***************************** Node.Write, in order ***************************)

Finish(w, r) ==
  /\ pc' = [pc EXCEPT ![w] = "done"]
  /\ result' = [result EXCEPT ![w] = r]
  /\ frame' = [frame EXCEPT ![w] = NoFrame]

Members(b) == {b[i] : i \in 1..Len(b)}
Batches    == UNION {{b \in [1..k -> Writes] : \A i, j \in 1..k : b[i] = b[j] => i = j}
                     : k \in 1..Cardinality(Writes)}
Position(w) == CHOOSE i \in 1..Len(batch[w]) : batch[w][i] = w

\* n.applyMu.Lock(), then `if n.raft.State() != raft.Leader`. Whoever has the lock takes the
\* writes waiting for it, in order. A write turned away here has touched nothing, so only
\* the writes that get past the check are modelled.
CheckLeader(b, n) ==
  /\ role[n] = "leader" /\ \A w \in Members(b) : pc[w] = "new"
  /\ ApplyMu => InWrite(n) = {}
  /\ at' = [w \in Writes |-> IF w \in Members(b) THEN n ELSE at[w]]
  /\ batch' = [w \in Writes |-> IF w \in Members(b) THEN b ELSE batch[w]]
  /\ pc' = [w \in Writes |-> IF w \in Members(b) THEN "checked" ELSE pc[w]]
  /\ UNCHANGED <<raftVars, applied, nodeVars, frame, result>>

\* n.catchUp(): returns at once in a term it has already caught up in, and otherwise
\* waits for n.raft.Barrier, which is answered once everything before it is applied.
CatchUp(w) ==
  LET n == at[w] IN
  /\ Guard # "none" /\ pc[w] = "checked"
  /\ \/ caughtUpTerm[n] = term[n]
     \/ role[n] = "leader" /\ applied[n] = Len(log[n])
  /\ pc' = [v \in Writes |-> IF v \in Members(batch[w]) THEN "caughtUp" ELSE pc[v]]
  /\ caughtUpTerm' = [caughtUpTerm EXCEPT ![n] = term[n]]
  /\ UNCHANGED <<raftVars, applied, restarts, at, batch, frame, result>>

\* The Barrier fails on a node that stopped leading, and nothing was proposed.
CatchUpFails(w) ==
  /\ Guard # "none" /\ pc[w] = "checked"
  /\ role[at[w]] # "leader" /\ caughtUpTerm[at[w]] # term[at[w]]
  /\ pc' = [v \in Writes |-> IF v \in Members(batch[w]) THEN "done" ELSE pc[v]]
  /\ result' = [v \in Writes |-> IF v \in Members(batch[w]) THEN "refused" ELSE result[v]]
  /\ UNCHANGED <<raftVars, applied, nodeVars, at, batch, frame>>

\* n.store.SpeculateBatch(fns): one step, because it holds the store's lock throughout.
\* It reads whatever this node has applied so far, and each write also sees the ones
\* before it in the batch.
Speculate(w) ==
  LET n == at[w]
      store == Store(log[n], applied[n]) IN
  /\ pc[w] = IF Guard = "none" THEN "checked" ELSE "caughtUp"
  /\ pc' = [v \in Writes |-> IF v \in Members(batch[w]) THEN "speculated" ELSE pc[v]]
  /\ frame' = [v \in Writes |-> IF v \in Members(batch[w])
                 THEN [val |-> store.val \cup {batch[w][i] : i \in 1..Position(v)},
                       in |-> IF Guard = "term" THEN caughtUpTerm[n] ELSE 0]
                 ELSE frame[v]]
  /\ UNCHANGED <<raftVars, applied, nodeVars, at, batch, result>>

\* n.raft.ApplyLog for each write of the batch in turn, with caughtUpTerm in Extensions:
\* the leader appends the entry, a non-leader answers ErrNotLeader. Raft takes them one
\* by one, so the leadership can change between two of them.
RaftApply(w) ==
  LET n == at[w] IN
  /\ pc[w] = "speculated"
  /\ \A i \in 1..(Position(w) - 1) : pc[batch[w][i]] # "speculated"
  /\ \/ /\ role[n] = "leader"
        /\ log' = [log EXCEPT ![n] = Append(@,
             [term |-> term[n], write |-> w, val |-> frame[w].val,
              in |-> frame[w].in])]
        /\ match' = [match EXCEPT ![n][n] = Len(log[n]) + 1]
        /\ pc' = [pc EXCEPT ![w] = "applying"]
        /\ frame' = [frame EXCEPT ![w] = NoFrame]
        /\ UNCHANGED result
     \/ /\ role[n] # "leader" \/ EnqueueTimeout
        /\ Finish(w, "refused") /\ UNCHANGED <<log, match>>
  /\ UNCHANGED <<role, term, commit, agreed, applied, nodeVars, at, batch>>

\* fsm.Apply on any node. On the node that proposed the entry it also answers
\* future.Response(), which is when Write returns to the client.
FSMApply(n) ==
  LET i == applied[n] + 1
      w == log[n][i].write IN
  /\ applied[n] < commit[n]
  /\ applied' = [applied EXCEPT ![n] = i]
  /\ IF w # "noop" /\ w \in InWrite(n)
     THEN Finish(w, IF w \in Store(log[n], i).val THEN "acked" ELSE "refused")
     ELSE UNCHANGED <<pc, frame, result>>
  /\ UNCHANGED <<raftVars, nodeVars, at, batch>>

(**************************** Raft, kept abstract *****************************)

\* Nodes in S stop leading. A write whose entry is not committed yet gets
\* ErrLeadershipLost; the entry stays in the log and may still commit.
Lost(S) == {w \in Writes : /\ pc[w] = "applying" /\ at[w] \in S /\ role[at[w]] = "leader"
                           /\ Index(log[at[w]], w) > commit[at[w]]}
StepDownWrites(S) ==
  /\ pc' = [w \in Writes |-> IF w \in Lost(S) THEN "done" ELSE pc[w]]
  /\ result' = [w \in Writes |-> IF w \in Lost(S)
                 THEN (IF LostIsRefused THEN "refused" ELSE "unknown") ELSE result[w]]
  /\ UNCHANGED <<at, batch, frame>>

UpToDate(n, m) ==
  LET lastTerm(l) == IF l = <<>> THEN 0 ELSE l[Len(l)].term IN
  \/ lastTerm(log[n]) > lastTerm(log[m])
  \/ lastTerm(log[n]) = lastTerm(log[m]) /\ Len(log[n]) >= Len(log[m])

\* n wins a majority. State() says Leader from here on, while the FSM may still
\* be behind: earlier entries commit only once this term's no-op does.
Elect(n) ==
  \E Q \in Quorum :
    LET t == Max({term[m] : m \in Q}) + 1 IN
    /\ n \in Q /\ role[n] = "follower" /\ t <= MaxTerm
    /\ \A m \in Q : UpToDate(n, m)
    /\ term' = [m \in Nodes |-> IF m \in Q THEN t ELSE term[m]]
    /\ role' = [m \in Nodes |-> IF m = n THEN "leader"
                                ELSE IF m \in Q THEN "follower" ELSE role[m]]
    /\ log' = [log EXCEPT ![n] = Append(@, Noop(t))]
    /\ match' = [m \in Nodes |-> IF m = n
                   THEN [k \in Nodes |-> IF k = n THEN Len(log[n]) + 1 ELSE 0]
                   ELSE IF m \in Q THEN [k \in Nodes |-> 0] ELSE match[m]]
    /\ StepDownWrites(Q)
    /\ UNCHANGED <<commit, agreed, applied, nodeVars>>

\* A leader that cannot reach a majority gives up its lease and steps down.
LoseLease(n) ==
  /\ role[n] = "leader"
  /\ role' = [role EXCEPT ![n] = "follower"]
  /\ match' = [match EXCEPT ![n] = [k \in Nodes |-> 0]]
  /\ StepDownWrites({n})
  /\ UNCHANGED <<term, log, commit, agreed, applied, nodeVars>>

\* AppendEntries from leader n to m, and m's answer.
Replicate(n, m) ==
  /\ n # m /\ role[n] = "leader" /\ term[m] <= term[n]
  /\ match[n][m] < Len(log[n]) \/ commit[m] < commit[n]
  /\ term' = [term EXCEPT ![m] = term[n]]
  /\ role' = [role EXCEPT ![m] = "follower"]
  /\ log' = [log EXCEPT ![m] = log[n]]
  /\ commit' = [commit EXCEPT ![m] = Max({@, commit[n]})]
  /\ match' = [match EXCEPT ![n][m] = Len(log[n]), ![m] = [k \in Nodes |-> 0]]
  /\ StepDownWrites({m})
  /\ UNCHANGED <<agreed, applied, nodeVars>>

\* A leader commits what a majority holds, counting only entries of its own term.
Commit(n) ==
  \E i \in (commit[n] + 1)..Len(log[n]) :
    /\ role[n] = "leader" /\ log[n][i].term = term[n]
    /\ {m \in Nodes : match[n][m] >= i} \in Quorum
    /\ commit' = [commit EXCEPT ![n] = i]
    /\ agreed' = IF i > Len(agreed) THEN SubSeq(log[n], 1, i) ELSE agreed
    /\ UNCHANGED <<role, term, log, match, applied, nodeVars, writeVars>>

\* The process dies and comes back: an empty store, the log still on disk, and
\* no memory of how far it had committed. Its clients saw the connection drop.
Restart(n) ==
  /\ restarts < MaxRestarts /\ restarts' = restarts + 1
  /\ role' = [role EXCEPT ![n] = "follower"]
  /\ commit' = [commit EXCEPT ![n] = 0]
  /\ applied' = [applied EXCEPT ![n] = 0]
  /\ caughtUpTerm' = [caughtUpTerm EXCEPT ![n] = 0]
  /\ match' = [match EXCEPT ![n] = [k \in Nodes |-> 0]]
  /\ pc' = [w \in Writes |-> IF w \in InWrite(n) THEN "done" ELSE pc[w]]
  /\ result' = [w \in Writes |-> IF w \in InWrite(n) THEN "unknown" ELSE result[w]]
  /\ frame' = [w \in Writes |-> IF w \in InWrite(n) THEN NoFrame ELSE frame[w]]
  /\ UNCHANGED <<term, log, agreed, at, batch>>

Next ==
  \/ \E b \in Batches, n \in Nodes : CheckLeader(b, n)
  \/ \E w \in Writes : Speculate(w)
  \/ \E w \in Writes : CatchUp(w)
  \/ \E w \in Writes : CatchUpFails(w)
  \/ \E w \in Writes : RaftApply(w)
  \/ \E n \in Nodes : FSMApply(n)
  \/ \E n \in Nodes : Elect(n)
  \/ \E n \in Nodes : LoseLease(n)
  \/ \E n, m \in Nodes : Replicate(n, m)
  \/ \E n \in Nodes : Commit(n)
  \/ \E n \in Nodes : Restart(n)

Spec == Init /\ [][Next]_vars

\* Nodes are interchangeable and so are writes, so TLC checks one of each kind.
Symmetry == Permutations(Nodes) \cup Permutations(Writes)

(********************************* Properties *********************************)

\* An acknowledged write is never undone by another write.
AckedWriteKept ==
  \A w \in Writes : result[w] = "acked" => w \in Store(agreed, Len(agreed)).val

\* A write refused as "not the leader" never takes effect later.
RefusedWriteHasNoEffect ==
  \A w \in Writes : result[w] = "refused" =>
    \A i \in 1..Len(agreed) : w \notin Store(agreed, i).val

\* Sanity of the Raft abstraction: every committed prefix is the agreed one.
LogsAgree ==
  \A n \in Nodes : /\ commit[n] <= Len(agreed)
                   /\ SubSeq(log[n], 1, commit[n]) = SubSeq(agreed, 1, commit[n])
=============================================================================
