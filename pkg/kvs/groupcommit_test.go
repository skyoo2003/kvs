package kvs

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"
)

// slowDisk is a log file whose Sync waits to be let through, which is how these tests hold a write in
// the gap between memory and the disk. A crash loses whatever is in unsynced.
type slowDisk struct {
	logFile
	started chan struct{} // one value per Sync that began
	release chan error    // what each Sync returns

	mu       sync.Mutex
	unsynced []byte
	synced   []byte
	syncs    int
}

func (d *slowDisk) Write(p []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unsynced = append(d.unsynced, p...)

	return d.logFile.Write(p)
}

func (d *slowDisk) Sync() error {
	d.mu.Lock()
	covered := len(d.unsynced)
	d.mu.Unlock()

	d.started <- struct{}{}
	err := <-d.release

	d.mu.Lock()
	defer d.mu.Unlock()
	d.syncs++
	if err == nil {
		d.synced = append(d.synced, d.unsynced[:covered]...)
		d.unsynced = d.unsynced[covered:]
	}

	return err
}

func (d *slowDisk) holds(key string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	return bytes.Contains(d.synced, []byte(strconv.Quote(key)))
}

// openOnSlowDisk opens a store holding settled, already on disk, and slows the disk down after that.
func openOnSlowDisk(t *testing.T) (*Store, *slowDisk) {
	t.Helper()

	store := openTestStore(t, t.TempDir())
	for _, key := range []string{"settled", "doomed"} {
		if err := store.Put(key, "old"); err != nil {
			t.Fatalf("Put(%q) error = %v", key, err)
		}
	}

	disk := &slowDisk{logFile: store.lg.file, started: make(chan struct{}, 100), release: make(chan error, 100)}
	store.lg.file = disk
	// Runs before the store is closed, so that a failed test ends instead of waiting for its disk.
	t.Cleanup(func() { close(disk.release) })

	return store, disk
}

// async runs fn on its own goroutine and hands back what it returned.
func async(fn func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- fn() }()

	return done
}

func mustStillWait(t *testing.T, what string, done <-chan error) {
	t.Helper()

	select {
	case err := <-done:
		t.Fatalf("%s returned %v before the disk had it", what, err)
	case <-time.After(30 * time.Millisecond):
	}
}

func mustReturn(t *testing.T, what string, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatalf("%s never returned", what)

		return nil
	}
}

func get(store *Store, key string) func() error {
	return func() error {
		_, err := store.Get(key)

		return err
	}
}

func TestWritesReturnOnceSyncedAndShareAFlush(t *testing.T) {
	store, disk := openOnSlowDisk(t)

	first := async(func() error { return store.Put("first", "x") })
	<-disk.started

	const others = 20
	var wg sync.WaitGroup
	for i := range others {
		wg.Go(func() {
			key := "other-" + strconv.Itoa(i)
			if err := store.Put(key, "x"); err != nil {
				t.Errorf("Put(%q) error = %v", key, err)
			}
			if !disk.holds(key) {
				t.Errorf("Put(%q) returned before its record was synced", key)
			}
		})
	}
	// Everyone is in memory, and so waiting, before the first flush ends.
	for store.tracked() < others+3 {
		time.Sleep(time.Millisecond)
	}
	mustStillWait(t, "the first Put()", first)

	disk.release <- nil
	if err := mustReturn(t, "the first Put()", first); err != nil {
		t.Fatalf("the first Put() error = %v", err)
	}
	disk.release <- nil
	wg.Wait()

	if disk.syncs != 2 {
		t.Fatalf("%d writes took %d flushes, want 2", others+1, disk.syncs)
	}
}

// What a crash could still take back must not be shown to anyone, and what it could not must not wait.
func TestReadsWaitOnlyForWhatTheySaw(t *testing.T) {
	store, disk := openOnSlowDisk(t)

	write := async(func() error {
		return store.Write(func(tx *Tx) error {
			tx.Set("fresh", Entry{Value: "new"})
			tx.Delete("doomed")

			return nil
		})
	})
	<-disk.started

	if err := mustReturn(t, "Get() of a settled key", async(get(store, "settled"))); err != nil {
		t.Fatalf("Get() of a settled key error = %v", err)
	}

	fresh, gone := async(get(store, "fresh")), async(get(store, "doomed"))
	count := async(func() error { return store.Read(func(tx *ReadTx) error { tx.Len(); return nil }) })
	noop := async(func() error { return store.Write(func(tx *Tx) error { tx.Get("fresh"); return nil }) })
	mustStillWait(t, "Get() of an unsynced value", fresh)
	mustStillWait(t, "Get() of an unsynced delete", gone)
	mustStillWait(t, "Len()", count)
	mustStillWait(t, "a write that only read", noop)

	disk.release <- nil
	if err := mustReturn(t, "Write()", write); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if err := mustReturn(t, "Get()", fresh); err != nil {
		t.Fatalf("Get() of a synced value error = %v", err)
	}
	if err := mustReturn(t, "Get()", gone); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get() of a synced delete error = %v, want %v", err, ErrKeyNotFound)
	}
	_ = mustReturn(t, "Len()", count)
	_ = mustReturn(t, "the write that only read", noop)
}

func TestAFailedFlushStopsWrites(t *testing.T) {
	store, disk := openOnSlowDisk(t)
	broken := errors.New("disk is gone")

	first := async(func() error { return store.Put("first", "x") })
	<-disk.started
	second := async(func() error { return store.Put("second", "x") })
	for store.tracked() < 4 {
		time.Sleep(time.Millisecond)
	}
	disk.release <- broken

	for name, done := range map[string]<-chan error{"first": first, "second": second} {
		if err := mustReturn(t, name, done); !errors.Is(err, broken) {
			t.Errorf("Put(%q) error = %v, want %v", name, err, broken)
		}
	}
	if err := store.Put("third", "x"); !errors.Is(err, broken) {
		t.Errorf("Put() after the failure error = %v, want %v", err, broken)
	}
	if got := store.tracked(); got != 4 {
		t.Errorf("a refused write reached memory: %d keys, want 4", got)
	}

	if err := get(store, "settled")(); err != nil {
		t.Errorf("Get() of a settled key error = %v, want nil", err)
	}
	if err := get(store, "first")(); !errors.Is(err, broken) {
		t.Errorf("Get() of a value that never reached the disk error = %v, want %v", err, broken)
	}
	if err := store.Close(); !errors.Is(err, broken) {
		t.Errorf("Close() error = %v, want %v", err, broken)
	}
}

// A value no codec can encode fails its own write and nothing else: there is no record to wait for.
func TestAnUnencodableValueDoesNotStopTheLog(t *testing.T) {
	store := openTestStore(t, t.TempDir())
	if err := store.Write(func(tx *Tx) error {
		tx.Set("answer", Entry{Value: 42})

		return nil
	}); !errors.Is(err, ErrUnsupportedValue) {
		t.Fatalf("Write() error = %v, want %v", err, ErrUnsupportedValue)
	}
	if err := mustReturn(t, "Get()", async(get(store, "answer"))); err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if err := store.Put("after", "x"); err != nil {
		t.Fatalf("Put() afterwards error = %v", err)
	}
}

// The log has to tell the story in the order memory lived it, whoever happened to do the flushing.
func TestConcurrentDurableWritesReplayToTheSameState(t *testing.T) {
	dir := t.TempDir()
	store := openTestStore(t, dir)

	var wg sync.WaitGroup
	for writer := range 16 {
		wg.Go(func() {
			for i := range 10 {
				key := "key-" + strconv.Itoa(i%3)
				if err := store.Put(key, fmt.Sprintf("%d-%d", writer, i)); err != nil {
					t.Errorf("Put(%q) error = %v", key, err)
				}
			}
		})
	}
	wg.Wait()

	if got := logRecords(t, dir); got != 160 {
		t.Fatalf("log holds %d records, want 160", got)
	}

	rev := store.Revision()
	values := map[string]interface{}{}
	for i := range 3 {
		key := "key-" + strconv.Itoa(i)
		values[key], _ = store.Get(key)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestStore(t, dir)
	for key, value := range values {
		if got, err := reopened.Get(key); err != nil || got != value {
			t.Errorf("Get(%q) after a restart = %v, %v, want %v", key, got, err, value)
		}
	}
	if got := reopened.Revision(); got != rev {
		t.Errorf("Revision() after a restart = %d, want %d", got, rev)
	}
}
