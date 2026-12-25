package cluster

import (
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/skyoo2003/kvs/internal/datadir"
	"github.com/skyoo2003/kvs/internal/testport"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

func (n *testNode) config() Config {
	return Config{NodeID: n.id, RaftAddr: n.raftAddr, DataDir: n.dir, LogOutput: io.Discard}
}

func (n *testNode) mustRecover(t *testing.T) {
	t.Helper()

	if err := Recover(n.config(), newStore(), true, io.Discard); err != nil {
		t.Fatalf("Recover(%s) error = %v", n.id, err)
	}
}

// replaceDir gives the stopped node a copy of dir, or nothing if dir is empty.
func (n *testNode) replaceDir(t *testing.T, dir string) {
	t.Helper()

	if err := os.RemoveAll(n.dir); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}
	if dir != "" {
		copyDir(t, n.dir, dir)
	}
}

func copyDir(t *testing.T, to, from string) {
	t.Helper()

	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatalf("CopyFS() error = %v", err)
	}
}

func contents(t *testing.T, node *testNode) map[string]kvs.Entry {
	t.Helper()

	held := map[string]kvs.Entry{}
	if err := node.store.Read(func(tx *kvs.ReadTx) error {
		for _, key := range tx.Keys() {
			held[key], _ = tx.Get(key)
		}

		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}

	return held
}

// stoppedCluster is three stopped nodes that all hold early-0 to early-19 and late-0 to late-19. With
// snapshot, the last one has the early ones in a snapshot.
func stoppedCluster(t *testing.T, snapshot bool) []*testNode {
	t.Helper()

	nodes := startCluster(t, 3)
	leader, last := waitForLeader(t, nodes), nodes[2]
	leader.putMany(t, "early-", 20)
	last.mustEventuallyHold(t, "early-19", "x")
	if snapshot {
		if err := last.node.raft.Snapshot().Error(); err != nil {
			t.Fatalf("Snapshot() error = %v", err)
		}
	}
	leader.putMany(t, "late-", 20)
	for _, node := range nodes {
		node.mustEventuallyHold(t, "late-19", "x")
		eventually(t, node.id+" to learn its cluster", func() bool { return node.node.ClusterID() != "" })
	}
	for _, node := range nodes {
		node.stop(t)
	}

	return nodes
}

func TestRecoverFromOneSurvivor(t *testing.T) {
	t.Parallel()

	for name, snapshot := range map[string]bool{"log only": false, "snapshot and log": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			nodes := stoppedCluster(t, snapshot)
			lost, survivor := nodes[:2], nodes[2]
			oldDirs := []string{filepath.Join(t.TempDir(), "0"), filepath.Join(t.TempDir(), "1")}
			for i, node := range lost {
				copyDir(t, oldDirs[i], node.dir)
			}
			oldID := storedID(t, survivor)

			survivor.mustRecover(t)
			survivor.start(t, true)
			waitForWrite(t, []*testNode{survivor}, "recovered", "x")
			survivor.mustEventuallyHold(t, "early-19", "x")
			if got := len(contents(t, survivor)); got != 41 {
				t.Fatalf("the recovered node holds %d keys, want 41", got)
			}
			newID := survivor.node.ClusterID()
			if newID == oldID || !strings.HasPrefix(newID, recoveredMark) {
				t.Fatalf("ClusterID() = %q after recovery and %q before", newID, oldID)
			}

			mustNotMixWithTheOldMajority(t, survivor, lost)

			for _, node := range lost {
				node.replaceDir(t, "")
				node.start(t, false)
				if err := survivor.node.Join(node.id, node.raftAddr, node.node.ClusterID()); err != nil {
					t.Fatalf("Join(%s) error = %v", node.id, err)
				}
				node.mustEventuallyHold(t, "new-19", "x")
				if !maps.Equal(contents(t, node), contents(t, survivor)) {
					t.Errorf("%s holds other data than the recovered node", node.id)
				}
				if got := node.node.ClusterID(); got != newID {
					t.Errorf("ClusterID() of %s = %q, want %q", node.id, got, newID)
				}
			}

			// One old member, in the place of a new one the cluster does talk to.
			lost[1].stop(t)
			lost[1].replaceDir(t, oldDirs[1])
			lost[1].restart(t)
			waitForWrite(t, []*testNode{survivor, lost[0]}, "after", "x")
			time.Sleep(time.Second)
			if !lost[1].store.Loading() || lost[1].node.ClusterID() != oldID {
				t.Errorf("%s took part in the recovered cluster with its old directory", lost[1].id)
			}

			survivor.stop(t)
			survivor.start(t, true)
			waitForWrite(t, []*testNode{survivor, lost[0]}, "after restart", "x")
			if got := survivor.node.ClusterID(); got != newID {
				t.Errorf("ClusterID() after a restart = %q, want %q", got, newID)
			}
		})
	}
}

// The old majority was not lost after all. It goes on by itself, at addresses it knows.
func mustNotMixWithTheOldMajority(t *testing.T, recovered *testNode, old []*testNode) {
	t.Helper()

	for _, node := range old {
		node.restart(t)
		if err := recovered.node.Join(node.id, node.raftAddr, node.node.ClusterID()); err == nil {
			t.Errorf("Join(%s) with its old directory error = nil, want a refusal", node.id)
		}
	}
	waitForWrite(t, old, "old", "x").putMany(t, "old-", 40)
	time.Sleep(time.Second)
	recovered.putMany(t, "new-", 20)
	recovered.mustNotHold(t, "old")
	for _, node := range old {
		node.mustNotHold(t, "recovered")
		node.stop(t)
	}
}

func storedID(t *testing.T, node *testNode) string {
	t.Helper()

	logs, _, err := openRaftState(node.config(), true)
	if err != nil {
		t.Fatalf("openRaftState() error = %v", err)
	}
	defer func() { _ = logs.Close() }()
	id, err := loadIdentity(logs)
	if err != nil {
		t.Fatalf("loadIdentity() error = %v", err)
	}

	return id.get()
}

// A node of the old cluster may never have learned its id, and then it sends none.
func TestARecoveredClusterRefusesMessagesWithoutAnID(t *testing.T) {
	t.Parallel()

	node := startCluster(t, 1)[0]
	waitForWrite(t, []*testNode{node}, "greeting", "hello")
	if err := node.node.admit(""); err != nil {
		t.Fatalf("admit() before recovery error = %v", err)
	}
	node.stop(t)
	node.mustRecover(t)
	node.restart(t)
	if err := node.node.admit(""); err == nil {
		t.Error("admit() after recovery error = nil, want a refusal")
	}
}

func TestRecoverTwice(t *testing.T) {
	t.Parallel()

	survivor := stoppedCluster(t, true)[2]
	survivor.mustRecover(t)
	first := storedID(t, survivor)
	survivor.mustRecover(t)
	if second := storedID(t, survivor); second == first {
		t.Errorf("the cluster id is still %q after a second recovery", first)
	}

	survivor.start(t, true)
	waitForWrite(t, []*testNode{survivor}, "after", "x")
	if got := len(contents(t, survivor)); got != 41 {
		t.Errorf("the node holds %d keys after two recoveries, want 41", got)
	}
}

// A copy of a stopped follower is a backup of the cluster, which may still be running when it is used.
func TestRecoverFromACopyOfAStoppedFollower(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 3)
	leader := waitForLeader(t, nodes)
	follower := without(nodes, leader)[0]
	leader.putMany(t, "before-", 20)
	follower.mustEventuallyHold(t, "before-19", "x")
	follower.stop(t)
	backup := &testNode{id: follower.id, raftAddr: testport.Addr(t), dir: filepath.Join(t.TempDir(), "backup")}
	copyDir(t, backup.dir, follower.dir)
	follower.restart(t)
	leader.putMany(t, "after-", 20)

	backup.mustRecover(t)
	backup.start(t, true)
	waitForWrite(t, []*testNode{backup}, "restored", "x")
	backup.mustEventuallyHold(t, "before-19", "x")
	backup.mustNotHold(t, "after-0")
	follower.mustEventuallyHold(t, "after-19", "x")
	leader.mustNotHold(t, "restored")
}

// files is everything in dir, which need not exist.
func files(t *testing.T, dir string) map[string]string {
	t.Helper()

	found := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path) //nolint:gosec // The test made it.
		found[path] = string(raw)

		return err
	})
	if err != nil {
		t.Fatalf("WalkDir() error = %v", err)
	}

	return found
}

func TestRecoverRefusals(t *testing.T) {
	t.Parallel()

	survivor := stoppedCluster(t, true)[2]
	write := func(name, text string) func(*testing.T, *Config) {
		return func(t *testing.T, cfg *Config) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(cfg.DataDir, name), []byte(text), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
		}
	}
	for name, tt := range map[string]struct {
		prepare func(t *testing.T, cfg *Config)
		want    string
	}{
		"in use": {func(t *testing.T, cfg *Config) {
			t.Helper()
			node := &testNode{id: cfg.NodeID, raftAddr: testport.Addr(t), dir: cfg.DataDir}
			node.restart(t)
		}, datadir.ErrLocked.Error()},
		"a single node's": {func(t *testing.T, cfg *Config) {
			t.Helper()
			cfg.DataDir = t.TempDir()
			write(datadir.LogName, "")(t, cfg)
		}, "not the data directory of a cluster node"},
		"empty": {func(t *testing.T, cfg *Config) {
			t.Helper()
			cfg.DataDir = t.TempDir()
		}, "not the data directory of a cluster node"},
		"missing": {func(t *testing.T, cfg *Config) {
			t.Helper()
			cfg.DataDir = filepath.Join(t.TempDir(), "typo")
		}, "not the data directory of a cluster node"},
		"a node nobody let in": {func(t *testing.T, cfg *Config) {
			t.Helper()
			node := &testNode{id: cfg.NodeID, raftAddr: testport.Addr(t), dir: t.TempDir()}
			node.start(t, false)
			node.stop(t)
			cfg.DataDir = node.dir
		}, "holds no entries"},
		"unknown format": {write(datadir.FormatName, "999\n"), "format 999"},
		"no format": {func(t *testing.T, cfg *Config) {
			t.Helper()
			if err := os.Remove(filepath.Join(cfg.DataDir, datadir.FormatName)); err != nil {
				t.Fatalf("Remove() error = %v", err)
			}
		}, "no format file"},
		"unknown node id":        {func(_ *testing.T, cfg *Config) { cfg.NodeID = "typo" }, "node-0, node-1, node-2"},
		"address without a host": {func(_ *testing.T, cfg *Config) { cfg.RaftAddr = ":7901" }, "names no host"},
		"damaged snapshot": {func(t *testing.T, cfg *Config) {
			t.Helper()
			states, err := filepath.Glob(filepath.Join(cfg.DataDir, datadir.RaftName, "snapshots", "*", "state.bin"))
			if err != nil || len(states) != 1 {
				t.Fatalf("Glob() = %v, %v, want one snapshot", states, err)
			}
			if err := os.WriteFile(states[0], []byte("[]"), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
		}, "damaged"},
		"entry nobody can apply": {func(t *testing.T, cfg *Config) {
			t.Helper()
			logs, _, err := openRaftState(*cfg, false)
			if err != nil {
				t.Fatalf("openRaftState() error = %v", err)
			}
			last, _ := logs.LastIndex()
			if err := logs.StoreLog(&raft.Log{Index: last + 1, Term: 9, Data: []byte("not a frame")}); err != nil {
				t.Fatalf("StoreLog() error = %v", err)
			}
			_ = logs.Close()
		}, "decode frame"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := survivor.config()
			cfg.DataDir = filepath.Join(t.TempDir(), "copy")
			copyDir(t, cfg.DataDir, survivor.dir)
			tt.prepare(t, &cfg)

			// A running node writes, and what cannot be applied is found out with the log open for writing.
			mayWrite := name == "in use" || name == "entry nobody can apply"
			before := files(t, cfg.DataDir)
			err := Recover(cfg, newStore(), true, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Recover() error = %v, want one that says %q", err, tt.want)
			}
			if !mayWrite && !maps.Equal(files(t, cfg.DataDir), before) {
				t.Error("the refusal changed the directory")
			}
		})
	}
}

func TestRecoverWithoutConfirmationOnlyTells(t *testing.T) {
	t.Parallel()

	survivor := stoppedCluster(t, true)[2]
	before := files(t, survivor.dir)
	found, err := examine(survivor.config())
	if err != nil {
		t.Fatalf("examine() error = %v", err)
	}

	var out strings.Builder
	if err := Recover(survivor.config(), newStore(), false, &out); err != nil {
		t.Fatalf("Recover() error = %v", err)
	}
	last := "term " + strconv.FormatUint(found.lastTerm, 10) + ", index " + strconv.FormatUint(found.lastIndex, 10)
	for _, want := range []string{last, "node-0, node-1, node-2", "exactly one node", "is lost", "become final", "--yes"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("Recover() said\n%s\nwant it to mention %q", &out, want)
		}
	}
	if !maps.Equal(files(t, survivor.dir), before) {
		t.Error("Recover() without confirmation changed the directory")
	}
}

// crash ends a recovery by a panic right before its nth write.
type crash struct{ writesLeft int }

func (c *crash) write() {
	if c.writesLeft == 0 {
		panic(c)
	}
	c.writesLeft--
}

type crashingState struct {
	raftState
	*crash
}

func (s crashingState) Set(key, value []byte) error {
	s.write()

	return s.raftState.Set(key, value)
}

func (s crashingState) DeleteRange(first, last uint64) error {
	s.write()

	return s.raftState.DeleteRange(first, last)
}

type crashingSnapshots struct {
	raft.SnapshotStore
	*crash
}

func (s crashingSnapshots) Create(version raft.SnapshotVersion, index, term uint64, configuration raft.Configuration,
	configurationIndex uint64, trans raft.Transport,
) (raft.SnapshotSink, error) {
	s.write()
	sink, err := s.SnapshotStore.Create(version, index, term, configuration, configurationIndex, trans)

	return &crashingSink{SnapshotSink: sink, crash: s.crash}, err
}

type crashingSink struct {
	raft.SnapshotSink
	*crash
	closed bool
}

// Close is called a second time by Raft, which does nothing.
func (s *crashingSink) Close() error {
	if !s.closed {
		s.write()
	}
	s.closed = true

	return s.SnapshotSink.Close()
}

// rewriteUntil is rewrite cut off before its write number n, and reports whether it was.
func rewriteUntil(t *testing.T, cfg Config, n int) (cut bool) {
	t.Helper()

	logs, snapshots, err := openRaftState(cfg, false)
	if err != nil {
		t.Fatalf("openRaftState() error = %v", err)
	}
	defer func() { _ = logs.Close() }()

	c := &crash{writesLeft: n}
	defer func() {
		if panicked := recover(); panicked != nil {
			if panicked != any(c) {
				panic(panicked)
			}
			cut = true
		}
	}()
	if _, err := rewrite(cfg, newStore(), crashingState{logs, c}, crashingSnapshots{snapshots, c}); err != nil {
		t.Fatalf("rewrite() error = %v", err)
	}

	return false
}

// Wherever it stops, the node must not be one the old members talk to with a configuration they do not know,
// and running the command again must finish the work.
func TestAnInterruptedRecoveryCanBeRepeated(t *testing.T) {
	t.Parallel()

	survivor := stoppedCluster(t, true)[2]
	oldID := storedID(t, survivor)

	writes := 0
	for ; ; writes++ {
		node := &testNode{id: survivor.id, raftAddr: survivor.raftAddr, dir: filepath.Join(t.TempDir(), "copy")}
		copyDir(t, node.dir, survivor.dir)
		if !rewriteUntil(t, node.config(), writes) {
			break
		}

		found, err := examine(node.config())
		if err != nil {
			t.Fatalf("examine() after %d writes error = %v", writes, err)
		}
		id := storedID(t, node)
		t.Logf("after %d writes: new id %t, members %s, %d entries in the log",
			writes, id != oldID, found.ids(), found.logged)
		if id == oldID && len(found.servers) != 3 {
			t.Errorf("after %d writes the node has the new configuration and the old id", writes)
		}

		node.mustRecover(t)
		node.start(t, true)
		waitForWrite(t, []*testNode{node}, "after", "x")
		if held := contents(t, node); len(held) != 41 {
			t.Errorf("after %d writes and a second try the node holds %d keys, want 41: %v",
				writes, len(held), slices.Sorted(maps.Keys(held)))
		}
		node.stop(t)
	}
	// The id, the snapshot begun and put in place, and the log.
	if writes != 4 {
		t.Errorf("a recovery writes %d times, want 4: is there a new step to interrupt?", writes)
	}
}
