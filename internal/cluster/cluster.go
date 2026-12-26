// Package cluster runs a kvs node as one member of a Raft cluster, so that losing the leader
// costs an election rather than a person.
//
// It lives here rather than in the kvs package on purpose: a consensus library is a heavy thing
// to hand someone who only wanted an in-process key-value store, and the library API never
// needs it.
package cluster

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"github.com/skyoo2003/kvs/internal/datadir"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

const (
	// applyTimeout bounds how long a membership change, or a new leader catching up, waits for Raft to
	// take it. Writes have none: see propose.
	applyTimeout = 10 * time.Second

	// maxBatch is how many writes are worked out and proposed together. It is Raft's default
	// MaxAppendEntries, so a batch reaches a follower in one message and its disk in one flush.
	maxBatch = 64

	// maxEntry is how many bytes the Raft entry of one write may have, which is just under 9 MiB of plain
	// text. Raft's decoder copies all it has read of an entry for every 256 KiB more, so the time it takes
	// grows with the square of the size: 0.1 seconds here, and over 10 for a value of 128 MiB. That is
	// past transportTimeout, so such an entry never arrives, and no write after it can overtake it.
	maxEntry = 16 << 20

	// maxMessage is how many bytes of entries a follower gets in one message, and about how many a batch
	// comes to. Raft puts up to 64 entries in one message or one write to the disk, whatever their size, and
	// that many large ones take longer than transportTimeout too.
	maxMessage = 4 * maxEntry

	// transportPool and transportTimeout are what Raft's own examples use.
	transportPool    = 3
	transportTimeout = 10 * time.Second

	// snapshotsRetained is how many old snapshots to keep. Two is enough to survive one that
	// turns out to be unreadable.
	snapshotsRetained = 2

	// catchUpPoll is how often a node that has just started looks whether it may answer reads yet.
	catchUpPoll = 10 * time.Millisecond
)

// ErrOutcomeUnknown is what a write gets back when the leader stepped down after proposing it and
// before the cluster confirmed it. The entry may still commit, so this is not a kvs.ErrNotLeader,
// which tells a client that sending the write again is safe.
var ErrOutcomeUnknown = errors.New("leadership lost mid-write: it may or may not have been applied")

// ErrWriteTooLarge is what a write gets back when its Raft entry would be over maxEntry. Nothing was
// proposed, and sending the write again gives the same answer.
var ErrWriteTooLarge = errors.New("write too large: a cluster takes about 8 MiB of text in one, " +
	"and a change to a list, hash, set or sorted set counts as the whole of it")

// errStaleTerm is what applying an entry gives when it was worked out in an earlier term than the one
// it was logged in. Every node skips it, so nothing changed anywhere.
var errStaleTerm = errors.New("write was worked out in an earlier term")

// Config is what one node needs to stand up and be found.
type Config struct {
	// NodeID is this node's stable identity in the cluster, and by convention the address
	// clients use to reach it: that is what a node redirects a write to when it is not the
	// leader.
	NodeID string
	// RaftAddr is where the other nodes talk to this one. It is not a client address.
	RaftAddr string
	// DataDir holds the Raft log and snapshots, under a subdirectory of its own.
	DataDir string
	// Bootstrap starts a brand new cluster of one, which exactly one node in a new deployment
	// should do. A node that already has a log already has its cluster and ignores this.
	Bootstrap bool
	// LogOutput is where the consensus library writes. Nil means standard error; a test that
	// stands up three nodes points it somewhere quieter.
	LogOutput io.Writer
}

func (c Config) logOutput() io.Writer {
	if c.LogOutput == nil {
		return os.Stderr
	}

	return c.LogOutput
}

// Node is this process's membership in the cluster.
type Node struct {
	raft      *raft.Raft
	fsm       *fsm
	store     *kvs.Store
	transport *guardedTransport
	identity  *identity
	logs      *raftboltdb.BoltStore
	// id is this node's own identity, kept so that it can leave itself out when counting the
	// others.
	id string

	// queue holds the writes nobody has worked out yet, oldest first.
	queueMu sync.Mutex
	queue   []*write

	// applyMu serializes the two halves of a batch of writes. Working out what they would change and
	// getting the cluster to agree to it have to happen as one step, or two batches computed against the
	// same state would both commit and the second would quietly undo the first.
	//
	// Whoever gets it runs the queue's next batch, for its own write and for everyone else in it, while
	// later writes gather for the one after.
	applyMu sync.Mutex
	// caughtUpTerm is the last term this node led with its store known to hold every earlier entry.
	// Only one node leads a term, so nothing can get ahead of the store again until the term
	// changes. Guarded by applyMu.
	caughtUpTerm uint64
	// strayTerm is a term this node led before it learned that it belongs to somebody else's cluster. It
	// takes no writes in that term, as they would be lost. Guarded by applyMu.
	strayTerm uint64
	// warned is set once a message from another cluster has been logged.
	warned atomic.Bool

	// commitPoint is the entry this node has to apply before it answers reads, or zero until a leader has
	// named one. leaderTerm and leaderEntry are what learn works it out from, and only it touches them.
	commitPoint atomic.Uint64
	leaderTerm  uint64
	leaderEntry uint64
}

// Start brings this node up and, if asked, starts a new cluster around it.
func Start(cfg Config, store *kvs.Store) (*Node, error) {
	// A clustered node never goes through kvs.Open, so the format check has to happen here too
	// or the Raft store would be handed a directory nobody vouched for.
	if err := datadir.EnsureMode(cfg.DataDir, datadir.RaftName); err != nil {
		return nil, err
	}

	dir := filepath.Join(cfg.DataDir, datadir.RaftName)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create raft dir: %w", err)
	}

	advertise, err := net.ResolveTCPAddr("tcp", cfg.RaftAddr)
	if err != nil {
		return nil, fmt.Errorf("resolve raft address %s: %w", cfg.RaftAddr, err)
	}

	output := cfg.logOutput()

	inner, err := raft.NewTCPTransport(cfg.RaftAddr, advertise, transportPool, transportTimeout, output)
	if err != nil {
		return nil, fmt.Errorf("listen raft %s: %w", cfg.RaftAddr, err)
	}

	snapshots, err := raft.NewFileSnapshotStore(dir, snapshotsRetained, output)
	if err != nil {
		_ = inner.Close()

		return nil, fmt.Errorf("open raft snapshots: %w", err)
	}

	logs, err := raftboltdb.NewBoltStore(filepath.Join(dir, datadir.RaftLogName))
	if err != nil {
		_ = inner.Close()

		return nil, fmt.Errorf("open raft log: %w", err)
	}

	id, err := loadIdentity(logs)
	if err != nil {
		_ = logs.Close()
		_ = inner.Close()

		return nil, err
	}
	transport := newGuardedTransport(inner, id)

	config := raft.DefaultConfig()
	config.LocalID = raft.ServerID(cfg.NodeID)
	// Lets a whole batch be waiting when Raft looks, so that it stores the entries in one go.
	config.BatchApplyCh = true
	config.Logger = hclog.New(&hclog.LoggerOptions{Name: "raft", Output: output, Level: hclog.Warn})

	machine := &fsm{store: store, identity: id}
	consensus, err := raft.NewRaft(config, machine, logs, logs, snapshots, transport)
	if err != nil {
		_ = logs.Close()
		_ = transport.Close()

		return nil, fmt.Errorf("start raft: %w", err)
	}

	node := &Node{
		raft: consensus, fsm: machine, store: store, transport: transport, identity: id, logs: logs, id: cfg.NodeID,
	}
	// Raft has only brought back the snapshot. It applies the log once a leader says how much of it counts.
	store.SetLoading(true)
	transport.guard(node.admit, node.learn)

	if err := node.bootstrapIfAsked(cfg, config.LocalID, logs, snapshots); err != nil {
		_ = node.Close()

		return nil, err
	}

	// Every change now arrives through consensus, including on the leader.
	store.SetReplicator(node.Write)
	go node.awaitCaughtUp()

	return node, nil
}

// bootstrapIfAsked starts a cluster of one, but only for a node that has no log yet. A node that
// already has one already belongs to a cluster, and bootstrapping it again would invent a second
// one alongside the first.
func (n *Node) bootstrapIfAsked(
	cfg Config, id raft.ServerID, logs raft.LogStore, snapshots raft.SnapshotStore,
) error {
	if !cfg.Bootstrap {
		return nil
	}

	stable, ok := logs.(raft.StableStore)
	if !ok {
		return errors.New("raft log store cannot hold stable state")
	}

	existing, err := raft.HasExistingState(logs, stable, snapshots)
	if err != nil {
		return fmt.Errorf("read raft state: %w", err)
	}
	if existing {
		return nil
	}

	log.Printf("kvs: %s holds no cluster yet, so %s starts a new one. If it was in a cluster and lost its disk, "+
		"stop it now, remove it there with KVS.LEAVE and start it with --join", cfg.DataDir, cfg.NodeID)
	future := n.raft.BootstrapCluster(raft.Configuration{Servers: []raft.Server{{
		ID:      id,
		Address: n.transport.LocalAddr(),
	}}})
	// A cluster that still counts this node may have reached it since the check above, and has taken it back.
	if err := future.Error(); err != nil && !errors.Is(err, raft.ErrCantBootstrap) {
		return fmt.Errorf("bootstrap cluster: %w", err)
	}

	return nil
}

// write is one call to Write. Everything but fn is filled in by whoever runs its batch, under applyMu.
type write struct {
	fn   func(tx *kvs.Tx) error
	done bool
	rev  int64
	err  error
	// panicked is what fn panicked with, kept for the goroutine that called Write: the one running the
	// batch is serving somebody else.
	panicked any
}

func (w *write) finish(rev int64, err error) {
	w.done, w.rev, w.err = true, rev, err
}

// run is fn with a panic turned into an error, so that the rest of the batch goes on without it.
func (w *write) run(tx *kvs.Tx) (err error) {
	defer func() {
		if panicked := recover(); panicked != nil {
			w.panicked = fmt.Sprintf("%v\n\n%s", panicked, debug.Stack())
			err = errors.New("write panicked")
		}
	}()

	return w.fn(tx)
}

// Write runs fn on the leader, gets the cluster to agree on what it would change, and only then
// lets any node change anything. Writes that arrive while another is being agreed on go together in
// the next batch. fn may run on another caller's goroutine, but never after Write has returned.
//
// The order is the reason Speculate exists: applying first and replicating after would leave a
// leader that lost an election holding writes nobody else has.
func (n *Node) Write(fn func(tx *kvs.Tx) error) (int64, error) {
	w := &write{fn: fn}

	n.queueMu.Lock()
	n.queue = append(n.queue, w)
	n.queueMu.Unlock()

	n.runUntilDone(w)
	if w.panicked != nil {
		panic(w.panicked)
	}

	return w.rev, w.err
}

// runUntilDone runs batches until w was part of one. The queue is served in order, so that is the next
// one unless more than a batch is waiting ahead of it.
func (n *Node) runUntilDone(w *write) {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()

	for !w.done {
		n.runBatch()
	}
}

// runBatch works out the oldest writes in the queue, proposes them, and finishes each of them. The
// caller holds applyMu.
func (n *Node) runBatch() {
	n.queueMu.Lock()
	batch := slices.Clone(n.queue[:min(len(n.queue), maxBatch)])
	n.queueMu.Unlock()

	ran := len(batch)
	if err := n.readyToLead(); err != nil {
		for _, w := range batch {
			w.finish(0, err)
		}
	} else {
		ran = n.propose(batch)
	}

	n.queueMu.Lock()
	n.queue = slices.Delete(n.queue, 0, ran)
	n.queueMu.Unlock()
}

func (n *Node) readyToLead() error {
	if n.raft.State() != raft.Leader {
		return &kvs.NotLeaderError{Leader: n.LeaderID()}
	}
	if n.strayTerm != 0 && n.raft.CurrentTerm() == n.strayTerm {
		return &kvs.NotLeaderError{}
	}

	return n.catchUp()
}

// admit decides whether Raft gets to see a message from a node of the given cluster. A node from before
// there were ids sends none, and is let in so that a cluster can be upgraded one node at a time, unless
// this cluster was recovered.
func (n *Node) admit(cluster string) error {
	own := n.identity.get()
	if own == "" && cluster != "" {
		// Not during a batch, which is worked out in the belief that this node leads.
		n.applyMu.Lock()
		if n.raft.State() == raft.Leader {
			n.strayTerm = n.raft.CurrentTerm()
			// It caught up with a cluster of its own, which is not the one it is in.
			if !n.store.Loading() {
				n.store.SetLoading(true)
				go n.awaitCaughtUp()
			}
		}
		err := n.identity.adopt(cluster)
		n.applyMu.Unlock()
		if err != nil {
			return err
		}
		own = n.identity.get()
	}
	if cluster == own || (cluster == "" && !strings.HasPrefix(own, recoveredMark)) {
		return nil
	}
	if cluster == "" {
		cluster = "(without an id)"
	}

	if n.warned.CompareAndSwap(false, true) {
		log.Printf("kvs: %s is in cluster %s and refuses messages from cluster %s, which has a node at the same "+
			"address or lost one there. If this node lost its disk, stop it, empty its data directory, "+
			"remove it from the other cluster with KVS.LEAVE and start it with --join", n.id, own, cluster)
	}

	return fmt.Errorf("%s is in cluster %s, not in %s", n.id, own, cluster)
}

// ClusterID is the id of the cluster this node is in. It is empty until the node has learned it.
func (n *Node) ClusterID() string {
	return n.identity.get()
}

// propose works out the batch, hands Raft one entry for each write that changes something, waits for
// them all, and reports how many writes it finished. Those are the first of the batch: SpeculateBatch
// may leave the rest for next time.
//
// Every write was worked out on top of the ones before it, so none may land without them. One log
// keeps its entries in order, so what is left to rule out is an entry Raft turned away while taking a
// later one:
//
//   - The leadership left, and came back in between. The entry says which term it was worked out in,
//     and fsm.Apply skips it in any other.
//   - Raft was too slow to take the entry. That is why ApplyLog gets no timeout here: with one, an entry
//     could be given up on and the next one accepted a moment later, in the same term.
func (n *Node) propose(batch []*write) int {
	fns := make([]func(tx *kvs.Tx) error, len(batch))
	for i, w := range batch {
		fns[i] = w.run
	}
	speculations := n.store.SpeculateBatch(fns, sizeCheck())

	futures := make([]raft.ApplyFuture, len(speculations))
	for i, speculation := range speculations {
		// A transaction that changed nothing has nothing to agree on.
		if speculation.Err != nil || len(speculation.Lines) == 0 {
			continue
		}

		// Byte slices always encode.
		payload, _ := json.Marshal(speculation.Lines)
		futures[i] = n.raft.ApplyLog(raft.Log{
			Data:       payload,
			Extensions: binary.BigEndian.AppendUint64(nil, n.caughtUpTerm),
		}, 0)
	}

	// broken is set once a write of this batch did not land. The answers after it were worked out from a
	// change that never happened, or may not have.
	broken := false
	for i, w := range batch[:len(speculations)] {
		switch {
		case futures[i] != nil:
			rev, err := n.outcome(futures[i])
			broken = broken || err != nil
			w.finish(rev, err)
		case broken:
			// It changed nothing itself, so sending it again is safe.
			w.finish(0, &kvs.NotLeaderError{Leader: n.LeaderID()})
		case speculations[i].Err != nil:
			w.finish(0, speculations[i].Err)
		default:
			w.finish(n.store.Revision(), nil)
		}
	}

	return len(speculations)
}

// sizeCheck refuses a write whose entry would be over maxEntry, and ends the batch once its entries come to
// maxMessage. SpeculateBatch calls it, rather than propose afterwards, so that the writes behind a refused
// one are not worked out from a change that never lands.
func sizeCheck() func(lines [][]byte) (last bool, err error) {
	total := 0

	return func(lines [][]byte) (bool, error) {
		// What json.Marshal makes of lines: brackets, and each line in base64 with two quotes and a comma.
		size := 1
		for _, line := range lines {
			size += base64.StdEncoding.EncodedLen(len(line)) + 3
		}
		if size > maxEntry {
			return false, ErrWriteTooLarge
		}
		total += size

		return total >= maxMessage, nil
	}
}

// outcome waits for one proposed entry and says what became of it.
func (n *Node) outcome(future raft.ApplyFuture) (int64, error) {
	if err := future.Error(); err != nil {
		if errors.Is(err, raft.ErrNotLeader) {
			return 0, &kvs.NotLeaderError{Leader: n.LeaderID()}
		}
		if errors.Is(err, raft.ErrLeadershipLost) {
			return 0, ErrOutcomeUnknown
		}

		return 0, fmt.Errorf("replicate write: %w", err)
	}

	// The FSM reports what applying the frame did: the revision it landed at, or that it was skipped.
	switch result := future.Response().(type) {
	case error:
		if errors.Is(result, errStaleTerm) {
			return 0, &kvs.NotLeaderError{Leader: n.LeaderID()}
		}

		return 0, result
	case int64:
		return result, nil
	default:
		return 0, fmt.Errorf("replicate write: unexpected FSM response %T", result)
	}
}

// catchUp waits, once per term, until the store holds everything agreed before this node won its
// election. raft.State says Leader before that is true, and a write worked out in between would
// overwrite acknowledged ones with values computed from old data.
func (n *Node) catchUp() error {
	term := n.raft.CurrentTerm()
	if term == n.caughtUpTerm {
		return nil
	}

	err := n.raft.Barrier(applyTimeout).Error()
	if err == nil && n.identity.get() == "" {
		err = n.proposeIdentity(term)
	}
	if err != nil {
		// No write has been proposed yet, so losing the leadership here really is a refusal.
		if errors.Is(err, raft.ErrLeadershipLost) || errors.Is(err, raft.ErrNotLeader) {
			return &kvs.NotLeaderError{Leader: n.LeaderID()}
		}

		return fmt.Errorf("catch up with the cluster: %w", err)
	}

	n.caughtUpTerm = term
	n.store.SetLoading(false)

	return nil
}

// awaitCaughtUp lets reads through once the store holds everything this node may have answered with before
// it was restarted, and everything acknowledged before the leader it hears from was elected.
func (n *Node) awaitCaughtUp() {
	for n.store.Loading() && n.raft.State() != raft.Shutdown {
		if point := n.commitPoint.Load(); point != 0 && n.holds(point) {
			n.store.SetLoading(false)
		}
		n.catchUpAsLeader()

		time.Sleep(catchUpPoll)
	}
}

// catchUpAsLeader is catchUp for a leader nobody has written to yet. It leaves the cluster's id to the first
// write, because a first node that lost its disk can only be taken back until it has one.
func (n *Node) catchUpAsLeader() {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()

	if n.raft.State() != raft.Leader || n.raft.CurrentTerm() == n.strayTerm {
		return
	}
	if n.raft.Barrier(applyTimeout).Error() == nil {
		n.store.SetLoading(false)
	}
}

// learn takes the first commit point from a leader that is sure to cover everything committed before it was
// elected. Raft's own CommitIndex is no use for that:
//
//   - It stops at the end of this node's log, which may be far behind the leader's.
//   - A new leader starts from what it knew as a follower, and this node may have known more. A leader only
//     commits by committing an entry of its own term, so a commit index that reaches one is up to date.
func (n *Node) learn(request *raft.AppendEntriesRequest) {
	// Raft ignores a leader from an earlier term, which may have missed commits since.
	if n.commitPoint.Load() != 0 || request.Term < n.raft.CurrentTerm() {
		return
	}

	if request.Term != n.leaderTerm {
		n.leaderTerm, n.leaderEntry = request.Term, 0
	}
	if n.leaderEntry == 0 && request.PrevLogTerm == request.Term {
		n.leaderEntry = request.PrevLogEntry
	}
	for _, entry := range request.Entries {
		if n.leaderEntry == 0 && entry.Term == request.Term {
			n.leaderEntry = entry.Index
		}
	}

	if n.leaderEntry != 0 && request.LeaderCommitIndex >= n.leaderEntry {
		n.commitPoint.Store(request.LeaderCommitIndex)
	}
}

// holds reports whether the store has every write up to index, which is committed. AppliedIndex alone does
// not say so: it counts what Raft has queued for the store. The last write at or before index does, once the
// store has applied it.
func (n *Node) holds(index uint64) bool {
	if n.raft.AppliedIndex() < index {
		return false
	}

	// What a snapshot covers is in the store, and may be gone from the log.
	snapshot, _ := strconv.ParseUint(n.raft.Stats()["last_snapshot_index"], 10, 64)
	for ; index > max(snapshot, n.fsm.applied.Load()); index-- {
		var entry raft.Log
		if err := n.logs.GetLog(index, &entry); err != nil || entry.Type == raft.LogCommand {
			return false
		}
	}

	return true
}

// proposeIdentity gives the cluster an id. It is agreed on like a write, so that every node ends up with
// the same one whoever leads next. The entry is an empty write to a node from before there were ids.
func (n *Node) proposeIdentity(term uint64) error {
	future := n.raft.ApplyLog(raft.Log{
		Data:       []byte("[]"),
		Extensions: append(binary.BigEndian.AppendUint64(nil, term), rand.Text()...),
	}, applyTimeout)
	if err := future.Error(); err != nil {
		return err
	}
	err, _ := future.Response().(error)

	return err
}

// Join adds another node as a voting member. Only the leader can, so a node that is asked and is
// not the leader says where to go instead. cluster is the one the node says it is in, or empty if it is
// new or does not know.
func (n *Node) Join(id, addr, cluster string) error {
	// Ready to lead, and not just leading, because that is when this node knows its own cluster.
	n.applyMu.Lock()
	err := n.readyToLead()
	n.applyMu.Unlock()
	if err != nil {
		return err
	}
	if own := n.identity.get(); cluster != "" && cluster != own {
		return fmt.Errorf("node id %s is in cluster %s and this is cluster %s: one of the two was started by a "+
			"node that lost its disk, which has to be stopped, emptied and started with --join", id, cluster, own)
	}

	members := n.raft.GetConfiguration()
	if err := members.Error(); err != nil {
		return fmt.Errorf("read the cluster membership: %w", err)
	}

	// Re-adding a member that is already there is how a restarted node rejoins, so it is not
	// treated as a mistake. The same id at another address is a second node: letting it in would
	// point the cluster at it and leave the first one out.
	for _, server := range members.Configuration().Servers {
		if string(server.ID) == id && !sameAddr(string(server.Address), addr) {
			return fmt.Errorf("node id %s is already in the cluster at %s: give each node its own --node-id",
				id, server.Address)
		}
	}

	// The index makes Raft refuse this if the membership changed since it was checked above.
	future := n.raft.AddVoter(raft.ServerID(id), raft.ServerAddress(addr), members.Index(), applyTimeout)
	if err := future.Error(); err != nil {
		return fmt.Errorf("add %s to the cluster: %w", id, err)
	}

	return nil
}

// Leave takes a node out of the membership, so that a majority is no longer counted against a node
// that is not coming back. Only the leader can, and not for itself: Raft would stop it right after.
func (n *Node) Leave(id string) error {
	if n.raft.State() != raft.Leader {
		return &kvs.NotLeaderError{Leader: n.LeaderID()}
	}
	if id == n.id {
		return fmt.Errorf("node id %s is the leader: stop it, then send this to the new leader", id)
	}

	members := n.raft.GetConfiguration()
	if err := members.Error(); err != nil {
		return fmt.Errorf("read the cluster membership: %w", err)
	}

	// Raft reports success for an id it does not know, which would hide a typing mistake.
	if !slices.ContainsFunc(members.Configuration().Servers, func(server raft.Server) bool {
		return string(server.ID) == id
	}) {
		return fmt.Errorf("node id %s is not in the cluster", id)
	}

	if err := n.raft.RemoveServer(raft.ServerID(id), members.Index(), applyTimeout).Error(); err != nil {
		return fmt.Errorf("remove %s from the cluster: %w", id, err)
	}

	return nil
}

// sameAddr reports whether two addresses reach the same place. The first node of a cluster is
// recorded by IP and the others as they were typed, so a name has to match the IP it stands for.
func sameAddr(a, b string) bool {
	if a == b {
		return true
	}

	resolvedA, errA := net.ResolveTCPAddr("tcp", a)
	resolvedB, errB := net.ResolveTCPAddr("tcp", b)

	return errA == nil && errB == nil && resolvedA.String() == resolvedB.String()
}

func (n *Node) IsLeader() bool {
	return n.raft.State() == raft.Leader
}

// Member is one voting member of the cluster.
type Member struct{ ID, RaftAddr string }

// Status is what a node knows of its cluster and of how far it has come.
type Status struct {
	// Members are this node and the others. They come from the agreed configuration rather than from live
	// connections, so one that is currently down is still among them: it is expected back, and the majority
	// is calculated with it.
	Members []Member
	// Commit is the last entry this node knows to be agreed on, which on a follower is never past the end of
	// its own log. Applied is the last one Raft has handed to the store.
	Commit, Applied uint64
	// LastContact is when a follower last heard from a leader, and zero if it never has.
	LastContact time.Time
}

func (n *Node) Status() Status {
	status := Status{
		Commit: n.raft.CommitIndex(), Applied: n.raft.AppliedIndex(), LastContact: n.raft.LastContact(),
	}

	future := n.raft.GetConfiguration()
	if future.Error() != nil {
		return status
	}
	for _, server := range future.Configuration().Servers {
		status.Members = append(status.Members, Member{ID: string(server.ID), RaftAddr: string(server.Address)})
	}

	return status
}

// LeaderID is the current leader's node ID, which by convention is the address clients use to
// reach it. It is empty while an election is in progress.
func (n *Node) LeaderID() string {
	_, id := n.raft.LeaderWithID()

	return string(id)
}

// Close releases what this node holds. It does not remove the node from the cluster's
// configuration: a node that goes down is meant to come back and rejoin.
func (n *Node) Close() error {
	n.store.SetReplicator(nil)

	// Raft never answers an entry still in its queue when it stops, so the batch being agreed on goes
	// first. While Raft runs it answers every entry, if only to say that the leadership is lost.
	n.applyMu.Lock()
	err := n.raft.Shutdown().Error()
	n.applyMu.Unlock()
	if err != nil {
		return fmt.Errorf("shut down raft: %w", err)
	}
	if err := n.transport.Close(); err != nil {
		return fmt.Errorf("close raft transport: %w", err)
	}
	if err := n.logs.Close(); err != nil {
		return fmt.Errorf("close raft log: %w", err)
	}

	return nil
}

// fsm is the store seen the way Raft needs to see it. The three methods it has to provide are
// the three the store already grew for its own log and for replication.
type fsm struct {
	store    *kvs.Store
	identity *identity
	// applied is the last entry Apply is done with.
	applied atomic.Uint64
}

// Apply stops the process when it cannot do what the cluster agreed on. Raft would go on to the next entry,
// and only whoever sent the write hears of an error, so this node would keep other data than the rest and
// answer reads from it.
func (f *fsm) Apply(entry *raft.Log) interface{} {
	rev, err := f.apply(entry)
	if err != nil && !errors.Is(err, errStaleTerm) {
		panic(fmt.Sprintf("kvs: this node cannot apply entry %d, which its cluster agreed on, and stops rather than "+
			"go on with different data. If other nodes run a newer kvs, upgrade this one: %v", entry.Index, err))
	}
	f.applied.Store(entry.Index)
	if err != nil {
		return err
	}

	return rev
}

func (f *fsm) apply(entry *raft.Log) (int64, error) {
	// Entries written before kvs recorded the term carry none and are applied as they always were.
	if len(entry.Extensions) == 8 && binary.BigEndian.Uint64(entry.Extensions) != entry.Term {
		return 0, errStaleTerm
	}

	// Only proposeIdentity puts more than the term there.
	if len(entry.Extensions) > 8 {
		if err := f.identity.adopt(string(entry.Extensions[8:])); err != nil {
			return 0, err
		}

		return f.store.Revision(), nil
	}

	var lines [][]byte
	if err := json.Unmarshal(entry.Data, &lines); err != nil {
		return 0, fmt.Errorf("decode frame: %w", err)
	}

	// The entry's index is the write's revision: every node applies the same entry at the same
	// index, however far behind it was or whichever snapshot it started from.
	//nolint:gosec // A Raft index counts log entries and stays far below 2^63.
	return f.store.ApplyReplicated(int64(entry.Index), lines)
}

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	records, release, err := f.store.Freeze()
	if err != nil {
		return nil, err
	}

	return &snapshot{records: records, release: release}, nil
}

func (f *fsm) Restore(reader io.ReadCloser) error {
	defer func() { _ = reader.Close() }()

	var lines [][]byte
	if err := json.NewDecoder(reader).Decode(&lines); err != nil {
		return fmt.Errorf("decode snapshot: %w", err)
	}

	return f.store.ReplaceWith(lines)
}

// snapshot is the keyspace as it stood when Raft asked. Raft holds up writes until Snapshot returns
// but not during Persist, so the encoding is left to Persist.
type snapshot struct {
	records iter.Seq2[[]byte, error]
	release func()
}

func (s *snapshot) Persist(sink raft.SnapshotSink) error {
	if err := writeSnapshot(sink, s.records); err != nil {
		_ = sink.Cancel()

		return fmt.Errorf("write snapshot: %w", err)
	}

	if err := sink.Close(); err != nil {
		return fmt.Errorf("close snapshot: %w", err)
	}

	return nil
}

// writeSnapshot writes the JSON array of byte strings that Restore reads, one record at a time so that
// the whole of it is never in memory.
func writeSnapshot(w io.Writer, records iter.Seq2[[]byte, error]) error {
	separator := "["
	for record, err := range records {
		if err != nil {
			return err
		}

		// Byte slices always encode.
		element, _ := json.Marshal(record)
		if _, err := io.WriteString(w, separator); err != nil {
			return err
		}
		if _, err := w.Write(element); err != nil {
			return err
		}
		separator = ","
	}

	if separator == "[" {
		_, err := io.WriteString(w, "[]")

		return err
	}
	_, err := io.WriteString(w, "]")

	return err
}

func (s *snapshot) Release() { s.release() }
