package cluster

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"

	"github.com/skyoo2003/kvs/internal/datadir"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

// lockTimeout is how long Recover waits for the Raft log of a node that may just be stopping.
const lockTimeout = time.Second

// raftState is what Raft keeps in its log file.
type raftState interface {
	raft.LogStore
	raft.StableStore
}

// Recover makes a new cluster of one node out of the directory of a stopped one, for when the majority is
// gone for good. It says to out what the directory holds and what will happen, and does it only if confirmed.
// store is an empty one with the codec the node runs with, and is of no use afterwards.
func Recover(cfg Config, store *kvs.Store, confirmed bool, out io.Writer) error {
	if addr, err := net.ResolveTCPAddr("tcp", cfg.RaftAddr); err != nil {
		return fmt.Errorf("resolve raft address %s: %w", cfg.RaftAddr, err)
	} else if addr.IP == nil || addr.IP.IsUnspecified() {
		return fmt.Errorf("raft address %s names no host, so the other nodes could not reach this one", cfg.RaftAddr)
	}

	found, err := examine(cfg)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(found.servers, func(server raft.Server) bool { return string(server.ID) == cfg.NodeID }) {
		return fmt.Errorf("%s belongs to a cluster without a node %s. It knows these node ids: %s",
			cfg.DataDir, cfg.NodeID, found.ids())
	}

	if _, err = fmt.Fprintf(out, recoverPlan, cfg.DataDir, cfg.NodeID, cfg.RaftAddr,
		found.lastTerm, found.lastIndex, found.logged, found.snapshot, found.ids()); err != nil {
		return err
	}
	if !confirmed {
		_, err = fmt.Fprintln(out, "\nNothing was changed. Add --yes to go ahead.")

		return err
	}

	logs, snapshots, err := openRaftState(cfg, false)
	if err != nil {
		return err
	}
	id, err := rewrite(cfg, store, logs, snapshots)
	if closeErr := logs.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("recover %s: %w. Do not start a node on it before this command has succeeded", cfg.DataDir, err)
	}

	_, err = fmt.Fprintf(out, "\nDone. This is now cluster %s. Start this node without --join, "+
		"and the others with an empty data directory and --join.\n", id)

	return err
}

const recoverPlan = `This makes %s a new cluster with one member, node %s at %s.

Last entry:       term %d, index %d
Entries:          %d in the log, and a snapshot of everything up to index %d (0 is no snapshot)
Members known:    %s

Run it on exactly one node, the most advanced: the one whose last entry has the highest term, and among
those the highest index. To compare, run this without --yes on every directory that is left.

- Whatever was acknowledged and is not in this directory is lost.
- Writes whose outcome was unknown may become final, as nobody is left to say what was agreed on.
- The cluster gets a new id, and refuses the nodes of the old one. Never use their directories again:
  empty them, and start those nodes with --join.
`

// examine looks at the directory without changing anything in it.
func examine(cfg Config) (recoverable, error) {
	path := filepath.Join(cfg.DataDir, datadir.RaftName, datadir.RaftLogName)
	if _, err := os.Stat(path); err != nil {
		return recoverable{}, fmt.Errorf("%s is not the data directory of a cluster node: %w", cfg.DataDir, err)
	}
	if err := datadir.Check(cfg.DataDir); err != nil {
		return recoverable{}, err
	}

	logs, snapshots, err := openRaftState(cfg, true)
	if err != nil {
		return recoverable{}, err
	}
	defer func() { _ = logs.Close() }()

	found, err := readState(logs, snapshots)
	if err != nil {
		return recoverable{}, fmt.Errorf("read the raft state in %s: %w", cfg.DataDir, err)
	}
	if found.lastIndex == 0 {
		return recoverable{}, fmt.Errorf("%s holds no entries, so there is nothing to recover", cfg.DataDir)
	}

	return found, nil
}

// openRaftState opens what Start opens. A running node holds the lock on the Raft log.
func openRaftState(cfg Config, readOnly bool) (*raftboltdb.BoltStore, raft.SnapshotStore, error) {
	dir := filepath.Join(cfg.DataDir, datadir.RaftName)

	logs, err := raftboltdb.New(raftboltdb.Options{
		Path:        filepath.Join(dir, datadir.RaftLogName),
		BoltOptions: &bbolt.Options{ReadOnly: readOnly, Timeout: lockTimeout},
	})
	if errors.Is(err, bolterrors.ErrTimeout) {
		return nil, nil, fmt.Errorf("%s: %w: stop the kvs that runs on it first", cfg.DataDir, datadir.ErrLocked)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open raft log: %w", err)
	}

	snapshots, err := raft.NewFileSnapshotStoreWithLogger(dir, snapshotsRetained, recoverLogger(cfg))
	if err != nil {
		_ = logs.Close()

		return nil, nil, fmt.Errorf("open raft snapshots: %w", err)
	}

	return logs, snapshots, nil
}

func recoverLogger(cfg Config) hclog.Logger {
	return hclog.New(&hclog.LoggerOptions{Output: cfg.logOutput(), Level: hclog.Warn})
}

// recoverable is what a directory holds, as raft.RecoverCluster will see it.
type recoverable struct {
	lastTerm, lastIndex uint64
	// logged is how many entries are in the log, and snapshot the last one that the snapshot covers.
	logged, snapshot uint64
	servers          []raft.Server
}

func (r recoverable) ids() string {
	ids := make([]string, len(r.servers))
	for i, server := range r.servers {
		ids[i] = string(server.ID)
	}

	return strings.Join(ids, ", ")
}

func readState(logs raft.LogStore, snapshots raft.SnapshotStore) (recoverable, error) {
	var found recoverable

	metas, err := snapshots.List()
	if err != nil {
		return found, err
	}
	for _, meta := range metas {
		// Opening it verifies its checksum. Raft goes on to an older one too.
		if _, source, openErr := snapshots.Open(meta.ID); openErr == nil {
			_ = source.Close()
			found.lastTerm, found.lastIndex, found.snapshot = meta.Term, meta.Index, meta.Index
			found.servers = meta.Configuration.Servers

			break
		}
	}

	first, err := logs.FirstIndex()
	if err != nil {
		return found, err
	}
	last, err := logs.LastIndex()
	if err != nil {
		return found, err
	}
	if last > 0 {
		found.logged = last - first + 1
	}
	for index := found.snapshot + 1; index <= last; index++ {
		var entry raft.Log
		if err := logs.GetLog(index, &entry); err != nil {
			return found, fmt.Errorf("entry %d: %w", index, err)
		}
		found.lastTerm, found.lastIndex = entry.Term, entry.Index
		if entry.Type == raft.LogConfiguration {
			found.servers = raft.DecodeConfiguration(entry.Data).Servers
		}
	}

	if len(metas) > 0 && (found.snapshot == 0 || found.lastIndex < metas[0].Index) {
		return found, fmt.Errorf("snapshot %s is damaged, and the rest ends before it", metas[0].ID)
	}

	return found, nil
}

// rewrite gives the directory a new cluster id and then a configuration of this node alone, and returns the id.
func rewrite(cfg Config, store *kvs.Store, state raftState, snapshots raft.SnapshotStore) (string, error) {
	id := recoveredMark + rand.Text()

	config := raft.DefaultConfig()
	config.LocalID = raft.ServerID(cfg.NodeID)
	config.Logger = recoverLogger(cfg)

	alone := raft.Configuration{Servers: []raft.Server{{ID: config.LocalID, Address: raft.ServerAddress(cfg.RaftAddr)}}}
	// Raft only asks it to encode the address.
	_, transport := raft.NewInmemTransport(raft.ServerAddress(cfg.RaftAddr))

	machine := &recoveryFSM{
		// The new id is there from the start, so that an entry with the old one is not taken up.
		fsm: &fsm{store: store, identity: &identity{stable: state, id: id}},
		dir: cfg.DataDir,
	}
	if err := raft.RecoverCluster(config, machine, state, state, snapshots, transport, alone); err != nil {
		return "", err
	}

	// Raft uses the snapshot with the latest name, and a name ends in the time.
	found, err := readState(state, snapshots)
	if err != nil {
		return "", err
	}
	if !slices.Equal(found.servers, alone.Servers) {
		return "", errors.New("an older snapshot has a later time than the new one: set the clock right and try again")
	}

	return id, nil
}

// recoveryFSM puts the new cluster id between the two halves of raft.RecoverCluster. That calls Snapshot once
// it has read everything, and writes the new configuration after. An interruption in between leaves a node
// that neither side listens to. The other way around, it would be one the old members still talk to.
type recoveryFSM struct {
	*fsm
	dir string
	err error
}

// Apply keeps the first error for Snapshot, because raft.RecoverCluster ignores what it returns.
func (f *recoveryFSM) Apply(entry *raft.Log) interface{} {
	if _, err := f.apply(entry); err != nil && !errors.Is(err, errStaleTerm) && f.err == nil {
		f.err = fmt.Errorf("entry %d: %w", entry.Index, err)
	}

	return nil
}

func (f *recoveryFSM) Snapshot() (raft.FSMSnapshot, error) {
	if f.err != nil {
		return nil, f.err
	}
	frozen, err := f.fsm.Snapshot()
	if err != nil {
		return nil, err
	}

	// The snapshot is in the format of this build.
	if err := datadir.Ensure(f.dir); err != nil {
		return nil, err
	}
	if err := f.identity.stable.Set(clusterIDKey, []byte(f.identity.id)); err != nil {
		return nil, fmt.Errorf("store the cluster id: %w", err)
	}

	return frozen, nil
}
