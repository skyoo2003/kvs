package kvs

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"
)

// mutableCodec stores a value a caller can change in place, which is the shape that makes
// clone-on-Get load bearing. The RESP containers behave exactly this way: a push changes the
// stored list rather than replacing it.
type mutableCodec struct{}

func (mutableCodec) Encode(value interface{}) ([]byte, error) {
	list, ok := value.(*[]string)
	if !ok {
		return nil, ErrUnsupportedValue
	}

	data, err := json.Marshal(*list)
	if err != nil {
		return nil, err
	}

	return data, nil
}

func (mutableCodec) Decode(data []byte) (interface{}, error) {
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, err
	}

	return &list, nil
}

func (mutableCodec) Clone(value interface{}) interface{} {
	list, ok := value.(*[]string)
	if !ok {
		return value
	}
	copied := slices.Clone(*list)

	return &copied
}

func newSpeculativeStore(t *testing.T) *Store {
	t.Helper()

	store := NewStore()
	store.SetCodec(mutableCodec{})

	return store
}

// The whole point: Speculate reports what a transaction would do and leaves nothing behind.
func TestSpeculateReturnsTheFrameAndChangesNothing(t *testing.T) {
	store := newSpeculativeStore(t)
	existing := []string{"go"}
	if err := store.Put("langs", &existing); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	lines, err := store.Speculate(func(tx *Tx) error {
		entry, ok := tx.Get("langs")
		if !ok {
			t.Error("Get() missing the key the test just wrote")

			return nil
		}

		list, _ := entry.Value.(*[]string)
		*list = append(*list, "rust")
		tx.Set("langs", Entry{Value: list})
		tx.Set("added", Entry{Value: &[]string{"new"}})

		return nil
	})
	if err != nil {
		t.Fatalf("Speculate() error = %v", err)
	}

	if len(lines) != 2 {
		t.Fatalf("frame holds %d records, want 2", len(lines))
	}
	// The frame describes the new world. Decoded rather than string-matched: how a record is
	// spelled is this package's business, and what it means is the test's.
	rec, err := decodeRecord(lines[0])
	if err != nil {
		t.Fatalf("decodeRecord() error = %v", err)
	}
	if rec.Op != opSet || rec.Key != "langs" {
		t.Fatalf("frame record = %s %q, want %s %q", rec.Op, rec.Key, opSet, "langs")
	}

	value, err := (mutableCodec{}).Decode(rec.Value)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	if got, _ := value.(*[]string); !slices.Equal(*got, []string{"go", "rust"}) {
		t.Fatalf("frame carries %v, want %v", *got, []string{"go", "rust"})
	}

	// The store is still in the old one, in-place change and all.
	if got := stored(t, store, "langs"); !slices.Equal(got, []string{"go"}) {
		t.Fatalf("stored list = %v, want %v — the in-place append survived the rollback", got, []string{"go"})
	}
	if _, err := store.Get("added"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf(`Get("added") error = %v, want %v`, err, ErrKeyNotFound)
	}
	if got := store.tracked(); got != 1 {
		t.Fatalf("tracked() = %d, want 1", got)
	}
}

func TestSpeculateRollsBackDeletesAndFlush(t *testing.T) {
	store := newSpeculativeStore(t)
	for _, key := range []string{"first", "second"} {
		if err := store.Put(key, &[]string{key}); err != nil {
			t.Fatalf("Put(%q) error = %v", key, err)
		}
	}

	if _, err := store.Speculate(func(tx *Tx) error {
		tx.Delete("first")
		tx.Flush()
		tx.Set("only", Entry{Value: &[]string{"survivor"}})

		return nil
	}); err != nil {
		t.Fatalf("Speculate() error = %v", err)
	}

	if got := store.tracked(); got != 2 {
		t.Fatalf("tracked() after rollback = %d, want 2", got)
	}
	for _, key := range []string{"first", "second"} {
		if got := stored(t, store, key); !slices.Equal(got, []string{key}) {
			t.Fatalf("stored %q = %v, want %v", key, got, []string{key})
		}
	}
}

func TestSpeculateRestoresTheExpiryIndex(t *testing.T) {
	store := newSpeculativeStore(t)
	if err := store.Write(func(tx *Tx) error {
		tx.Set("keeps", Entry{Value: &[]string{"x"}, ExpiresAt: time.Now().Add(time.Hour)})
		tx.Set("plain", Entry{Value: &[]string{"y"}})

		return nil
	}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}

	if _, err := store.Speculate(func(tx *Tx) error {
		// Clear one expiry, add another, delete the key that had one.
		tx.Set("keeps", Entry{Value: &[]string{"x"}})
		tx.Set("plain", Entry{Value: &[]string{"y"}, ExpiresAt: time.Now().Add(time.Hour)})
		tx.Delete("keeps")

		return nil
	}); err != nil {
		t.Fatalf("Speculate() error = %v", err)
	}

	if got := store.expiringCount(); got != 1 {
		t.Fatalf("expiringCount() after rollback = %d, want 1", got)
	}
	if got := store.tracked(); got != 2 {
		t.Fatalf("tracked() after rollback = %d, want 2", got)
	}
}

// A clustered write is always speculated first, so dropping the cached key order on every rollback
// would leave SCAN with no cache at all. Keeping one built halfway through would be worse: it would
// list keys that were never written.
func TestSpeculateKeepsTheSortedKeysInStep(t *testing.T) {
	value := Entry{Value: &[]string{"x"}}
	tests := []struct {
		name      string
		fn        func(tx *Tx)
		keepCache bool
	}{
		{name: "overwrite", fn: func(tx *Tx) { tx.Set("b", value) }, keepCache: true},
		{name: "insert", fn: func(tx *Tx) { tx.Set("a", value); tx.SortedKeys() }},
		{name: "delete", fn: func(tx *Tx) { tx.Delete("b"); tx.SortedKeys() }},
		{name: "insert then delete", fn: func(tx *Tx) { tx.Set("a", value); tx.Delete("a"); tx.SortedKeys() }},
		{name: "delete then insert", fn: func(tx *Tx) { tx.Delete("b"); tx.SortedKeys(); tx.Set("b", value) }},
		{name: "flush", fn: func(tx *Tx) { tx.Flush(); tx.SortedKeys(); tx.Set("z", value); tx.SortedKeys() }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newSpeculativeStore(t)
			want := []string{"b", "c", "d"}
			for _, key := range want {
				if err := store.Put(key, &[]string{key}); err != nil {
					t.Fatalf("Put(%q) error = %v", key, err)
				}
			}
			before := store.sortedKeys()

			if _, err := store.Speculate(func(tx *Tx) error {
				tt.fn(tx)

				return nil
			}); err != nil {
				t.Fatalf("Speculate() error = %v", err)
			}

			after := store.sortedKeys()
			if !slices.Equal(after, want) {
				t.Fatalf("SortedKeys() after the rollback = %v, want %v", after, want)
			}
			if tt.keepCache && &after[0] != &before[0] {
				t.Fatal("SortedKeys() sorted again after an overwrite, want the cached order")
			}
		})
	}
}

// A speculative pass must not abort someone else's optimistic transaction over a change that
// never happened.
func TestSpeculateLeavesWatchersAlone(t *testing.T) {
	store := newSpeculativeStore(t)
	if err := store.Put("watched", &[]string{"before"}); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	watch := store.Watch("watched")
	defer watch.Close()

	if _, err := store.Speculate(func(tx *Tx) error {
		tx.Set("watched", Entry{Value: &[]string{"after"}})

		return nil
	}); err != nil {
		t.Fatalf("Speculate() error = %v", err)
	}

	if watch.Conflicted() {
		t.Fatal("Conflicted() = true after a speculative write, want false")
	}

	// A real write still marks it.
	if err := store.Put("watched", &[]string{"after"}); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if !watch.Conflicted() {
		t.Fatal("Conflicted() = false after a real write, want true")
	}
}

// A closure that fails leaves nothing behind either.
func TestSpeculateRollsBackOnError(t *testing.T) {
	store := newSpeculativeStore(t)
	failure := errors.New("no")

	if _, err := store.Speculate(func(tx *Tx) error {
		tx.Set("ghost", Entry{Value: &[]string{"x"}})

		return failure
	}); !errors.Is(err, failure) {
		t.Fatalf("Speculate() error = %v, want %v", err, failure)
	}

	if got := store.tracked(); got != 0 {
		t.Fatalf("tracked() = %d, want 0", got)
	}
}

// A batch is worked out as if each write had landed before the next, and leaves nothing behind.
func TestSpeculateBatchStacksWritesAndRollsThemAllBack(t *testing.T) {
	store := newSpeculativeStore(t)
	if err := store.Put("log", &[]string{"start"}); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	failure := errors.New("no")
	push := func(item string, err error) func(tx *Tx) error {
		return func(tx *Tx) error {
			entry, _ := tx.Get("log")
			list, _ := entry.Value.(*[]string)
			*list = append(*list, item)
			tx.Set("log", Entry{Value: list})

			return err
		}
	}

	results := store.SpeculateBatch([]func(tx *Tx) error{push("a", nil), push("lost", failure), push("b", nil)}, nil)
	if len(results) != 3 || !errors.Is(results[1].Err, failure) {
		t.Fatalf("SpeculateBatch() = %v, want three results and %v in the middle", results, failure)
	}
	if got := stored(t, store, "log"); !slices.Equal(got, []string{"start"}) {
		t.Fatalf("stored list after the rollback = %v, want [start]", got)
	}

	for i, want := range map[int][]string{0: {"start", "a"}, 2: {"start", "a", "b"}} {
		if results[i].Err != nil {
			t.Fatalf("result %d error = %v", i, results[i].Err)
		}
		replica := newSpeculativeStore(t)
		if _, err := replica.ApplyReplicated(1, results[i].Lines); err != nil {
			t.Fatalf("ApplyReplicated() error = %v", err)
		}
		if got := stored(t, replica, "log"); !slices.Equal(got, want) {
			t.Errorf("result %d carries %v, want %v", i, got, want)
		}
	}
}

func TestSpeculateBatchStopsAfterAWatchedKey(t *testing.T) {
	store := newSpeculativeStore(t)
	if err := store.Put("watched", &[]string{"x"}); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	watch := store.Watch("watched", "missing")
	defer watch.Close()

	set := func(key string) func(tx *Tx) error {
		return func(tx *Tx) error { tx.Set(key, Entry{Value: &[]string{"y"}}); return nil }
	}
	tests := map[string]struct {
		fn   func(tx *Tx) error
		want int
	}{
		"other key":   {fn: set("other"), want: 2},
		"overwrite":   {fn: set("watched"), want: 1},
		"create":      {fn: set("missing"), want: 1},
		"delete":      {fn: func(tx *Tx) error { tx.Delete("watched"); return nil }, want: 1},
		"flush":       {fn: func(tx *Tx) error { tx.Flush(); return nil }, want: 1},
		"only a look": {fn: func(tx *Tx) error { tx.Get("watched"); return nil }, want: 2},
	}
	for name, tt := range tests {
		if got := len(store.SpeculateBatch([]func(tx *Tx) error{tt.fn, set("next")}, nil)); got != tt.want {
			t.Errorf("%s: SpeculateBatch() ran %d writes, want %d", name, got, tt.want)
		}
	}
}

// What Speculate produces has to be what ApplyReplicated consumes; otherwise consensus agrees
// on something no node can apply.
func TestSpeculateFrameAppliesElsewhere(t *testing.T) {
	leader := newSpeculativeStore(t)
	if err := leader.Put("langs", &[]string{"go"}); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	lines, err := leader.Speculate(func(tx *Tx) error {
		entry, _ := tx.Get("langs")
		list, _ := entry.Value.(*[]string)
		*list = append(*list, "rust")
		tx.Set("langs", Entry{Value: list})

		return nil
	})
	if err != nil {
		t.Fatalf("Speculate() error = %v", err)
	}

	follower := newSpeculativeStore(t)
	if _, err := follower.ApplyReplicated(1, lines); err != nil {
		t.Fatalf("ApplyReplicated() error = %v", err)
	}
	if got := stored(t, follower, "langs"); !slices.Equal(got, []string{"go", "rust"}) {
		t.Fatalf("follower list = %v, want %v", got, []string{"go", "rust"})
	}

	// Applying it on the leader too gets both to the same place.
	if _, err := leader.ApplyReplicated(2, lines); err != nil {
		t.Fatalf("ApplyReplicated() on leader error = %v", err)
	}
	if got := stored(t, leader, "langs"); !slices.Equal(got, []string{"go", "rust"}) {
		t.Fatalf("leader list = %v, want %v", got, []string{"go", "rust"})
	}
}

func TestSnapshotIsAFrameOfTheLiveKeyspace(t *testing.T) {
	store := newSpeculativeStore(t)
	if err := store.Put("langs", &[]string{"go"}); err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	lines, err := store.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}

	rebuilt := newSpeculativeStore(t)
	if err := rebuilt.ReplaceWith(lines); err != nil {
		t.Fatalf("ReplaceWith() error = %v", err)
	}
	if got := stored(t, rebuilt, "langs"); !slices.Equal(got, []string{"go"}) {
		t.Fatalf("rebuilt list = %v, want %v", got, []string{"go"})
	}
}

func stored(t *testing.T, store *Store, key string) []string {
	t.Helper()

	value, err := store.Get(key)
	if err != nil {
		t.Fatalf("Get(%q) error = %v", key, err)
	}

	list, ok := value.(*[]string)
	if !ok {
		t.Fatalf("Get(%q) = %T, want *[]string", key, value)
	}

	return *list
}
