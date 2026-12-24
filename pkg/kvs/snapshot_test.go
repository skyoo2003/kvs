package kvs

import (
	"iter"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// deltaCodec is mutableCodec for a store that logs changes: a delta is the items added at the end, after
// the oldest is dropped if there are more than keepItems.
type deltaCodec struct{ mutableCodec }

const keepItems = 5

func (deltaCodec) ApplyDelta(value interface{}, delta []byte) (interface{}, error) {
	list, ok := value.(*[]string)
	if !ok {
		return nil, ErrUnsupportedValue
	}
	appendAndTrim(list, string(delta))

	return list, nil
}

func appendAndTrim(list *[]string, item string) {
	*list = append(*list, item)
	if len(*list) > keepItems {
		*list = slices.Delete(*list, 0, 1)
	}
}

// push appends to the stored list in place, the way the RESP list commands do.
func push(t *testing.T, store *Store, key, item string) {
	t.Helper()

	if err := store.Write(func(tx *Tx) error {
		entry, ok := tx.Get(key)
		if !ok {
			entry.Value = &[]string{}
		}
		list, _ := entry.Value.(*[]string)
		*list = append(*list, item)
		tx.Set(key, entry)

		return nil
	}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
}

func rebuild(t *testing.T, records iter.Seq2[[]byte, error]) *Store {
	t.Helper()

	var lines [][]byte
	for line, err := range records {
		if err != nil {
			t.Fatalf("records error = %v", err)
		}
		lines = append(lines, line)
	}
	rebuilt := newSpeculativeStore(t)
	if err := rebuilt.ReplaceWith(lines); err != nil {
		t.Fatalf("ReplaceWith() error = %v", err)
	}

	return rebuilt
}

// What a snapshot yields is the moment it was taken, however late it is read and whatever has been
// written since, in place or not.
func TestFreezeIsUnmovedByLaterWrites(t *testing.T) {
	store := newSpeculativeStore(t)
	for _, key := range []string{"changed", "deleted", "renamed"} {
		push(t, store, key, "old")
	}

	first, releaseFirst, err := store.Freeze()
	if err != nil {
		t.Fatalf("Freeze() error = %v", err)
	}
	defer releaseFirst()
	push(t, store, "changed", "between")

	second, releaseSecond, err := store.Freeze()
	if err != nil {
		t.Fatalf("second Freeze() error = %v", err)
	}
	push(t, store, "changed", "new")
	push(t, store, "added", "new")
	if err := store.Write(func(tx *Tx) error {
		tx.Delete("deleted")
		entry, _ := tx.Get("renamed")
		tx.Set("moved", entry)
		tx.Delete("renamed")

		return nil
	}); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	push(t, store, "moved", "new")

	for name, tt := range map[string]struct {
		records iter.Seq2[[]byte, error]
		changed []string
	}{
		"first":  {first, []string{"old"}},
		"second": {second, []string{"old", "between"}},
	} {
		rebuilt := rebuild(t, tt.records)
		if got := stored(t, rebuilt, "changed"); !slices.Equal(got, tt.changed) {
			t.Errorf("%s snapshot holds %v, want %v", name, got, tt.changed)
		}
		for _, key := range []string{"deleted", "renamed"} {
			if got := stored(t, rebuilt, key); !slices.Equal(got, []string{"old"}) {
				t.Errorf("%s snapshot holds %q = %v, want [old]", name, key, got)
			}
		}
		if got := rebuilt.tracked(); got != 3 {
			t.Errorf("%s snapshot holds %d keys, want 3", name, got)
		}
	}

	// And the store itself went on as if nobody had been looking.
	if got, want := stored(t, store, "changed"), []string{"old", "between", "new"}; !slices.Equal(got, want) {
		t.Errorf("stored list = %v, want %v", got, want)
	}
	releaseSecond()
	releaseSecond()
	push(t, store, "changed", "later")
	if got := rebuild(t, first); !slices.Equal(stored(t, got, "changed"), []string{"old"}) {
		t.Error("releasing the second snapshot let a write reach the first")
	}
}

// Writers keep changing containers in place while snapshots are being encoded, which the race detector
// would object to if the two ever shared one.
func TestFreezeWhileWriting(t *testing.T) {
	store := newSpeculativeStore(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for writer := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					push(t, store, "list-"+strconv.Itoa((writer+i)%8), "x")
				}
			}
		})
	}

	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); {
		if _, err := store.Snapshot(); err != nil {
			t.Fatalf("Snapshot() error = %v", err)
		}
	}
	close(stop)
	wg.Wait()

	if store.snapshots != 0 || store.thawed != nil {
		t.Fatalf("after every snapshot was released: %d open, %d keys thawed, want none", store.snapshots, len(store.thawed))
	}
}
