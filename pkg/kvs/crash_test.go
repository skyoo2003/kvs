package kvs

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"
)

// crashEnv makes TestCrashWriter write. It does so in crashDir of its working directory.
const (
	crashEnv = "KVS_CRASH_TEST"
	crashDir = "data"
)

// crashWriters write at the same time, so that their writes share flushes.
const crashWriters = 8

// TestCrashWriter is the process the test below kills. Each writer keeps two keys at the same number in one
// transaction, and prints the number once it is acknowledged.
func TestCrashWriter(t *testing.T) {
	if os.Getenv(crashEnv) == "" {
		t.Skip("it is run by TestAcknowledgedWritesSurviveAKill")
	}

	store, err := Open(crashDir, nil)
	if err != nil {
		fmt.Println("open:", err)
		os.Exit(1)
	}
	go func() {
		// Nonstop, since a rewrite is over in no time with so few keys.
		for {
			store.compact(store.lg)
		}
	}()

	var group sync.WaitGroup
	for writer := range crashWriters {
		group.Go(func() {
			for number := crashNumber(store, writer, "a") + 1; ; number++ {
				if err := store.Write(func(tx *Tx) error {
					tx.Set(crashKey(writer, "a"), Entry{Value: strconv.Itoa(number)})
					tx.Set(crashKey(writer, "b"), Entry{Value: strconv.Itoa(number)})

					return nil
				}); err != nil {
					fmt.Println("write:", err)
					os.Exit(1)
				}
				fmt.Printf("ok %d %d\n", writer, number)
			}
		})
	}
	group.Wait()
}

func crashKey(writer int, side string) string {
	return fmt.Sprintf("%d-%s", writer, side)
}

func crashNumber(store *Store, writer int, side string) int {
	value, err := store.Get(crashKey(writer, side))
	if err != nil {
		return 0
	}
	text, _ := value.(string)
	number, _ := strconv.Atoi(text)

	return number
}

// Killed at any moment, the rewrite of the log included, a store comes back with every write it acknowledged
// and with no transaction half done.
func TestAcknowledgedWritesSurviveAKill(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, crashDir)
	acked := make([]int, crashWriters)

	for round := range 15 {
		ctx, kill := context.WithCancel(t.Context())
		//nolint:gosec // It runs this very test binary.
		child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCrashWriter$")
		child.Dir, child.Env = parent, append(os.Environ(), crashEnv+"=1")
		out, err := child.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe() error = %v", err)
		}
		if err = child.Start(); err != nil {
			t.Fatalf("Start() error = %v", err)
		}

		started := false
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			var writer, number int
			if n, _ := fmt.Sscanf(lines.Text(), "ok %d %d", &writer, &number); n != 2 {
				// A line the kill cut short is no acknowledgment either.
				if ctx.Err() == nil {
					t.Errorf("the writer said %q", lines.Text())
				}

				continue
			}
			if !started {
				started = true
				//nolint:gosec // When to kill it is no secret.
				time.AfterFunc(time.Duration(rand.IntN(100_000))*time.Microsecond, kill)
			}
			acked[writer] = max(acked[writer], number)
		}
		_ = child.Wait() // It was killed.
		kill()

		store, err := Open(dir, nil)
		if err != nil {
			t.Fatalf("round %d: Open() after a kill error = %v", round, err)
		}
		for writer := range crashWriters {
			a, b := crashNumber(store, writer, "a"), crashNumber(store, writer, "b")
			if a != b || a < acked[writer] {
				t.Errorf("round %d: writer %d has %d and %d, and %d was acknowledged", round, writer, a, b, acked[writer])
			}
		}
		if err = store.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}
	t.Logf("last acknowledged: %v", acked)
}

// lossyFile keeps apart what a Sync has covered, because a kill leaves the rest in the page cache and
// losing power does not.
type lossyFile struct {
	logFile

	mu      sync.Mutex
	written []byte
	synced  int
}

func (f *lossyFile) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.written = append(f.written, p...)

	return f.logFile.Write(p)
}

func (f *lossyFile) Sync() error {
	f.mu.Lock()
	covered := len(f.written)
	f.mu.Unlock()

	// Where syncing costs nothing, the log would grow by megabytes between two rounds.
	time.Sleep(time.Millisecond)
	err := f.logFile.Sync()

	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced = covered

	return err
}

// losePower is what is left of the file: all that was synced, and any part of what was not. A page of that
// may be missing while a later one made it.
func (f *lossyFile) losePower() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	left := append([]byte(nil), f.written...)
	loose := left[f.synced:]
	if len(loose) == 0 {
		return left
	}
	//nolint:gosec // What gets lost is no secret.
	cut, hole := rand.IntN(len(loose)+1), rand.IntN(len(loose))
	clear(loose[hole:min(hole+64, len(loose))])

	return left[:f.synced+cut]
}

func TestAcknowledgedWritesSurvivePowerLoss(t *testing.T) {
	// Nearly every round cuts a write short, and each says so.
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	store := openTestStore(t, t.TempDir())
	before, err := os.ReadFile(store.lg.path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	file := &lossyFile{logFile: store.lg.file, written: before, synced: len(before)}
	store.lg.file = file
	store.lg.floor = math.MaxInt64 // A rewrite would go on in a file that nothing here watches.

	var (
		mu    sync.Mutex
		acked = make([]int, crashWriters)
		stop  = make(chan struct{})
		group sync.WaitGroup
	)
	for writer := range crashWriters {
		group.Go(func() {
			for number := 1; ; number++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := store.Write(func(tx *Tx) error {
					tx.Set(crashKey(writer, "a"), Entry{Value: strconv.Itoa(number)})
					tx.Set(crashKey(writer, "b"), Entry{Value: strconv.Itoa(number)})

					return nil
				}); err != nil {
					t.Errorf("Write() error = %v", err)

					return
				}
				mu.Lock()
				acked[writer] = number
				mu.Unlock()
			}
		})
	}
	defer group.Wait()
	defer close(stop)

	dir := t.TempDir()
	losePower := func() {
		// Held through the replay, where each writer stops once its write is done. The log would otherwise
		// grow faster than a slow machine replays it.
		mu.Lock()
		defer mu.Unlock()

		state, err := replayBytes(t, dir, file.losePower())
		if err != nil {
			t.Fatalf("replay after a power loss error = %v", err)
		}
		for writer, number := range acked {
			a, b := state[crashKey(writer, "a")], state[crashKey(writer, "b")]
			if got, _ := strconv.Atoi(a); a != b || got < number {
				t.Fatalf("writer %d has %q and %q, and %d was acknowledged", writer, a, b, number)
			}
		}
	}
	for range 200 {
		time.Sleep(time.Millisecond)
		losePower()
	}
}
