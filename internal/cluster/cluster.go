// Package cluster runs a kvs node as one member of a Raft cluster, so that losing the leader
// costs an election rather than a person.
//
// It lives here rather than in the kvs package on purpose: a consensus library is a heavy thing
// to hand someone who only wanted an in-process key-value store, and the library API never
// needs it.
package cluster

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"

	"github.com/skyoo2003/kvs/internal/datadir"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

const (
	// applyTimeout bounds how long a write waits for the cluster to agree. Past it the caller
	// gets an error rather than a hang, and may or may not have landed — the same ambiguity any
	// timed-out write has.
	applyTimeout = 10 * time.Second

	// transportPool and transportTimeout are what Raft's own examples use.
	transportPool    = 3
	transportTimeout = 10 * time.Second

	// snapshotsRetained is how many old snapshots to keep. Two is enough to survive one that
	// turns out to be unreadable.
	snapshotsRetained = 2
)

// ErrOutcomeUnknown is what a write gets back when the leader stepped down after proposing it and
// before the cluster confirmed it. The entry may still commit, so this is not a kvs.ErrNotLeader,
// which tells a client that sending the write again is safe.
var ErrOutcomeUnknown = errors.New("leadership lost mid-write: it may or may not have been applied")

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
	store     *kvs.Store
	transport *raft.NetworkTransport
	logs      *raftboltdb.BoltStore
	// id is this node's own identity, kept so that it can leave itself out when counting the
	// others.
	id string

	// applyMu serializes the two halves of a write. Working out what a transaction would change
	// and getting the cluster to agree to it have to happen as one step, or two writes computed
	// against the same state would both commit and the second would quietly undo the first.
	//
	// ponytail: this makes writes strictly one at a time per leader, each paying a full
	// consensus round. Batching several transactions into one round is the upgrade path; the
	// milestone here is that writes come back at all, not that they come back fast.
	applyMu sync.Mutex
	// caughtUpTerm is the last term this node led with its store known to hold every earlier entry.
	// Only one node leads a term, so nothing can get ahead of the store again until the term
	// changes. Guarded by applyMu.
	caughtUpTerm uint64
}

// Start brings this node up and, if asked, starts a new cluster around it.
func Start(cfg Config, store *kvs.Store) (*Node, error) {
	// A clustered node never goes through kvs.Open, so the format check has to happen here too
	// or the Raft store would be handed a directory nobody vouched for.
	if err := datadir.Ensure(cfg.DataDir); err != nil {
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

	transport, err := raft.NewTCPTransport(cfg.RaftAddr, advertise, transportPool, transportTimeout, output)
	if err != nil {
		return nil, fmt.Errorf("listen raft %s: %w", cfg.RaftAddr, err)
	}

	snapshots, err := raft.NewFileSnapshotStore(dir, snapshotsRetained, output)
	if err != nil {
		_ = transport.Close()

		return nil, fmt.Errorf("open raft snapshots: %w", err)
	}

	logs, err := raftboltdb.NewBoltStore(filepath.Join(dir, "raft.db"))
	if err != nil {
		_ = transport.Close()

		return nil, fmt.Errorf("open raft log: %w", err)
	}

	config := raft.DefaultConfig()
	config.LocalID = raft.ServerID(cfg.NodeID)
	config.Logger = hclog.New(&hclog.LoggerOptions{Name: "raft", Output: output, Level: hclog.Warn})

	consensus, err := raft.NewRaft(config, &fsm{store: store}, logs, logs, snapshots, transport)
	if err != nil {
		_ = logs.Close()
		_ = transport.Close()

		return nil, fmt.Errorf("start raft: %w", err)
	}

	node := &Node{raft: consensus, store: store, transport: transport, logs: logs, id: cfg.NodeID}

	if err := node.bootstrapIfAsked(cfg, config.LocalID, logs, snapshots); err != nil {
		_ = node.Close()

		return nil, err
	}

	// Every change now arrives through consensus, including on the leader.
	store.SetReplicator(node.Write)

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

	future := n.raft.BootstrapCluster(raft.Configuration{Servers: []raft.Server{{
		ID:      id,
		Address: n.transport.LocalAddr(),
	}}})
	if err := future.Error(); err != nil {
		return fmt.Errorf("bootstrap cluster: %w", err)
	}

	return nil
}

// Write runs fn on the leader, gets the cluster to agree on what it would change, and only then
// lets any node change anything.
//
// The order is the reason Speculate exists: applying first and replicating after would leave a
// leader that lost an election holding writes nobody else has.
func (n *Node) Write(fn func(tx *kvs.Tx) error) (int64, error) {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()

	if n.raft.State() != raft.Leader {
		return 0, &kvs.NotLeaderError{Leader: n.LeaderID()}
	}

	if err := n.catchUp(); err != nil {
		return 0, err
	}

	lines, err := n.store.Speculate(fn)
	if err != nil {
		return 0, err
	}
	// A transaction that changed nothing has nothing to agree on.
	if len(lines) == 0 {
		return n.store.Revision(), nil
	}

	payload, err := json.Marshal(lines)
	if err != nil {
		return 0, fmt.Errorf("encode frame: %w", err)
	}

	// The leadership may have left and come back since catchUp, with another leader's writes in
	// between, so the entry says which term it was worked out in and fsm.Apply checks.
	future := n.raft.ApplyLog(raft.Log{
		Data:       payload,
		Extensions: binary.BigEndian.AppendUint64(nil, n.caughtUpTerm),
	}, applyTimeout)
	if err := future.Error(); err != nil {
		if errors.Is(err, raft.ErrNotLeader) {
			return 0, &kvs.NotLeaderError{Leader: n.LeaderID()}
		}
		if errors.Is(err, raft.ErrLeadershipLost) {
			return 0, ErrOutcomeUnknown
		}

		return 0, fmt.Errorf("replicate write: %w", err)
	}

	// The FSM reports what applying the frame did: the revision it landed at, or the error that
	// stopped it, which is where a decode failure surfaces.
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

	if err := n.raft.Barrier(applyTimeout).Error(); err != nil {
		// Nothing has been proposed yet, so losing the leadership here really is a refusal.
		if errors.Is(err, raft.ErrLeadershipLost) || errors.Is(err, raft.ErrNotLeader) {
			return &kvs.NotLeaderError{Leader: n.LeaderID()}
		}

		return fmt.Errorf("catch up with the cluster: %w", err)
	}

	n.caughtUpTerm = term

	return nil
}

// Join adds another node as a voting member. Only the leader can, so a node that is asked and is
// not the leader says where to go instead.
func (n *Node) Join(id, addr string) error {
	if n.raft.State() != raft.Leader {
		return &kvs.NotLeaderError{Leader: n.LeaderID()}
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

// Peers is how many nodes other than this one are voting members. It comes from the agreed
// configuration rather than from live connections, so a member that is currently down still
// counts: it is expected back, and a count that dropped when a node went quiet would report the
// cluster as smaller than the majority is calculated against.
func (n *Node) Peers() int {
	future := n.raft.GetConfiguration()
	if err := future.Error(); err != nil {
		return 0
	}

	peers := 0
	for _, server := range future.Configuration().Servers {
		if string(server.ID) != n.id {
			peers++
		}
	}

	return peers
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

	if err := n.raft.Shutdown().Error(); err != nil {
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
	store *kvs.Store
}

func (f *fsm) Apply(entry *raft.Log) interface{} {
	// Entries written before kvs recorded the term carry none and are applied as they always were.
	if len(entry.Extensions) == 8 && binary.BigEndian.Uint64(entry.Extensions) != entry.Term {
		return errStaleTerm
	}

	var lines [][]byte
	if err := json.Unmarshal(entry.Data, &lines); err != nil {
		return fmt.Errorf("decode frame: %w", err)
	}

	// The entry's index is the write's revision: every node applies the same entry at the same
	// index, however far behind it was or whichever snapshot it started from.
	//nolint:gosec // A Raft index counts log entries and stays far below 2^63.
	rev, err := f.store.ApplyReplicated(int64(entry.Index), lines)
	if err != nil {
		return err
	}

	return rev
}

func (f *fsm) Snapshot() (raft.FSMSnapshot, error) {
	lines, err := f.store.Snapshot()
	if err != nil {
		return nil, err
	}

	return &snapshot{lines: lines}, nil
}

func (f *fsm) Restore(reader io.ReadCloser) error {
	defer func() { _ = reader.Close() }()

	var lines [][]byte
	if err := json.NewDecoder(reader).Decode(&lines); err != nil {
		return fmt.Errorf("decode snapshot: %w", err)
	}

	return f.store.ReplaceWith(lines)
}

// snapshot is the keyspace as it stood when Raft asked, already encoded. Holding the encoded
// form rather than the store is what lets Persist run without holding up writes.
type snapshot struct {
	lines [][]byte
}

func (s *snapshot) Persist(sink raft.SnapshotSink) error {
	if err := json.NewEncoder(sink).Encode(s.lines); err != nil {
		_ = sink.Cancel()

		return fmt.Errorf("write snapshot: %w", err)
	}

	if err := sink.Close(); err != nil {
		return fmt.Errorf("close snapshot: %w", err)
	}

	return nil
}

func (s *snapshot) Release() {}
