package kvs

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// damageLog is a log of a snapshot and three writes after it, with the keyspace as each write left it.
// Every write moves an amount between two keys, so half of one shows as a sum that is off.
type damageLog struct {
	data []byte
	// ends holds where the batch of each write ends, after the end of the snapshot and its seal.
	ends   []int
	states []map[string]string
}

func newDamageLog(t testing.TB) damageLog {
	t.Helper()

	dir := t.TempDir()
	path := filepath.Join(dir, logName)
	store := openTestStore(t, dir)
	balances := map[string]string{"a": "100", "b": "000"}
	move := func(a, b string) {
		balances["a"], balances["b"] = a, b
		if err := store.Write(func(tx *Tx) error {
			tx.Set("a", Entry{Value: a})
			tx.Set("b", Entry{Value: b})

			return nil
		}); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
	}
	move("100", "000")
	if err := store.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// Opening it again turns the first write into the snapshot.
	store = openTestStore(t, dir)
	var made damageLog
	note := func() {
		//nolint:gosec // The path is the test's own temporary directory.
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile() error = %v", err)
		}
		made.data = data
		made.ends = append(made.ends, len(data))
		made.states = append(made.states, maps.Clone(balances))
	}
	note()
	for _, amounts := range [][2]string{{"070", "030"}, {"050", "050"}, {"000", "100"}} {
		move(amounts[0], amounts[1])
		note()
	}

	return made
}

// replayBytes is a restart on a log holding data, without the rewrite that would follow.
func replayBytes(t testing.TB, dir string, data []byte) (map[string]string, error) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(dir, logName), data, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	lg, err := openLog(dir)
	if err != nil {
		t.Fatalf("openLog() error = %v", err)
	}
	defer func() { _ = lg.file.Close() }()

	store := NewStore()
	store.codec = StringCodec{}
	if err := store.writeLocked(func(tx *Tx) error { return lg.replay(tx.restore) }); err != nil {
		return nil, err
	}

	state := map[string]string{}
	for key, entry := range store.data {
		state[key], _ = entry.Value.(string)
	}

	return state, nil
}

// A log cut anywhere is what a crash leaves. Whole writes come back, up to the cut. An empty log is a new
// one, and a cut before the end of the snapshot is no crash, because that was on disk before it became
// the log.
func TestALogCutAnywhereLosesOnlyTheLastWrite(t *testing.T) {
	made, dir := newDamageLog(t), t.TempDir()
	for cut := 1; cut <= len(made.data); cut++ {
		got, err := replayBytes(t, dir, made.data[:cut])
		if cut < made.ends[0] {
			if err == nil {
				t.Errorf("cut at %d, inside the snapshot: replay = %v, want a refusal", cut, got)
			}

			continue
		}

		whole := 0
		for whole+1 < len(made.ends) && made.ends[whole+1] <= cut {
			whole++
		}
		if err != nil || !maps.Equal(got, made.states[whole]) {
			t.Errorf("cut at %d: replay = %v, %v, want %v", cut, got, err, made.states[whole])
		}
	}
}

// Damage to a write that others followed is damage to something acknowledged, whatever byte it hits. In
// the last write it cannot be told from a crash.
func TestADamagedByteIsNeverReadAsData(t *testing.T) {
	made, dir := newDamageLog(t), t.TempDir()
	last := made.ends[len(made.ends)-2]
	before := made.states[len(made.states)-2]

	damages := map[string]func(data []byte, at int){
		"a flipped bit":  func(data []byte, at int) { data[at] ^= 1 << (at % 8) },
		"a flipped byte": func(data []byte, at int) { data[at] ^= 0xff },
		// Pages reach the disk in any order, so a crash can leave a hole with data behind it.
		"a hole": func(data []byte, at int) { clear(data[at:min(at+batchHeaderSize, len(data))]) },
	}
	for name, damage := range damages {
		for at := range made.data {
			data := bytes.Clone(made.data)
			damage(data, at)
			if bytes.Equal(data, made.data) {
				continue
			}

			got, err := replayBytes(t, dir, data)
			switch {
			case at < last && err == nil:
				t.Errorf("%s at %d of %d: replay = %v, want a refusal", name, at, len(data), got)
			case at >= last && (err != nil || !maps.Equal(got, before)):
				t.Errorf("%s at %d, in the last write: replay = %v, %v, want %v", name, at, got, err, before)
			}
		}
	}
}

// The refusal has to leave everything as it is, or the next start finds the damage gone and the data too.
func TestOpenRefusesADamagedLogAndLeavesIt(t *testing.T) {
	made, dir := newDamageLog(t), t.TempDir()
	path := filepath.Join(dir, logName)
	damaged := bytes.Clone(made.data)
	damaged[made.ends[1]-3] ^= 1
	if err := openTestStore(t, dir).Close(); err != nil { // It has stamped the format.
		t.Fatalf("Close() error = %v", err)
	}
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	for range 2 {
		if store, err := Open(dir, nil); err == nil {
			_ = store.Close()
			t.Fatal("Open() error = nil, want a refusal")
		} else if !strings.Contains(err.Error(), "is damaged "+strconv.Itoa(made.ends[0])+" bytes in") {
			t.Fatalf("Open() error = %v, want it to say where the damage is", err)
		}
		//nolint:gosec // The path is the test's own temporary directory.
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, damaged) {
			t.Fatalf("the log changed: %d bytes, %v, want the %d as they were", len(got), err, len(damaged))
		}
	}

	// The way out that the error names: cut the file where the damage starts.
	if err := os.Truncate(path, int64(made.ends[0])); err != nil {
		t.Fatalf("Truncate() error = %v", err)
	}
	if got, err := openTestStore(t, dir).Get("a"); err != nil || got != made.states[0]["a"] {
		t.Errorf("Get() after cutting the log = %v, %v, want %v", got, err, made.states[0]["a"])
	}
}

// Whatever a log holds, reading it must end in a keyspace or an error.
func FuzzReplay(f *testing.F) {
	made := newDamageLog(f)
	f.Add(made.data)
	f.Add(made.data[:made.ends[1]+7])
	f.Add([]byte(`{"op":"set","key":"a","value":"MQ=="}` + "\n" + `{"op":"del","key":"a"}`))
	f.Add(append(batchHeader(nil), batchHeader([]byte("x"))...))

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = replayBytes(t, t.TempDir(), data)
	})
}
