package kvs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skyoo2003/kvs/internal/datadir"
)

func TestStringCodecRoundTrip(t *testing.T) {
	data, err := StringCodec{}.Encode("hello")
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}

	got, err := StringCodec{}.Decode(data)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	if got != "hello" {
		t.Fatalf("Decode() = %v, want %v", got, "hello")
	}
}

func TestStringCodecRejectsOtherTypes(t *testing.T) {
	if _, err := (StringCodec{}).Encode(42); !errors.Is(err, ErrUnsupportedValue) {
		t.Fatalf("Encode(42) error = %v, want %v", err, ErrUnsupportedValue)
	}
}

// A value the codec cannot handle has to fail the write. Accepting it would mean reporting
// success for something that is gone at the next restart.
func TestStoreWriteFailsOnUnencodableValue(t *testing.T) {
	store := openTestStore(t, t.TempDir())

	if err := store.Put("answer", 42); !errors.Is(err, ErrUnsupportedValue) {
		t.Fatalf("Put() error = %v, want %v", err, ErrUnsupportedValue)
	}
}

func TestStoreSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	want := map[string]string{"language": "go", "store": "kvs"}

	store := openTestStore(t, dir)
	for key, value := range want {
		if err := store.Put(key, value); err != nil {
			t.Fatalf("Put(%q) error = %v", key, err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestStore(t, dir)
	for key, value := range want {
		got, err := reopened.Get(key)
		if err != nil {
			t.Fatalf("Get(%q) after restart error = %v", key, err)
		}
		if got != value {
			t.Fatalf("Get(%q) after restart = %v, want %v", key, got, value)
		}
	}
}

func TestStoreReplaysDeleteAndFlush(t *testing.T) {
	dir := t.TempDir()

	store := openTestStore(t, dir)
	if err := store.Put("gone", "x"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := store.Delete("gone"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := store.Put("flushed", "x"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := store.Write(func(tx *Tx) error {
		tx.Flush()

		return nil
	}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if err := store.Put("kept", "y"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	_ = store.Close()

	reopened := openTestStore(t, dir)
	for _, key := range []string{"gone", "flushed"} {
		if _, err := reopened.Get(key); !errors.Is(err, ErrKeyNotFound) {
			t.Fatalf("Get(%q) after restart error = %v, want %v", key, err, ErrKeyNotFound)
		}
	}
	if got, err := reopened.Get("kept"); err != nil || got != "y" {
		t.Fatalf(`Get("kept") after restart = %v, %v, want %v, nil`, got, err, "y")
	}
}

func TestStoreDropsExpiredEntriesOnRestart(t *testing.T) {
	dir := t.TempDir()

	store := openTestStore(t, dir)
	if err := store.Write(func(tx *Tx) error {
		tx.Set("stale", Entry{Value: "x", ExpiresAt: time.Now().Add(-time.Hour)})
		tx.Set("fresh", Entry{Value: "y", ExpiresAt: time.Now().Add(time.Hour)})

		return nil
	}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	_ = store.Close()

	reopened := openTestStore(t, dir)
	if _, err := reopened.Get("stale"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf(`Get("stale") after restart error = %v, want %v`, err, ErrKeyNotFound)
	}
	if got, err := reopened.Get("fresh"); err != nil || got != "y" {
		t.Fatalf(`Get("fresh") after restart = %v, %v, want %v, nil`, got, err, "y")
	}
	if got := reopened.tracked(); got != 1 {
		t.Fatalf("tracked() after restart = %d, want 1", got)
	}
}

// An expiry set on a key that was already there is a second record for it. Skipping that one because it
// has run out must not bring back the value from before it had an expiry.
func TestReplayOfARunOutExpiryDoesNotReviveTheKey(t *testing.T) {
	dir := t.TempDir()
	store := openTestStore(t, dir)
	for _, expiresAt := range []time.Time{{}, time.Now().Add(-time.Second)} {
		if err := store.Write(func(tx *Tx) error {
			tx.Set("brief", Entry{Value: "x", ExpiresAt: expiresAt})

			return nil
		}); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
	}
	rev := store.Revision()
	_ = store.Close()

	reopened := openTestStore(t, dir)
	if got, err := reopened.Get("brief"); !errors.Is(err, ErrKeyNotFound) {
		t.Errorf("Get() after restart = %v, %v, want %v", got, err, ErrKeyNotFound)
	}
	if got := reopened.Revision(); got != rev {
		t.Errorf("Revision() after restart = %d, want %d", got, rev)
	}
}

// Opening rewrites the log, so a second store on the directory would leave the first one acknowledging
// writes into a file nobody will read again.
func TestASecondOpenIsRefusedAndHarmless(t *testing.T) {
	dir := t.TempDir()
	first := openTestStore(t, dir)

	if second, err := Open(dir, nil); !errors.Is(err, datadir.ErrLocked) {
		if err == nil {
			_ = second.Close()
		}
		t.Fatalf("second Open() error = %v, want %v", err, datadir.ErrLocked)
	}
	if err := first.Put("acked", "1"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if got, err := openTestStore(t, dir).Get("acked"); err != nil || got != "1" {
		t.Errorf("Get() after a restart = %v, %v, want 1", got, err)
	}
}

// An Open that fails must not keep the directory from the next one.
func TestAFailedOpenLetsGoOfTheDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, datadir.FormatName), []byte("999"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if _, err := Open(dir, nil); !errors.Is(err, datadir.ErrFormat) {
		t.Fatalf("Open() error = %v, want %v", err, datadir.ErrFormat)
	}
	if err := os.Remove(filepath.Join(dir, datadir.FormatName)); err != nil {
		t.Fatalf("Remove() error = %v", err)
	}

	openTestStore(t, dir)
}

// A crash part-way through an append leaves a record that stops mid-object. Everything written
// before it is still sound and has to come back.
func TestStoreToleratesTruncatedTail(t *testing.T) {
	dir := t.TempDir()

	store := openTestStore(t, dir)
	if err := store.Put("intact", "value"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	_ = store.Close()

	//nolint:gosec // The path is the test's own temporary directory.
	file, err := os.OpenFile(filepath.Join(dir, logName), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	if _, err := file.WriteString(`{"op":"set","key":"cut`); err != nil {
		t.Fatalf("WriteString() error = %v", err)
	}
	_ = file.Close()

	reopened := openTestStore(t, dir)
	if got, err := reopened.Get("intact"); err != nil || got != "value" {
		t.Fatalf(`Get("intact") after truncated tail = %v, %v, want %v, nil`, got, err, "value")
	}
	if _, err := reopened.Get("cut"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf(`Get("cut") error = %v, want %v`, err, ErrKeyNotFound)
	}
}

// Before format 4 nothing tells damage in the middle from a crash at the end. The log is read up to there,
// and the startup rewrite must not take the only copy of the rest along.
func TestADamagedLogWithoutBatchesIsKept(t *testing.T) {
	dir := t.TempDir()
	var damaged []byte
	for i := range 100 {
		line, err := encodeRecord(&record{Op: opSet, Key: fmt.Sprintf("key-%03d", i), value: "value"}, StringCodec{})
		if err != nil {
			t.Fatalf("encodeRecord() error = %v", err)
		}
		damaged = append(append(damaged, line...), '\n')
	}
	damaged[bytes.Index(damaged, []byte(`"key-010"`))] = 'x'
	for name, content := range map[string][]byte{logName: damaged, datadir.FormatName: []byte("3\n")} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}

	if got := openTestStore(t, dir).tracked(); got != 10 {
		t.Errorf("%d keys came back, want the 10 before the damage", got)
	}
	kept, err := filepath.Glob(filepath.Join(dir, damagedName+"*"))
	if err != nil || len(kept) != 1 {
		t.Fatalf("kept files = %v, %v, want one", kept, err)
	}
	if got, err := os.ReadFile(kept[0]); err != nil || !bytes.Equal(got, damaged) {
		t.Errorf("the kept file holds %d bytes, %v, want the %d bytes of the log", len(got), err, len(damaged))
	}
}

func TestStoreCompactsLogOnOpen(t *testing.T) {
	dir := t.TempDir()

	store := openTestStore(t, dir)
	for i := range 50 {
		if err := store.Put("counter", string(rune('a'+i%26))); err != nil {
			t.Fatalf("Put() error = %v", err)
		}
	}
	_ = store.Close()

	if got := logRecords(t, dir); got != 50 {
		t.Fatalf("records before compaction = %d, want 50", got)
	}

	reopened := openTestStore(t, dir)
	// One record for the key, and the revision the store stopped at ahead of it.
	if got := logRecords(t, dir); got != 2 {
		t.Fatalf("records after compaction = %d, want 2", got)
	}
	if _, err := reopened.Get("counter"); err != nil {
		t.Fatalf(`Get("counter") after compaction error = %v`, err)
	}
}

func TestOpenDefaultsToStringCodec(t *testing.T) {
	dir := t.TempDir()

	store, err := Open(dir, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := store.Put("language", "go"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	// Closing twice is what a caller with a deferred Close and an explicit one does.
	if err := store.Close(); err != nil {
		t.Fatalf("second Close() error = %v", err)
	}
}

// A store with no log is still the default, and must not have gained a file or a failure.
// A data directory another version wrote has to stop Open before the replay, and say so. The
// replay reading someone else's bytes is the failure this check exists to prevent, and it
// would arrive looking like corruption.
func TestOpenRefusesADirectoryFromAnotherFormat(t *testing.T) {
	dir := t.TempDir()

	store, err := Open(dir, nil)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := store.Put("language", "go"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	format := filepath.Join(dir, datadir.FormatName)
	if err := os.WriteFile(format, []byte("5\n"), 0o600); err != nil {
		t.Fatalf("write format: %v", err)
	}

	_, reopenErr := Open(dir, nil)
	if reopenErr == nil {
		t.Fatal("Open() error = nil, want a refusal")
	}

	if !errors.Is(reopenErr, datadir.ErrFormat) {
		t.Errorf("errors.Is(err, datadir.ErrFormat) = false, err = %v", reopenErr)
	}

	for _, want := range []string{"format 5", "format 4"} {
		if !strings.Contains(reopenErr.Error(), want) {
			t.Errorf("message %q does not carry %q", reopenErr.Error(), want)
		}
	}
}

func TestNewStoreWritesNothing(t *testing.T) {
	dir := t.TempDir()

	store := NewStore()
	if err := store.Put("language", "go"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close() on in-memory store error = %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir() error = %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("in-memory store wrote %d files, want 0", len(entries))
	}
}

func openTestStore(t testing.TB, dir string) *Store {
	t.Helper()

	store, err := Open(dir, StringCodec{})
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	return store
}

func logRecords(t *testing.T, dir string) int {
	t.Helper()

	lg, err := openLog(dir)
	if err != nil {
		t.Fatalf("openLog() error = %v", err)
	}
	defer func() { _ = lg.file.Close() }()

	count := 0
	if err := lg.replay(func(*record) error { count++; return nil }); err != nil {
		t.Fatalf("replay() error = %v", err)
	}

	return count
}
