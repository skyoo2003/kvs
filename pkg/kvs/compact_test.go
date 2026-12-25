package kvs

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func openListStore(t *testing.T, dir string, floor int64) *Store {
	t.Helper()

	return openCodecStore(t, dir, floor, mutableCodec{})
}

func openCodecStore(t *testing.T, dir string, floor int64, codec Codec) *Store {
	t.Helper()

	store, err := Open(dir, codec)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.lg.floor = floor

	return store
}

// waitForCompaction returns once no compaction is under way.
func waitForCompaction(store *Store) {
	lg := store.lg
	lg.mu.Lock()
	defer lg.mu.Unlock()
	for lg.compacting {
		lg.idle.Wait()
	}
}

// Compacting must be invisible: nothing acknowledged goes missing or happens twice, whether it was
// written before the snapshot, while it was being copied, or as the files changed places.
func TestCompactionWhileWritingLosesNothing(t *testing.T) {
	for name, codec := range map[string]Codec{"values": mutableCodec{}, "deltas": deltaCodec{}} {
		t.Run(name, func(t *testing.T) { compactWhileWriting(t, codec) })
	}
}

func compactWhileWriting(t *testing.T, codec Codec) {
	t.Helper()

	dir := t.TempDir()
	const floor = 8 << 10
	store := openCodecStore(t, dir, floor, codec)
	// A second name for the first log, so that no later file can be mistaken for it.
	first := filepath.Join(t.TempDir(), "first")
	if err := os.Link(filepath.Join(dir, logName), first); err != nil {
		t.Fatalf("Link() error = %v", err)
	}

	const writers, rounds = 8, 60
	padding := strings.Repeat("x", 100)
	var wg sync.WaitGroup
	for writer := range writers {
		wg.Go(func() {
			key := "list-" + strconv.Itoa(writer)
			for i := range rounds {
				if err := store.Write(func(tx *Tx) error {
					entry, ok := tx.Get(key)
					if !ok {
						entry.Value = &[]string{}
					}
					list, _ := entry.Value.(*[]string)
					appendAndTrim(list, strconv.Itoa(i)+padding)
					tx.SetDelta(key, entry, func() []byte { return []byte(strconv.Itoa(i) + padding) })

					return nil
				}); err != nil {
					t.Errorf("Write() error = %v", err)
				}
			}
		})
	}
	wg.Wait()
	waitForCompaction(store)

	// How small the log is by now depends on how much was written while it was being copied, so only
	// that it was replaced is certain.
	if os.SameFile(statFile(t, first), statFile(t, filepath.Join(dir, logName))) {
		t.Error("the log was not compacted while writing")
	}

	rev := store.Revision()
	if rev != writers*rounds {
		t.Errorf("Revision() = %d, want %d", rev, writers*rounds)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openCodecStore(t, dir, floor, codec)
	if got := reopened.Revision(); got != rev {
		t.Errorf("Revision() after a restart = %d, want %d", got, rev)
	}
	var want []string
	for i := rounds - keepItems; i < rounds; i++ {
		want = append(want, strconv.Itoa(i)+padding)
	}
	for writer := range writers {
		if got := stored(t, reopened, "list-"+strconv.Itoa(writer)); !slices.Equal(got, want) {
			t.Errorf("list %d after a restart = %.40v, want %.40v", writer, got, want)
		}
	}
}

func TestCompactionKeepsTheLogSmall(t *testing.T) {
	dir := t.TempDir()
	const floor = 1 << 10
	store := openListStore(t, dir, floor)
	for range 100 {
		if err := store.Put("list", &[]string{"a", "b"}); err != nil {
			t.Fatalf("Put() error = %v", err)
		}
		waitForCompaction(store)
	}
	// Compacting is due at the floor, and one record is far smaller than that.
	if size := statFile(t, filepath.Join(dir, logName)).Size(); size > floor {
		t.Errorf("log is %d bytes, want at most %d", size, floor)
	}
}

func statFile(t *testing.T, path string) os.FileInfo {
	t.Helper()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}

	return info
}

// The new log is complete here, and only its name is refused. The old file has been closed by then.
func TestALogThatCannotBeReplacedGoesOn(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("nothing refuses the rename here")
	}

	dir := t.TempDir()
	store := openListStore(t, dir, 1)

	// The new file is there to be written to, and the directory takes no changes.
	if err := os.WriteFile(filepath.Join(dir, compactName), nil, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	//nolint:gosec // A directory needs the execute bit.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	//nolint:gosec // As above.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	before := statFile(t, store.lg.path)
	for _, item := range []string{"a", "b", "c"} {
		push(t, store, "list", item)
		waitForCompaction(store)
	}
	if !os.SameFile(before, statFile(t, store.lg.path)) {
		t.Fatal("the log was replaced, so this tested nothing")
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	//nolint:gosec // As above.
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	want := []string{"a", "b", "c"}
	if got := stored(t, openListStore(t, dir, 1), "list"); !slices.Equal(got, want) {
		t.Fatalf("list after a restart = %v, want %v", got, want)
	}
}

// A compaction that cannot finish leaves the old log in charge, and is not tried again at every write.
func TestAFailedCompactionChangesNothing(t *testing.T) {
	dir := t.TempDir()
	store := openListStore(t, dir, 1)

	// A directory in the way of the new file.
	blocker := filepath.Join(dir, compactName, "in-the-way")
	if err := os.MkdirAll(blocker, 0o750); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	push(t, store, "list", "a")
	waitForCompaction(store)
	if store.lg.claimCompaction() {
		t.Error("a compaction is due again right after one failed")
		store.lg.endCompaction()
	}
	if err := os.RemoveAll(filepath.Join(dir, compactName)); err != nil {
		t.Fatalf("RemoveAll() error = %v", err)
	}

	for _, item := range []string{"b", "c", "d", "e"} {
		push(t, store, "list", item)
		waitForCompaction(store)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// What a crash part-way through a compaction leaves behind has no say in a restart.
	if err := os.WriteFile(filepath.Join(dir, compactName), []byte(`{"op":"flush"}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	want := []string{"a", "b", "c", "d", "e"}
	if got := stored(t, openListStore(t, dir, 1), "list"); !slices.Equal(got, want) {
		t.Fatalf("list after a restart = %v, want %v", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, compactName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Stat() of the leftover error = %v, want it gone", err)
	}
}

// A write that is only buffered when the files change places is in the new one, and is not on disk
// before that one is.
func TestCompactionTakesOverWhatIsBuffered(t *testing.T) {
	dir := t.TempDir()
	store := openListStore(t, dir, compactFloor)
	push(t, store, "list", "a")

	store.mu.Lock()
	live, rev := store.freezeLocked(), store.rev
	store.lg.compacting = true
	store.lg.startCopying()
	store.mu.Unlock()

	// Straight into the buffer, as a write is before it waits.
	if _, _, err := store.writeLocal(func(tx *Tx) error {
		tx.Set("late", Entry{Value: &[]string{"b"}})

		return nil
	}); err != nil {
		t.Fatalf("writeLocal() error = %v", err)
	}
	if err := store.lg.rewrite(encodeAll(snapshotRecords(live, rev, time.Now()), mutableCodec{})); err != nil {
		t.Fatalf("rewrite() error = %v", err)
	}
	store.lg.endCompaction()
	store.thaw()

	if got := store.lg.synced.Load(); got != store.rev {
		t.Errorf("synced = %d after the switch, want %d", got, store.rev)
	}
	if got := logRecords(t, dir); got != 3 {
		t.Errorf("log holds %d records, want the revision and two keys", got)
	}
	push(t, store, "late", "c")
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if got := stored(t, openListStore(t, dir, compactFloor), "late"); !slices.Equal(got, []string{"b", "c"}) {
		t.Errorf("late write after a restart = %v, want [b c]", got)
	}
}

// A delta says nothing of a new expiry, so a change that comes with one has to be logged whole.
func TestSetDeltaWithANewExpiryKeepsIt(t *testing.T) {
	dir := t.TempDir()
	store := openCodecStore(t, dir, 1<<20, deltaCodec{})
	expiresAt := time.Now().Add(time.Hour).Truncate(time.Millisecond)
	for _, expiry := range []time.Time{{}, expiresAt} {
		if err := store.Write(func(tx *Tx) error {
			tx.SetDelta("list", Entry{Value: &[]string{"a"}, ExpiresAt: expiry}, func() []byte { return []byte("a") })

			return nil
		}); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if err := openCodecStore(t, dir, 1<<20, deltaCodec{}).Read(func(tx *ReadTx) error {
		if entry, _ := tx.Get("list"); !entry.ExpiresAt.Equal(expiresAt) {
			t.Errorf("ExpiresAt after restart = %v, want %v", entry.ExpiresAt, expiresAt)
		}

		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}
}

// pickyCodec cannot encode a list that holds unsupported.
type pickyCodec struct{ deltaCodec }

const unsupported = "unsupported"

func (c pickyCodec) Encode(value interface{}) ([]byte, error) {
	if list, ok := value.(*[]string); !ok || slices.Contains(*list, unsupported) {
		return nil, ErrUnsupportedValue
	}

	return c.deltaCodec.Encode(value)
}

// A write the log could not take leaves the log behind memory on that key, so what comes next must not
// be logged as a change to what is there. The same goes for one that panicked half way.
func TestAChangeAfterOneTheLogMissedIsLoggedWhole(t *testing.T) {
	misses := map[string]func(tx *Tx){
		"refused": func(tx *Tx) {
			tx.Set("list", Entry{Value: &[]string{unsupported}})
		},
		"panicked": func(tx *Tx) {
			tx.Set("list", Entry{Value: &[]string{"a"}})
			panic("half way")
		},
	}
	for name, miss := range misses {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			store := openCodecStore(t, dir, 1<<20, pickyCodec{})
			func() {
				defer func() { _ = recover() }()
				if err := store.Write(func(tx *Tx) error { miss(tx); return nil }); err == nil {
					t.Error("Write() error = nil, want a refusal")
				}
			}()

			if err := store.Write(func(tx *Tx) error {
				entry, _ := tx.Get("list")
				*entry.Value.(*[]string) = []string{"a", "b"}
				tx.SetDelta("list", entry, func() []byte { return []byte("b") })

				return nil
			}); err != nil {
				t.Fatalf("Write() error = %v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}

			got := stored(t, openCodecStore(t, dir, 1<<20, pickyCodec{}), "list")
			if want := []string{"a", "b"}; !slices.Equal(got, want) {
				t.Errorf("after a restart = %q, want %q", got, want)
			}
		})
	}
}

func TestPutThatTheLogRefusesChangesNothing(t *testing.T) {
	store := openTestStore(t, t.TempDir())
	if err := store.Put("key", "before"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := store.Put("key", 1); !errors.Is(err, ErrUnsupportedValue) {
		t.Fatalf("Put() error = %v, want %v", err, ErrUnsupportedValue)
	}
	if got, err := store.Get("key"); err != nil || got != "before" {
		t.Errorf("Get() = %v, %v, want the value from before", got, err)
	}
}
