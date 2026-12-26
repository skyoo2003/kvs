package cluster

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"

	"github.com/skyoo2003/kvs/internal/testport"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

// The milestone in one test: the leader goes away, nobody does anything, and writes come back.
func TestWritesResumeAfterLeaderDies(t *testing.T) {
	nodes := startCluster(t, 3)

	leader := waitForWrite(t, nodes, "greeting", "hello")

	// Everyone has it, not just the node that took it.
	for _, node := range nodes {
		node.mustEventuallyHold(t, "greeting", "hello")
	}

	leader.stop(t)
	survivors := without(nodes, leader)

	// Nobody intervenes here. That is the point. The clock runs from the leader going away to a
	// write being accepted again, because that gap is the one a client feels, and the number the
	// documentation quotes has to come from somewhere.
	start := time.Now()
	next := waitForWrite(t, survivors, "after", "failover")
	t.Logf("writes resumed at %s after %s", next.id, time.Since(start).Round(time.Millisecond))

	// The write from before the failover is still there.
	if got, err := next.store.Get("greeting"); err != nil || got != "hello" {
		t.Fatalf("Get() after failover = %v, %v, want %v, nil", got, err, "hello")
	}

	for _, node := range survivors {
		node.mustEventuallyHold(t, "after", "failover")
	}
}

func TestOnlyTheLeaderTakesWrites(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitForLeader(t, nodes)

	for _, node := range without(nodes, leader) {
		// A follower only learns who leads when the leader first contacts it, which can be after
		// the cluster has admitted it.
		eventually(t, node.id+" to learn who leads", func() bool {
			return node.node.LeaderID() == leader.id
		})

		err := node.store.Put("greeting", "hello")
		if !errors.Is(err, kvs.ErrNotLeader) {
			t.Fatalf("Put() on a follower error = %v, want %v", err, kvs.ErrNotLeader)
		}

		var notLeader *kvs.NotLeaderError
		if !errors.As(err, &notLeader) || notLeader.Leader != leader.id {
			t.Fatalf("follower pointed at %v, want %s", notLeader, leader.id)
		}

		// Reads are fine on any node that has caught up.
		eventually(t, node.id+" to answer reads", func() bool { return !node.store.Loading() })
		if _, err := node.store.Get("greeting"); !errors.Is(err, kvs.ErrKeyNotFound) {
			t.Fatalf("Get() on a follower error = %v, want %v", err, kvs.ErrKeyNotFound)
		}
	}
}

// A node that was away has to come back knowing what it missed.
func TestRestartedNodeCatchesUp(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitForLeader(t, nodes)

	away := without(nodes, leader)[0]
	away.stop(t)

	waitForWrite(t, without(nodes, away), "while-away", "written")

	away.restart(t)
	away.mustEventuallyHold(t, "while-away", "written")
}

// What Snapshot writes, Restore has to read: a node that joins late is rebuilt from exactly
// these bytes.
func TestFSMSnapshotRoundTrip(t *testing.T) {
	source := newStore()
	if err := source.Put("greeting", "hello"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	snap, err := (&fsm{store: source}).Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}

	sink := &memorySink{}
	if err := snap.Persist(sink); err != nil {
		t.Fatalf("Persist() error = %v", err)
	}
	snap.Release()

	target := newStore()
	if err := (&fsm{store: target}).Restore(io.NopCloser(sink)); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}

	if got, err := target.Get("greeting"); err != nil || got != "hello" {
		t.Fatalf("Get() after restore = %v, %v, want %v, nil", got, err, "hello")
	}
	if got, want := target.Revision(), source.Revision(); got != want {
		t.Fatalf("Revision() after restore = %d, want %d", got, want)
	}
}

// Every node numbers a write the same way, because the number is the Raft entry that carried it.
func TestClusterRevisionsAgree(t *testing.T) {
	nodes := startCluster(t, 3)

	var revs [2]int64
	for i := range revs {
		eventually(t, "a write to be accepted", func() bool {
			return slices.ContainsFunc(nodes, func(n *testNode) bool {
				rev, err := n.store.WriteRevision(func(tx *kvs.Tx) error {
					tx.Set("greeting", kvs.Entry{Value: "hello " + strconv.Itoa(i)})

					return nil
				})
				revs[i] = rev

				return err == nil
			})
		})
	}
	if revs[0] <= 0 || revs[1] <= revs[0] {
		t.Fatalf("revisions = %v, want positive and increasing", revs)
	}

	for _, node := range nodes {
		eventually(t, node.id+" to reach revision "+strconv.FormatInt(revs[1], 10), func() bool {
			var mod int64
			_ = node.store.Read(func(tx *kvs.ReadTx) error {
				entry, _ := tx.Get("greeting")
				mod = entry.ModRevision

				return nil
			})

			return node.store.Revision() == revs[1] && mod == revs[1]
		})
	}
}

// A cluster of one is still a cluster, and is what the first node of a new deployment is until
// the others arrive.
func TestSingleNodeClusterTakesWrites(t *testing.T) {
	nodes := startCluster(t, 1)
	leader := waitForWrite(t, nodes, "greeting", "hello")
	if got, err := leader.store.Get("greeting"); err != nil || got != "hello" {
		t.Fatalf("Get() = %v, %v, want %v, nil", got, err, "hello")
	}
}

// Working out a write and agreeing on it are one step per leader, or two writers would both build on
// the same value and one of the increments would vanish.
func TestConcurrentWritesAllCount(t *testing.T) {
	t.Parallel()

	node := startCluster(t, 1)[0]
	waitForLeader(t, []*testNode{node})

	const writers, each = 8, 10
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range each {
				if err := node.store.Write(increment); err != nil {
					t.Errorf("Write() error = %v", err)
				}
			}
		})
	}
	wg.Wait()

	if got, want := counter(t, node), writers*each; got != want {
		t.Fatalf("counter after %d acknowledged increments = %d, want %d", want, got, want)
	}
}

// A node leads as soon as it wins the election, which is before its store holds what the log does.
// A write worked out in that gap must still build on everything acknowledged earlier.
func TestFirstWriteAfterRestartKeepsEarlierWrites(t *testing.T) {
	t.Parallel()

	node := startCluster(t, 1)[0]
	waitForLeader(t, []*testNode{node})

	const before = 20
	for range before {
		if err := node.store.Write(increment); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
	}

	node.stop(t)
	node.restart(t)

	// No pause between attempts: the gap closes within milliseconds of the election.
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := node.store.Write(increment)
		if err == nil {
			break
		}
		if !errors.Is(err, kvs.ErrNotLeader) || time.Now().After(deadline) {
			t.Fatalf("Write() after restart error = %v", err)
		}
	}

	if got, want := counter(t, node), before+1; got != want {
		t.Fatalf("counter after %d acknowledged increments = %d, want %d", want, got, want)
	}
}

// A leader that loses its majority mid-write cannot say the write was refused, because it may still
// land. Here it does: the entry is in the longest log, so its holder wins the next election.
func TestWriteCutOffMidwayIsNotReportedAsRefused(t *testing.T) {
	t.Parallel()
	undisturbed(t, writeCutOffMidway)
}

func writeCutOffMidway(t *testing.T) bool {
	t.Helper()

	nodes := startCluster(t, 3)
	leader := waitForWrite(t, nodes, "before", "x")

	followers := without(nodes, leader)
	for _, node := range followers {
		node.mustEventuallyHold(t, "before", "x")
		node.stop(t)
	}

	err := leader.store.Write(increment)
	if errors.Is(err, kvs.ErrNotLeader) {
		t.Logf("Write() without a majority error = %v, want %v", err, ErrOutcomeUnknown)

		return false
	}
	if !errors.Is(err, ErrOutcomeUnknown) {
		t.Fatalf("Write() without a majority error = %v, want %v", err, ErrOutcomeUnknown)
	}

	followers[0].restart(t)
	waitForWrite(t, []*testNode{leader, followers[0]}, "after", "x")
	followers[0].mustEventuallyHold(t, "after", "x")

	if got := counter(t, followers[0]); got != 1 {
		t.Fatalf("counter once the majority is back = %d, want 1", got)
	}

	return true
}

// A write worked out in one term must not land in a later one, because another leader may have
// taken writes in between. Here the leadership leaves and comes back while the write is being worked
// out, so the node is the leader again by the time it proposes the result.
func TestWriteStalledAcrossTwoElectionsUndoesNothing(t *testing.T) {
	t.Parallel()
	undisturbed(t, writeStalledAcrossTwoElections)
}

func writeStalledAcrossTwoElections(t *testing.T) bool {
	t.Helper()

	nodes := startCluster(t, 3)
	first := waitForLeader(t, nodes)
	second := without(nodes, first)[0]
	if !accepted(t, first.store.Write(increment)) {
		return false
	}
	second.mustEventuallyHold(t, "counter", "1")

	asPlanned := false
	err := first.store.Write(func(tx *kvs.Tx) error {
		if err := increment(tx); err != nil {
			return err
		}

		asPlanned = handOver(t, first, second) && accepted(t, second.store.Write(increment)) && handOver(t, second, first)

		return nil
	})
	if !asPlanned || errors.Is(err, ErrOutcomeUnknown) {
		return false
	}

	acknowledged := 2
	switch {
	case err == nil:
		acknowledged++
	case !errors.Is(err, kvs.ErrNotLeader):
		t.Fatalf("stalled Write() error = %v, want nil or %v", err, kvs.ErrNotLeader)
	}

	// Every node has to agree, so each one is asked once it holds a later write.
	waitForWrite(t, nodes, "after", "x")
	for _, node := range nodes {
		node.mustEventuallyHold(t, "after", "x")
		if got := counter(t, node); got != acknowledged {
			t.Errorf("counter on %s after %d acknowledged increments = %d", node.id, acknowledged, got)
		}
	}

	return true
}

// Writes that arrive together are agreed on together, and each still counts, builds on the one before
// it, and gets a revision of its own.
func TestBatchedWritesBuildOnEachOther(t *testing.T) {
	t.Parallel()

	node := startCluster(t, 1)[0]
	waitForLeader(t, []*testNode{node})

	refusal := errors.New("no")
	const writes = maxBatch + 10
	fns := make([]func(tx *kvs.Tx) error, writes)
	for i := range fns {
		fns[i] = increment
	}
	fns[3] = func(tx *kvs.Tx) error { return errors.Join(increment(tx), refusal) }
	fns[4] = func(tx *kvs.Tx) error { panic("bad command") }

	results, err := writeTogether(t, node, fns...)
	if err != nil {
		t.Fatalf("Write() ahead of the batch error = %v", err)
	}
	last := int64(0)
	for i, result := range results {
		switch i {
		case 3:
			if !errors.Is(result.err, refusal) {
				t.Errorf("write %d error = %v, want %v", i, result.err, refusal)
			}
		case 4:
			if text, _ := result.panicked.(string); !strings.Contains(text, "bad command") {
				t.Errorf("write %d panicked with %v, want its own panic back", i, result.panicked)
			}
		default:
			if result.err != nil || result.panicked != nil || result.rev <= last {
				t.Errorf("write %d = revision %d, %v, %v, want one past %d", i, result.rev, result.err, result.panicked, last)
			}
			last = result.rev
		}
	}
	if got, want := counter(t, node), writes-2; got != want {
		t.Fatalf("counter = %d, want %d", got, want)
	}
}

// An optimistic transaction has to notice a write it was batched behind, though that write has not been
// applied when the batch is worked out.
func TestABatchDoesNotHideAConflictFromAWatch(t *testing.T) {
	t.Parallel()

	node := startCluster(t, 1)[0]
	waitForLeader(t, []*testNode{node})
	watch := node.store.Watch("counter")
	defer watch.Close()

	conflicted := false
	results, err := writeTogether(t, node, increment, func(tx *kvs.Tx) error {
		if conflicted = watch.Conflicted(); !conflicted {
			tx.Set("counter", kvs.Entry{Value: "overwritten"})
		}

		return nil
	})
	if err != nil {
		t.Fatalf("Write() ahead of the batch error = %v", err)
	}
	for i, result := range results {
		if result.err != nil {
			t.Fatalf("write %d error = %v", i, result.err)
		}
	}
	if !conflicted {
		t.Fatal("Conflicted() = false after an earlier write in the batch changed the key, want true")
	}
	if got := counter(t, node); got != 1 {
		t.Fatalf("counter = %d, want 1", got)
	}
}

// The leadership leaves and comes back while a batch is being worked out. All of it builds on a store
// another leader has since moved past, so none of it may land.
func TestABatchStalledAcrossTwoElectionsUndoesNothing(t *testing.T) {
	t.Parallel()
	undisturbed(t, batchStalledAcrossTwoElections)
}

func batchStalledAcrossTwoElections(t *testing.T) bool {
	t.Helper()

	nodes := startCluster(t, 3)
	first := waitForLeader(t, nodes)
	second := without(nodes, first)[0]
	if !accepted(t, first.store.Write(increment)) {
		return false
	}
	second.mustEventuallyHold(t, "counter", "1")

	asPlanned := false
	batch := []func(tx *kvs.Tx) error{increment, func(tx *kvs.Tx) error {
		asPlanned = handOver(t, first, second) && accepted(t, second.store.Write(increment)) && handOver(t, second, first)

		return increment(tx)
	}, increment}
	results, err := writeTogether(t, first, batch...)
	if !accepted(t, err) || !asPlanned {
		return false
	}

	acknowledged := 2
	for i, result := range results {
		switch {
		case errors.Is(result.err, ErrOutcomeUnknown):
			return false
		case result.err == nil:
			acknowledged++
		case !errors.Is(result.err, kvs.ErrNotLeader):
			t.Errorf("write %d error = %v, want nil or %v", i, result.err, kvs.ErrNotLeader)
		}
	}
	waitForWrite(t, nodes, "after", "x")
	for _, node := range nodes {
		node.mustEventuallyHold(t, "after", "x")
		if got := counter(t, node); got != acknowledged {
			t.Errorf("counter on %s after %d acknowledged increments = %d", node.id, acknowledged, got)
		}
	}

	return true
}

// A write that changes nothing still answers from what the writes before it did. If those did not
// land, its answer is about something that may never have happened.
func TestAnAnswerDoesNotOutliveTheBatchItBuiltOn(t *testing.T) {
	t.Parallel()
	undisturbed(t, answerFromALostWrite)
}

func answerFromALostWrite(t *testing.T) bool {
	t.Helper()

	nodes := startCluster(t, 3)
	leader := waitForWrite(t, nodes, "before", "x")

	saw := false
	look := func(tx *kvs.Tx) error {
		_, saw = tx.Get("counter")

		return nil
	}
	results, err := writeTogether(t, leader, func(tx *kvs.Tx) error {
		for _, node := range without(nodes, leader) {
			node.stop(t)
		}

		return increment(tx)
	}, look)
	if !accepted(t, err) {
		return false
	}
	if errors.Is(results[0].err, kvs.ErrNotLeader) {
		t.Logf("Write() without a majority error = %v, want %v", results[0].err, ErrOutcomeUnknown)

		return false
	}

	if !errors.Is(results[0].err, ErrOutcomeUnknown) {
		t.Errorf("Write() without a majority error = %v, want %v", results[0].err, ErrOutcomeUnknown)
	}
	if !saw || !errors.Is(results[1].err, kvs.ErrNotLeader) {
		t.Errorf("a look at the lost write = %v, %v, want true, %v", saw, results[1].err, kvs.ErrNotLeader)
	}

	return true
}

// The documented size is accepted, a larger one is refused, and either way the cluster takes the next write.
func TestAWriteOverTheLimitIsRefusedByItself(t *testing.T) {
	t.Parallel()

	leader := waitForLeader(t, startCluster(t, 1))
	for _, tt := range []struct {
		size int
		want error
	}{
		{8 << 20, nil},
		{9 << 20, ErrWriteTooLarge},
	} {
		err := leader.store.Put("big", strings.Repeat("x", tt.size))
		if !errors.Is(err, tt.want) || errors.Is(err, kvs.ErrNotLeader) {
			t.Errorf("Put() of %d bytes error = %v, want %v", tt.size, err, tt.want)
		}
		if err := leader.store.Put("small", "x"); err != nil {
			t.Errorf("Put() after one of %d bytes error = %v", tt.size, err)
		}
	}
}

func TestSizeCheckMeasuresTheEntry(t *testing.T) {
	for size := maxEntry/4*3 - 12; size < maxEntry/4*3; size++ {
		lines := [][]byte{make([]byte, size), {}, []byte("x")}
		entry, err := json.Marshal(lines)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		_, err = sizeCheck()(lines)
		if got, want := err != nil, len(entry) > maxEntry; got != want {
			t.Errorf("sizeCheck() refuses an entry of %d bytes = %v, want %v", len(entry), got, want)
		}
	}
}

// The leader cannot write 64 large entries to its disk in good time, so they do not go in one batch.
func TestLargeWritesEndTheirBatch(t *testing.T) {
	lines, check := [][]byte{make([]byte, maxEntry/2)}, sizeCheck()
	for i := 1; i <= 6; i++ {
		// Base64 makes each two thirds of maxEntry.
		if last, err := check(lines); last != (i == 6) || err != nil {
			t.Errorf("write %d: sizeCheck() = %v, %v", i, last, err)
		}
	}
}

// A follower cannot take in 64 large entries before the leader gives up on it, so it gets a few at a time.
func TestAMessageHoldsAFewLargeEntries(t *testing.T) {
	entry := func(size int) *raft.Log { return &raft.Log{Data: make([]byte, size)} }
	for name, tt := range map[string]struct {
		entries []*raft.Log
		want    int
	}{
		"none":              {nil, 0},
		"small":             {slices.Repeat([]*raft.Log{entry(100)}, 64), 64},
		"up to the limit":   {slices.Repeat([]*raft.Log{entry(maxEntry)}, 64), 4},
		"one from long ago": {[]*raft.Log{entry(maxMessage + 1), entry(1)}, 1},
	} {
		request := &raft.AppendEntriesRequest{Entries: tt.entries}
		shorten(request)
		if len(request.Entries) != tt.want {
			t.Errorf("%s: %d entries left, want %d", name, len(request.Entries), tt.want)
		}
	}
}

// The write after a refused one must not be worked out from a value that never lands.
func TestAWriteOverTheLimitIsNotSeenByTheRestOfItsBatch(t *testing.T) {
	t.Parallel()

	node := startCluster(t, 1)[0]
	waitForWrite(t, []*testNode{node}, "greeting", "old")

	results, err := writeTogether(t, node, func(tx *kvs.Tx) error {
		tx.Set("greeting", kvs.Entry{Value: strings.Repeat("x", maxEntry)})

		return nil
	}, func(tx *kvs.Tx) error {
		entry, _ := tx.Get("greeting")
		tx.Set("copy", kvs.Entry{Value: entry.Value})

		return nil
	})
	if err != nil {
		t.Fatalf("Write() ahead of the batch error = %v", err)
	}
	if !errors.Is(results[0].err, ErrWriteTooLarge) || results[1].err != nil {
		t.Fatalf("batch errors = %v, %v, want %v, nil", results[0].err, results[1].err, ErrWriteTooLarge)
	}
	for _, key := range []string{"greeting", "copy"} {
		if got, err := node.store.Get(key); err != nil || got != "old" {
			t.Errorf("Get(%s) = %.10v, %v, want old, nil", key, got, err)
		}
	}
}

// Logs from before the limit hold larger entries. They still apply, and what they stored can be deleted.
func TestAnEntryFromBeforeTheLimitIsAppliedAndCanBeDeleted(t *testing.T) {
	t.Parallel()

	node := startCluster(t, 1)[0]
	waitForLeader(t, []*testNode{node})
	value := strings.Repeat("x", 9<<20)
	lines, err := newStore().Speculate(func(tx *kvs.Tx) error {
		tx.Set("big", kvs.Entry{Value: value})

		return nil
	})
	if err != nil {
		t.Fatalf("Speculate() error = %v", err)
	}
	payload, err := json.Marshal(lines)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	if err := node.node.raft.ApplyLog(raft.Log{Data: payload}, 0).Error(); err != nil {
		t.Fatalf("ApplyLog() error = %v", err)
	}

	node.stop(t)
	node.restart(t)
	waitForLeader(t, []*testNode{node})
	node.mustEventuallyHold(t, "big", value)

	if err := node.store.Put("big", value+"x"); !errors.Is(err, ErrWriteTooLarge) {
		t.Errorf("Put() error = %v, want %v", err, ErrWriteTooLarge)
	}
	if err := node.store.Delete("big"); err != nil {
		t.Errorf("Delete() error = %v", err)
	}
	node.mustNotHold(t, "big")
}

// Raft never answers an entry that is still in its queue when it stops, so a node has to be done with
// its writes before it stops Raft, or whoever sent them waits forever.
func TestCloseLeavesNoWriteWaiting(t *testing.T) {
	t.Parallel()

	for range 5 {
		node := startCluster(t, 1)[0]
		waitForLeader(t, []*testNode{node})

		var writers sync.WaitGroup
		var landed atomic.Int64
		for range 100 {
			writers.Go(func() {
				for {
					if _, err := node.node.Write(increment); err != nil {
						return
					}
					landed.Add(1)
				}
			})
		}
		eventually(t, "writes to land", func() bool { return landed.Load() > 0 })
		node.stop(t)

		returned := make(chan struct{})
		go func() { writers.Wait(); close(returned) }()
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
			t.Fatal("a write is still waiting 10s after the node closed")
		}
	}
}

type writeResult struct {
	rev      int64
	err      error
	panicked any
}

// writeTogether gets fns into the node's queue in this order before any of them is worked out, by
// keeping the node busy with another write until they are all there. The error is that write's.
func writeTogether(t *testing.T, node *testNode, fns ...func(tx *kvs.Tx) error) ([]writeResult, error) {
	t.Helper()

	queued := func() int {
		node.node.queueMu.Lock()
		defer node.node.queueMu.Unlock()

		return len(node.node.queue)
	}

	var wg sync.WaitGroup
	busy, release, ahead := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		ahead <- node.store.Write(func(*kvs.Tx) error {
			close(busy)
			<-release

			return nil
		})
	}()
	select {
	case <-busy:
	case err := <-ahead: // Refused before it ran, as when the node has just lost the leadership.
		return nil, err
	}

	results := make([]writeResult, len(fns))
	for i, fn := range fns {
		before := queued()
		wg.Go(func() {
			defer func() { results[i].panicked = recover() }()
			results[i].rev, results[i].err = node.node.Write(fn)
		})
		for queued() == before {
			time.Sleep(100 * time.Microsecond)
		}
	}
	close(release)
	wg.Wait()

	return results, <-ahead
}

// undisturbed runs a scenario about one leader, on a new cluster each time, until it reports that no election
// came in its way. A busy machine causes those. A scenario reports only refused writes that way, and fails on
// wrong data at once.
func undisturbed(t *testing.T, scenario func(t *testing.T) bool) {
	t.Helper()

	for range 5 {
		if scenario(t) {
			return
		}
	}
	t.Fatal("an election came in the way 5 times in a row")
}

// accepted reports whether a write got through, and fails the test if anything but an election stopped it.
func accepted(t *testing.T, err error) bool {
	t.Helper()

	if err != nil && !errors.Is(err, kvs.ErrNotLeader) && !errors.Is(err, ErrOutcomeUnknown) {
		t.Errorf("Write() error = %v", err)
	}
	if err != nil {
		t.Logf("an election stopped a write: %v", err)
	}

	return err == nil
}

// A log written before entries carried a term has to replay in full after an upgrade.
func TestEntryWithoutATermIsApplied(t *testing.T) {
	source, target := newStore(), newStore()
	lines, err := source.Speculate(func(tx *kvs.Tx) error {
		tx.Set("greeting", kvs.Entry{Value: "hello"})

		return nil
	})
	if err != nil {
		t.Fatalf("Speculate() error = %v", err)
	}
	payload, err := json.Marshal(lines)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	if got := (&fsm{store: target}).Apply(&raft.Log{Index: 7, Term: 3, Data: payload}); got != int64(7) {
		t.Fatalf("Apply() = %v, want revision 7", got)
	}
	if got, err := target.Get("greeting"); err != nil || got != "hello" {
		t.Fatalf("Get() = %v, %v, want hello, nil", got, err)
	}
}

// An entry only some nodes can apply, such as one from a newer version, must not be passed over by the rest.
func TestAnEntryThatCannotBeAppliedStopsTheNode(t *testing.T) {
	payload, err := json.Marshal([][]byte{[]byte(`{"op":"from-the-future","key":"greeting"}`)})
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	defer func() {
		if recover() == nil {
			t.Error("Apply() returned, want a panic")
		}
	}()
	(&fsm{store: newStore()}).Apply(&raft.Log{Index: 7, Term: 3, Data: payload})
}

// handOver moves the leadership from one node to another, waits until it has arrived, and reports whether it has.
func handOver(t *testing.T, from, to *testNode) bool {
	t.Helper()

	err := from.node.raft.LeadershipTransferToServer(raft.ServerID(to.id), raft.ServerAddress(to.raftAddr)).Error()
	if err != nil {
		t.Logf("LeadershipTransferToServer(%s) error = %v", to.id, err)

		return false
	}
	for deadline := time.Now().Add(10 * time.Second); !to.node.IsLeader(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Logf("%s never became the leader", to.id)

			return false
		}
	}

	return true
}

// increment is a write that depends on what is already there, which a plain Put does not.
func increment(tx *kvs.Tx) error {
	n := 0
	if entry, ok := tx.Get("counter"); ok {
		var err error
		if n, err = strconv.Atoi(entry.Value.(string)); err != nil {
			return err
		}
	}
	tx.Set("counter", kvs.Entry{Value: strconv.Itoa(n + 1)})

	return nil
}

func counter(t *testing.T, node *testNode) int {
	t.Helper()

	value, err := node.store.Get("counter")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	n, err := strconv.Atoi(value.(string))
	if err != nil {
		t.Fatalf("counter = %v, want a number", value)
	}

	return n
}

// testNode is one member, kept alongside what a test needs to stop it and start it again.
type testNode struct {
	id       string
	raftAddr string
	dir      string
	store    *kvs.Store
	node     *Node
	stopped  bool
}

func newStore() *kvs.Store {
	store := kvs.NewStore()
	store.SetCodec(kvs.StringCodec{})

	return store
}

func startCluster(t testing.TB, size int) []*testNode {
	t.Helper()

	nodes := make([]*testNode, 0, size)
	for i := range size {
		node := &testNode{
			id:       "node-" + strconv.Itoa(i),
			raftAddr: testport.Addr(t),
			dir:      filepath.Join(t.TempDir(), "node-"+strconv.Itoa(i)),
		}
		node.start(t, i == 0)
		nodes = append(nodes, node)
	}

	// Only the leader can admit anyone, so the first node has to win its election first.
	if size > 1 {
		waitForLeader(t, nodes[:1])
		for _, node := range nodes[1:] {
			waitForJoin(t, nodes, node)
		}
		waitForMembers(t, nodes, size)
	}

	return nodes
}

func (n *testNode) start(t testing.TB, bootstrap bool) {
	t.Helper()

	n.store = newStore()

	node, err := Start(Config{
		NodeID:    n.id,
		RaftAddr:  n.raftAddr,
		DataDir:   n.dir,
		Bootstrap: bootstrap,
		LogOutput: io.Discard,
	}, n.store)
	if err != nil {
		t.Fatalf("Start(%s) error = %v", n.id, err)
	}

	n.node, n.stopped = node, false
	t.Cleanup(func() {
		if !n.stopped {
			_ = n.node.Close()
		}
	})
}

func (n *testNode) stop(t testing.TB) {
	t.Helper()

	if err := n.node.Close(); err != nil {
		t.Fatalf("Close(%s) error = %v", n.id, err)
	}
	n.stopped = true
}

// restart brings the node back on the same address with the same log, which is what a process
// that was killed and started again looks like to the rest of the cluster.
func (n *testNode) restart(t testing.TB) {
	t.Helper()

	n.start(t, false)
}

func (n *testNode) mustEventuallyHold(t testing.TB, key, want string) {
	t.Helper()

	eventually(t, n.id+" to hold "+key, func() bool {
		got, err := n.store.Get(key)

		return err == nil && got == want
	})
}

func (n *testNode) mustNotHold(t testing.TB, key string) {
	t.Helper()

	if _, err := n.store.Get(key); !errors.Is(err, kvs.ErrKeyNotFound) {
		t.Errorf("%s Get(%q) error = %v, want %v", n.id, key, err, kvs.ErrKeyNotFound)
	}
}

// putMany acknowledges count writes, on whichever node leads by then: a leader steps down when the machine
// is too busy to let it hear from the others for half a second.
func putMany(t testing.TB, nodes []*testNode, prefix string, count int) {
	t.Helper()

	for i := range count {
		waitForWrite(t, nodes, prefix+strconv.Itoa(i), "x")
	}
}

// waitForMembers waits until each of nodes knows of count members. One that has not heard of a member refuses
// it its vote, so stopping another before that could leave no majority.
func waitForMembers(t testing.TB, nodes []*testNode, count int) {
	t.Helper()

	for _, node := range nodes {
		eventually(t, node.id+" to know of "+strconv.Itoa(count)+" members", func() bool {
			return len(node.node.Status().Members) == count
		})
	}
}

// waitForLeave has whichever of nodes leads take gone out, and leaves nodes as the only members.
func waitForLeave(t testing.TB, nodes []*testNode, gone *testNode) {
	t.Helper()

	eventually(t, gone.id+" to be taken out", func() bool {
		for _, node := range nodes {
			_ = node.node.Leave(gone.id) // Only the leader does it, and only the first time.
		}

		return !slices.ContainsFunc(nodes, func(n *testNode) bool {
			return len(n.node.Status().Members) != len(nodes)
		})
	})
}

// waitForJoin has whichever of nodes leads let node in. Asking again is harmless if it already is.
func waitForJoin(t testing.TB, nodes []*testNode, node *testNode) {
	t.Helper()

	eventually(t, node.id+" to be let in", func() bool {
		return slices.ContainsFunc(nodes, func(n *testNode) bool {
			return n.node.Join(node.id, node.raftAddr, node.node.ClusterID()) == nil
		})
	})
}

// What an operator needs when a node is gone: who the members are, and how far each has come.
func TestStatusShowsMembersAndALaggingNode(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitForLeader(t, nodes)
	follower := without(nodes, leader)[0]

	follower.stop(t)
	putMany(t, without(nodes, follower), "k", 5)
	status := leader.node.Status()
	for _, n := range nodes {
		if !slices.Contains(status.Members, Member{ID: n.id, RaftAddr: n.raftAddr}) {
			t.Errorf("Members = %v, want %s at %s among them", status.Members, n.id, n.raftAddr)
		}
	}

	follower.restart(t)
	if got := follower.node.Status(); got.Applied >= status.Commit || !got.LastContact.IsZero() {
		t.Errorf("Status() just after the start = %+v, want it behind %d and without contact", got, status.Commit)
	}
	eventually(t, follower.id+" to catch up", func() bool {
		got := follower.node.Status()

		return got.Commit >= status.Commit && got.Applied >= status.Commit && !got.LastContact.IsZero()
	})
}

func waitForLeader(t testing.TB, nodes []*testNode) *testNode {
	t.Helper()

	var leader *testNode
	eventually(t, "a leader to be elected", func() bool {
		for _, node := range nodes {
			if node.node.IsLeader() {
				leader = node

				return true
			}
		}

		return false
	})

	return leader
}

// waitForWrite offers the write to every node until one takes it, and reports which did. It is
// what a client retrying a rejected write does, so timing it measures the outage a client sees
// rather than the moment the cluster privately agreed on a leader.
func waitForWrite(t testing.TB, nodes []*testNode, key, value string) *testNode {
	t.Helper()

	var taken *testNode
	eventually(t, "a write to be accepted again", func() bool {
		for _, node := range nodes {
			if err := node.store.Put(key, value); err == nil {
				taken = node

				return true
			}
		}

		return false
	})

	return taken
}

func without(nodes []*testNode, excluded *testNode) []*testNode {
	rest := make([]*testNode, 0, len(nodes)-1)
	for _, node := range nodes {
		if node != excluded {
			rest = append(rest, node)
		}
	}

	return rest
}

// eventually waits for consensus to settle. Elections take as long as they take, so polling is
// the only honest way to wait for one.
func eventually(t testing.TB, what string, check func() bool) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %s", what)
}

// memorySink stands in for Raft's snapshot sink so the round trip can be checked without a
// cluster.
type memorySink struct {
	data []byte
	read int
}

func (s *memorySink) Write(p []byte) (int, error) {
	s.data = append(s.data, p...)

	return len(p), nil
}

func (s *memorySink) Read(p []byte) (int, error) {
	if s.read >= len(s.data) {
		return 0, io.EOF
	}
	n := copy(p, s.data[s.read:])
	s.read += n

	return n, nil
}

func (s *memorySink) Close() error  { return nil }
func (s *memorySink) ID() string    { return "memory" }
func (s *memorySink) Cancel() error { return nil }

// A second node under a taken id would replace the first in the membership, and neither would say so.
func TestJoinRefusesATakenIDAtAnotherAddress(t *testing.T) {
	nodes := startCluster(t, 2)
	leader := waitForLeader(t, nodes)

	for _, node := range nodes {
		if err := leader.node.Join(node.id, testport.Addr(t), ""); err == nil {
			t.Errorf("Join(%s) at another address error = nil, want a refusal", node.id)
		}
		waitForJoin(t, nodes, node)
	}

	// The first node is recorded by IP, so a name for that IP is the same address.
	_, port, _ := net.SplitHostPort(nodes[0].raftAddr)
	waitForJoin(t, nodes, &testNode{id: nodes[0].id, raftAddr: "localhost:" + port, node: nodes[0].node})

	waitForWrite(t, nodes, "after", "refusal")
	nodes[1].mustEventuallyHold(t, "after", "refusal")
}

// Replacing a dead node has to bring the majority back down with it, or the cluster stops at the next
// failure with half of its nodes still running.
func TestLeaveStopsCountingADeadNode(t *testing.T) {
	nodes := startCluster(t, 3)
	leader := waitForLeader(t, nodes)
	others := without(nodes, leader)

	others[0].stop(t)
	left := []*testNode{leader, others[1]}
	waitForLeave(t, left, others[0])

	replacement := &testNode{id: "node-3", raftAddr: testport.Addr(t), dir: filepath.Join(t.TempDir(), "node-3")}
	replacement.start(t, false)
	waitForJoin(t, left, replacement)
	waitForMembers(t, append(left, replacement), 3)

	others[1].stop(t)
	waitForWrite(t, []*testNode{leader, replacement}, "after", "second failure")
}

// The first node has no --join in its command, so when it comes back without its disk it starts a cluster
// of its own on the address the others know. Neither side may take the other for its own.
func TestANodeThatLostItsDiskDoesNotSplitTheCluster(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 3)
	putMany(t, nodes, "real-", 20)
	for _, node := range nodes {
		node.mustEventuallyHold(t, "real-19", "x")
		eventually(t, node.id+" to learn its cluster", func() bool { return node.node.ClusterID() != "" })
	}
	for _, node := range nodes {
		node.stop(t)
	}

	first, others := nodes[0], nodes[1:]
	if err := os.RemoveAll(first.dir); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}
	first.start(t, true)
	waitForLeader(t, nodes[:1])
	// More than the others have, so that their history looks like the start of this one.
	putMany(t, nodes[:1], "rogue-", 40)

	for _, node := range others {
		node.restart(t)
		if err := first.node.Join(node.id, node.raftAddr, node.node.ClusterID()); err == nil {
			t.Errorf("Join(%s) into the new cluster error = nil, want a refusal", node.id)
		}
	}

	// The two are a majority of the real cluster, and go on without the first.
	waitForWrite(t, others, "after", "x")
	putMany(t, others, "later-", 40)
	for _, node := range others {
		node.mustEventuallyHold(t, "later-39", "x")
		node.mustEventuallyHold(t, "real-19", "x")
		node.mustNotHold(t, "rogue-0")
	}
	// Long enough for the leader above to have sent the first node several messages.
	time.Sleep(time.Second)
	first.mustNotHold(t, "after")
	first.mustNotHold(t, "later-39")
	first.mustEventuallyHold(t, "rogue-39", "x")

	// The way back that the log and the documentation name.
	first.stop(t)
	if err := os.RemoveAll(first.dir); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}
	waitForLeave(t, others, first)
	first.start(t, false)
	waitForJoin(t, others, first)
	first.mustEventuallyHold(t, "real-19", "x")
	first.mustEventuallyHold(t, "later-39", "x")
}

// While the others are up, an emptied first node has written nothing of its own yet and is taken back.
func TestANodeThatLostItsDiskIsTakenBackByARunningCluster(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 3)
	waitForWrite(t, nodes, "real", "x")
	first, others := nodes[0], nodes[1:]
	first.stop(t)
	taker := waitForWrite(t, others, "while-away", "x")
	if err := os.RemoveAll(first.dir); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}
	first.start(t, true)

	first.mustEventuallyHold(t, "real", "x")
	first.mustEventuallyHold(t, "while-away", "x")
	if got, want := first.node.ClusterID(), taker.node.ClusterID(); got != want {
		t.Errorf("ClusterID() = %q, want %q", got, want)
	}
}

// The running cluster may reach the emptied node after it found its disk empty and before it bootstraps.
func TestANodeTakenBackBeforeItBootstrapsStaysInItsCluster(t *testing.T) {
	t.Parallel()

	nodes := startCluster(t, 2)
	leader, taken := waitForLeader(t, nodes), nodes[1]
	cfg := Config{NodeID: taken.id, Bootstrap: true}
	// The empty stores are what the node saw when it looked.
	err := taken.node.bootstrapIfAsked(cfg, raft.ServerID(taken.id), raft.NewInmemStore(), raft.NewInmemSnapshotStore())
	if err != nil {
		t.Fatalf("bootstrapIfAsked() error = %v", err)
	}

	if err := leader.store.Put("after", "x"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	taken.mustEventuallyHold(t, "after", "x")
}

func TestLeaveRefusals(t *testing.T) {
	nodes := startCluster(t, 2)
	leader := waitForLeader(t, nodes)
	follower := without(nodes, leader)[0]

	if err := leader.node.Leave(leader.id); err == nil {
		t.Error("Leave() of the leader error = nil, want a refusal")
	}
	if err := leader.node.Leave("typo"); err == nil {
		t.Error("Leave() of an unknown id error = nil, want a refusal")
	}
	if err := follower.node.Leave(leader.id); !errors.Is(err, kvs.ErrNotLeader) {
		t.Errorf("Leave() on a follower error = %v, want ErrNotLeader", err)
	}
	if got := len(leader.node.Status().Members); got != 2 {
		t.Errorf("%d members after the refusals, want 2", got)
	}
}
