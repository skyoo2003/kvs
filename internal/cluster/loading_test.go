package cluster

import (
	"errors"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

// mustAnswerOrRefuse reads until the node answers, or for as long as patience lasts, and reports whether it
// answered. An answer other than all of the keys is what this is here to catch.
func (n *testNode) mustAnswerOrRefuse(t *testing.T, last string, keys int, patience time.Duration) bool {
	t.Helper()

	for deadline := time.Now().Add(patience); time.Now().Before(deadline); time.Sleep(100 * time.Microsecond) {
		held, found := 0, false
		err := n.store.Read(func(tx *kvs.ReadTx) error {
			held = tx.Len()
			_, found = tx.Get(last)

			return nil
		})
		switch {
		case errors.Is(err, kvs.ErrLoading):
		case err != nil || !found || held < keys:
			t.Fatalf("%s read %d of %d keys, %s among them: %v, error = %v", n.id, held, keys, last, found, err)
		default:
			return true
		}
	}

	return false
}

func (n *testNode) mustEventuallyAnswer(t *testing.T) {
	t.Helper()

	eventually(t, n.id+" to answer reads", func() bool { return !n.store.Loading() })
}

// Without a leader nobody can say how much of the log was agreed on, so a node that is back alone must not
// answer from what it has, whether that is nothing or an old snapshot.
func TestARestartedNodeRefusesReadsWithoutAMajority(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 3)
	leader := waitForLeader(t, nodes)
	leader.putMany(t, "early-", 20)
	nodes[2].mustEventuallyHold(t, "early-19", "x")
	if err := nodes[2].node.raft.Snapshot().Error(); err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	leader.putMany(t, "late-", 20)
	for _, node := range nodes {
		node.mustEventuallyHold(t, "late-19", "x")
	}
	for _, node := range nodes {
		node.stop(t)
	}

	for _, node := range nodes[1:] {
		node.restart(t)
		if node.mustAnswerOrRefuse(t, "late-19", 40, 3*time.Second) {
			t.Fatalf("%s answered a read without a majority", node.id)
		}
		node.stop(t)
	}

	for _, node := range nodes[1:] {
		node.restart(t)
	}
	for _, node := range nodes[1:] {
		if !node.mustAnswerOrRefuse(t, "late-19", 40, 30*time.Second) {
			t.Fatalf("%s still refuses reads with a majority back", node.id)
		}
	}
}

// The node is behind twice over: its store starts empty, and its log ends before the leader's.
func TestARestartedNodeNeverMissesAKey(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 3)
	leader := waitForLeader(t, nodes)
	away := without(nodes, leader)[0]
	leader.putMany(t, "before-", 100)
	away.mustEventuallyHold(t, "before-99", "x")
	away.stop(t)
	// More than Raft sends in one message.
	var writers sync.WaitGroup
	for i := range 3 {
		writers.Go(func() { leader.putMany(t, "while-away-"+strconv.Itoa(i)+"-", maxBatch) })
	}
	writers.Wait()

	away.restart(t)
	if !away.mustAnswerOrRefuse(t, "while-away-2-63", 100+3*maxBatch, 30*time.Second) {
		t.Fatalf("%s never answered a read", away.id)
	}

	// Once open it stays open, also on a node that is cut off later.
	for _, node := range without(nodes, away) {
		node.stop(t)
	}
	eventually(t, "the last node to lose its leader", func() bool { return away.node.LeaderID() == "" })
	away.mustEventuallyHold(t, "before-99", "x")
}

// Nobody writes here, so nothing but the start itself can let the reads through.
func TestNodesWithoutDataBecomeReadable(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 1)
	nodes[0].mustEventuallyAnswer(t)
	nodes[0].stop(t)
	nodes[0].restart(t)
	nodes[0].mustEventuallyAnswer(t)

	for _, node := range startCluster(t, 3) {
		node.mustEventuallyAnswer(t)
	}
}

// A first node without its disk leads a cluster of its own, and answers for it, until the others are back.
func TestANodeTakenBackRefusesReadsAgain(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 3)
	waitForLeader(t, nodes).putMany(t, "real-", 20)
	first, others := nodes[0], nodes[1:]
	for _, node := range nodes {
		node.mustEventuallyHold(t, "real-19", "x")
		eventually(t, node.id+" to learn its cluster", func() bool { return node.node.ClusterID() != "" })
	}
	for _, node := range nodes {
		node.stop(t)
	}
	if err := os.RemoveAll(first.dir); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}
	first.start(t, true)
	first.mustEventuallyAnswer(t)

	for _, node := range others {
		node.restart(t)
	}
	eventually(t, "the emptied node to be taken back", func() bool { return first.node.ClusterID() != "" })
	if !first.mustAnswerOrRefuse(t, "real-19", 20, 30*time.Second) {
		t.Fatal("the emptied node never answered a read again")
	}
}

func TestLearnTakesOnlyACommitPointOfTheLeadersOwnTerm(t *testing.T) {
	t.Parallel()

	type sent = raft.AppendEntriesRequest
	own := []*raft.Log{{Index: 8, Term: 2}, {Index: 9, Term: 3}, {Index: 10, Term: 3}}
	for name, tt := range map[string]struct {
		requests []sent
		want     uint64
	}{
		"a leader that has committed nothing of its own": {
			requests: []sent{{Term: 3, PrevLogEntry: 7, PrevLogTerm: 2, Entries: own, LeaderCommitIndex: 8}},
		},
		"a leader that has": {
			requests: []sent{{Term: 3, PrevLogEntry: 7, PrevLogTerm: 2, Entries: own, LeaderCommitIndex: 9}},
			want:     9,
		},
		"a leader with nothing to send": {
			requests: []sent{{Term: 3, PrevLogEntry: 10, PrevLogTerm: 3, LeaderCommitIndex: 10}},
			want:     10,
		},
		"a leader far ahead of this node": {
			requests: []sent{
				{Term: 3, PrevLogEntry: 9, PrevLogTerm: 3, LeaderCommitIndex: 5000},
				{Term: 3, PrevLogEntry: 10, PrevLogTerm: 3, LeaderCommitIndex: 6000},
			},
			want: 5000,
		},
		"a leader under load, whose commit index trails what it sends": {
			requests: []sent{
				{Term: 3, PrevLogEntry: 9, PrevLogTerm: 3, LeaderCommitIndex: 8},
				{Term: 3, PrevLogEntry: 20, PrevLogTerm: 3, LeaderCommitIndex: 15},
			},
			want: 15,
		},
		"a next leader, which starts over": {
			requests: []sent{
				{Term: 3, PrevLogEntry: 9, PrevLogTerm: 3, LeaderCommitIndex: 8},
				{Term: 4, PrevLogEntry: 20, PrevLogTerm: 3, LeaderCommitIndex: 15},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			node := startCluster(t, 1)[0].node
			for i := range tt.requests {
				node.learn(&tt.requests[i])
			}
			if got := node.commitPoint.Load(); got != tt.want {
				t.Errorf("commit point = %d, want %d", got, tt.want)
			}
		})
	}
}
