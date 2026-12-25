package kvs

import (
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"
)

// soakFor turns the long run on and says how long it lasts. Zero, the default, skips it.
var soakFor = flag.Duration("soak", 0, "run the soak test for this long")

// A single node has nothing to restart, so -soak-down means nothing here. It is declared anyway
// because `go test` hands every flag to every test binary it runs and `make soak` names this
// package alongside the one the flag belongs to; a flag a binary has not declared fails it before
// it starts.
var _ = flag.Duration("soak-down", 0, "unused here; the cluster soak owns this")

// soakKeys is a fixed set that gets overwritten, so the keyspace stays the same size while the
// log does not. That difference is the measurement.
const soakKeys = 1000

// soakSizeCap stops the run before it can fill the disk it is measuring. Reaching it is a
// result rather than a failure: it says how long a process writing this fast has before the
// log is that large. It assumes the temporary directory has that much to spare - a smaller
// filesystem fails the write instead, which says so plainly enough.
const soakSizeCap = 2 << 30

// soakSizeEvery is how many writes pass between size checks. Statting the log on every write
// would measure the stat.
const soakSizeEvery = 10000

// The append log grows until it is due a compaction, and this puts a number on how fast. A run long
// enough to reach compactFloor shows it shrinking again.
func TestSoakMeasuresLogGrowth(t *testing.T) {
	if *soakFor == 0 {
		t.Skip("soak run is off; pass -soak <duration>, or run make soak")
	}

	dir := t.TempDir()
	store := openTestStore(t, dir)

	start := time.Now()
	deadline := start.Add(*soakFor)
	// The heap is first read once the run has settled, so the baseline is a steady state
	// rather than a process still filling its caches.
	warmupAt := start.Add(*soakFor / 10)

	var writes int
	var warmup uint64
	var capped bool

	for ; time.Now().Before(deadline); writes++ {
		key := "soak-" + strconv.Itoa(writes%soakKeys)
		if err := store.Put(key, strconv.Itoa(writes)); err != nil {
			t.Fatalf("Put(%q) error = %v", key, err)
		}

		now := time.Now()
		// A live process never has a zero heap, so zero is still "not read yet".
		if warmup == 0 && now.After(warmupAt) {
			warmup = heapRetained()
		}

		if writes%soakSizeEvery == 0 && logBytes(t, dir) > soakSizeCap {
			capped = true

			break
		}
	}

	reportGrowth(t, dir, writes, time.Since(start), capped)
	assertHeapSettled(t, warmup, heapRetained())
}

func reportGrowth(t *testing.T, dir string, writes int, elapsed time.Duration, capped bool) {
	t.Helper()

	size := logBytes(t, dir)
	if capped {
		t.Logf("stopped early at the %d byte cap, %s into a %s run", soakSizeCap, elapsed, *soakFor)
	}

	t.Logf("ran %s: %d writes over %d keys, log is %d bytes (%.1f bytes per write)",
		elapsed.Round(time.Second), writes, soakKeys, size, float64(size)/float64(writes))
	t.Logf("log growth: %.1f MiB/hour at this write rate", float64(size)/(1<<20)/elapsed.Hours())
}

// assertHeapSettled is the only assertion here. The log is expected to grow; the keyspace is
// not, so what holds it has to settle. The heap is well under 1 MiB, so a ratio would fail on a
// few buffers. Holding on to every write costs more than this limit within minutes.
func assertHeapSettled(t *testing.T, warmup, final uint64) {
	t.Helper()

	// A run that hit the size cap before the baseline was due has nothing to compare, and a
	// baseline of zero would turn the result the cap exists to produce into a failure.
	if warmup == 0 {
		t.Logf("heap retained: %d bytes at the end, with no settled reading to compare it to", final)

		return
	}

	t.Logf("heap retained: %d bytes once settled, %d bytes at the end", warmup, final)

	if limit := warmup + 1<<20; final > limit {
		t.Errorf("heap retained went from %d to %d bytes, want at most %d", warmup, final, limit)
	}
}

func heapRetained() uint64 {
	// Collect first: the question is what is retained, not what has yet to be swept.
	runtime.GC()

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	// Not HeapInuse. That counts whole spans, and how full they are varies more than this small a heap does.
	return stats.HeapAlloc
}

func logBytes(t *testing.T, dir string) int64 {
	t.Helper()

	info, err := os.Stat(filepath.Join(dir, logName))
	if err != nil {
		t.Fatalf("stat log: %v", err)
	}

	return info.Size()
}
