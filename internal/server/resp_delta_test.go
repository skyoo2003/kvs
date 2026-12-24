package server

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

// openServed opens the store in dir and serves it. closing stops both, and is safe to repeat.
func openServed(t *testing.T, dir string) (store *kvs.Store, client *redis.Client, closing func()) {
	t.Helper()

	store, err := OpenStore(Config{DataDir: dir})
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	client, stop := serveRESP(t, store)
	closing = func() {
		stop()
		if err := store.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}
	t.Cleanup(closing)

	return store, client, closing
}

// everything renders the whole keyspace, revisions and expiries included.
func everything(t *testing.T, store *kvs.Store) string {
	t.Helper()

	var lines []string
	if err := store.Read(func(tx *kvs.ReadTx) error {
		for _, key := range tx.SortedKeys() {
			entry, ok := tx.Get(key)
			if !ok {
				continue
			}
			lines = append(lines, fmt.Sprintf("%s rev=%d/%d expires=%d %s", key,
				entry.CreateRevision, entry.ModRevision, entry.ExpiresAt.UnixMilli(), respFingerprint(entry.Value)))
		}

		return nil
	}); err != nil {
		t.Fatalf("Read() error = %v", err)
	}

	return strings.Join(lines, "\n")
}

// randomCommand picks a command that changes a collection, or one that moves whole keys around under
// it. The names are few, so that commands meet on the same key and elements repeat.
func randomCommand(random *rand.Rand) []any {
	kind := []string{"list", "hash", "set", "zset"}[random.IntN(4)]
	key, other := kind+strconv.Itoa(random.IntN(3)), kind+strconv.Itoa(random.IntN(3))
	item := func() string { return "e" + strconv.Itoa(random.IntN(12)) }
	small := func() int { return random.IntN(7) - 3 }

	if random.IntN(5) == 0 {
		return [][]any{
			{"DEL", key}, {"RENAME", key, other}, {"COPY", key, other, "REPLACE"},
			{"EXPIRE", key, 1000 + random.IntN(1000)}, {"PERSIST", key}, {"SET", key, "text"},
		}[random.IntN(6)]
	}

	switch kind {
	case "list":
		return [][]any{
			{"RPUSH", key, item(), item()}, {"LPUSH", key, item(), item()}, {"RPUSHX", key, item()},
			{"LPOP", key}, {"RPOP", key, 1 + random.IntN(3)}, {"LSET", key, small(), item()},
			{"LTRIM", key, small(), small()}, {"LREM", key, small(), item()},
		}[random.IntN(8)]
	case "hash":
		return [][]any{
			{"HSET", key, item(), item(), item(), item()}, {"HSETNX", key, item(), item()},
			{"HDEL", key, item(), item()}, {"HINCRBY", key, "n", small()}, {"HINCRBYFLOAT", key, "f", 0.5},
		}[random.IntN(5)]
	case "set":
		return [][]any{{"SADD", key, item(), item()}, {"SREM", key, item(), item()}, {"SPOP", key, 1}}[random.IntN(3)]
	default:
		return [][]any{
			{"ZADD", key, small(), item(), small(), item()}, {"ZADD", key, "GT", small(), item()},
			{"ZREM", key, item(), item()}, {"ZINCRBY", key, 0.5, item()},
		}[random.IntN(4)]
	}
}

// The log holds changes rather than values, so what matters is that replaying them ends up where memory
// did, whatever they were and however they were grouped.
func TestDeltasReplayToWhatMemoryHeld(t *testing.T) {
	for seed := range uint64(4) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			t.Parallel()

			random := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // A repeatable sequence, not a secret.
			dir := t.TempDir()
			ctx := t.Context()

			for round := range 3 {
				store, client, closing := openServed(t, dir)
				for range 120 {
					// Errors are part of it: a WRONGTYPE in the middle of a transaction leaves the rest standing.
					if random.IntN(3) > 0 {
						_ = client.Do(ctx, randomCommand(random)...).Err()

						continue
					}
					_, _ = client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
						for range 2 + random.IntN(6) {
							pipe.Do(ctx, randomCommand(random)...)
						}

						return nil
					})
				}

				want := everything(t, store)
				closing()
				log, err := os.ReadFile(filepath.Join(dir, "kvs.log")) //nolint:gosec // The test's own directory.
				if err != nil {
					t.Fatalf("ReadFile() error = %v", err)
				}
				if !strings.Contains(string(log), `"op":"delta"`) {
					t.Fatal("the log holds no delta, so this proves nothing")
				}

				reopened, _, closing := openServed(t, dir)
				if got := everything(t, reopened); got != want {
					t.Fatalf("round %d after a restart:\n%s\nwant:\n%s", round, got, want)
				}
				closing()
			}
		})
	}
}

// Adding to a large collection should cost what is added, not what is there.
func TestAChangeToALargeListIsLoggedSmall(t *testing.T) {
	dir := t.TempDir()
	_, client, _ := openServed(t, dir)

	items := make([]any, 10_000)
	for i := range items {
		items[i] = "item-" + strconv.Itoa(i)
	}
	mustRESP(t, "RPUSH", client.RPush(t.Context(), "big", items...).Err())
	size := func() int64 {
		info, err := os.Stat(filepath.Join(dir, "kvs.log"))
		if err != nil {
			t.Fatalf("Stat() error = %v", err)
		}

		return info.Size()
	}

	before := size()
	mustRESP(t, "RPUSH", client.RPush(t.Context(), "big", "one more").Err())
	if grew := size() - before; grew > 200 {
		t.Errorf("one more item added %d bytes to the log, want at most 200", grew)
	}
}

// What JSON cannot carry faithfully must not reach the log as a delta. The log is behind memory on
// such a key already, and a change made to the wrong value could stop the next start altogether.
func TestDeltasStayAwayFromWhatTheLogCannotHold(t *testing.T) {
	dir := t.TempDir()
	store, client, closing := openServed(t, dir)
	ctx := t.Context()

	// Infinity has no JSON form, so this fails although memory has taken it.
	mustRESP(t, "ZADD", client.ZAdd(ctx, "scores", redis.Z{Score: 1, Member: "a"}).Err())
	if err := client.Do(ctx, "ZADD", "scores", "inf", "b").Err(); err == nil {
		t.Fatal("ZADD of infinity error = nil; if the log can hold it now, this test needs another value")
	}
	mustRESP(t, "ZREM", client.ZRem(ctx, "scores", "b").Err())
	mustRESP(t, "ZADD", client.ZAdd(ctx, "scores", redis.Z{Score: 3, Member: "c"}).Err())
	// And a new key the log has never heard of.
	_ = client.Do(ctx, "ZADD", "fresh", "inf", "b").Err()
	_ = client.Do(ctx, "ZADD", "fresh", "1", "a").Err()
	mustRESP(t, "ZREM", client.ZRem(ctx, "fresh", "b").Err())
	want := everything(t, store)

	// Two names that JSON makes one.
	mustRESP(t, "RPUSH", client.RPush(ctx, "\xff", "1", "2", "3").Err())
	mustRESP(t, "RPUSH", client.RPush(ctx, "\xfe", "1").Err())
	mustRESP(t, "LPOP", client.LPopCount(ctx, "\xff", 2).Err())
	mustRESP(t, "DEL", client.Del(ctx, "\xff", "\xfe").Err())
	closing()

	reopened, _, _ := openServed(t, dir)
	if got := everything(t, reopened); got != want {
		t.Errorf("after a restart:\n%s\nwant:\n%s", got, want)
	}
}

// A key can expire between a change to it and the restart that replays the change.
func TestADeltaToAnExpiredKeyIsDropped(t *testing.T) {
	dir := t.TempDir()
	_, client, closing := openServed(t, dir)
	ctx := t.Context()

	mustRESP(t, "RPUSH", client.RPush(ctx, "brief", "a").Err())
	mustRESP(t, "PEXPIRE", client.PExpire(ctx, "brief", 100*time.Millisecond).Err())
	mustRESP(t, "RPUSH", client.RPush(ctx, "brief", "b").Err())
	closing()
	time.Sleep(110 * time.Millisecond)

	_, client, _ = openServed(t, dir)
	mustRESP(t, "RPUSH", client.RPush(ctx, "brief", "c").Err())
	if got := client.LRange(ctx, "brief", 0, -1).Val(); len(got) != 1 || got[0] != "c" {
		t.Errorf("LRANGE = %v, want [c]", got)
	}
}
