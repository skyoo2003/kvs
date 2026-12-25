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
	// Half of them are not UTF-8.
	const names = "abcdef\xfa\xfb\xfc\xfd\xfe\xff"
	item := func() string { at := random.IntN(len(names)); return "e" + names[at:at+1] }
	small := func() int { return random.IntN(7) - 3 }

	if random.IntN(5) == 0 {
		return [][]any{
			{"DEL", key}, {"RENAME", key, other}, {"COPY", key, other, "REPLACE"},
			{"EXPIRE", key, 1000 + random.IntN(1000)}, {"PERSIST", key}, {"SET", key, "text"},
			{"EXPIRE", key, 1000 + random.IntN(1000), []string{"NX", "XX", "GT", "LT"}[random.IntN(4)]},
		}[random.IntN(7)]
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
			{"HMSET", key, item(), item()},
		}[random.IntN(6)]
	case "set":
		return [][]any{{"SADD", key, item(), item()}, {"SREM", key, item(), item()}, {"SPOP", key, 1}}[random.IntN(3)]
	default:
		return [][]any{
			{"ZADD", key, small(), item(), small(), item()}, {"ZADD", key, "GT", small(), item()},
			{"ZREM", key, item(), item()}, {"ZINCRBY", key, 0.5, item()}, {"ZADD", key, "-inf", item()},
			{"ZREMRANGEBYSCORE", key, small(), "(2"}, {"ZPOPMIN", key, random.IntN(3)},
		}[random.IntN(7)]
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

// A limiter calls these on every request, and most calls find nothing to do.
func TestCommandsThatChangeNothingLogNothing(t *testing.T) {
	dir := t.TempDir()
	store, client, _ := openServed(t, dir)
	for _, command := range [][]any{
		{"ZADD", "z", 5, "m"}, {"EXPIRE", "z", 100}, {"SET", "forever", "v"},
	} {
		mustRESP(t, fmt.Sprintf("%q", command), client.Do(t.Context(), command...).Err())
	}
	logged := func() string {
		log, err := os.ReadFile(filepath.Join(dir, "kvs.log")) //nolint:gosec // The test's own directory.
		mustRESP(t, "ReadFile", err)

		return string(log)
	}

	want, wantLog := everything(t, store), logged()
	for _, command := range [][]any{
		{"ZREMRANGEBYSCORE", "z", "-inf", "(5"}, {"ZREMRANGEBYSCORE", "none", "-inf", "+inf"},
		{"ZPOPMIN", "z", 0}, {"ZPOPMIN", "none"}, {"EXPIRE", "z", 50, "NX"}, {"EXPIRE", "z", 50, "GT"},
		{"EXPIRE", "z", 200, "LT"}, {"EXPIRE", "forever", 50, "XX"}, {"EXPIRE", "forever", 50, "GT"},
	} {
		mustRESP(t, fmt.Sprintf("%q", command), client.Do(t.Context(), command...).Err())
	}
	if got := everything(t, store); got != want {
		t.Errorf("the keyspace is now:\n%s\nwant:\n%s", got, want)
	}
	if got := logged(); got != wantLog {
		t.Errorf("the log grew by %q", strings.TrimPrefix(got, wantLog))
	}
}

// A cluster is sent whole values, so what a follower holds says whether every change was recorded. The
// two stores are driven the way internal/cluster does it, without the elections a loaded machine upsets.
func TestCollectionCommandsReachAFollower(t *testing.T) {
	leader, err := OpenStore(Config{})
	mustRESP(t, "OpenStore", err)
	follower, err := OpenStore(Config{})
	mustRESP(t, "OpenStore", err)

	leader.SetReplicator(func(fn func(tx *kvs.Tx) error) (int64, error) {
		lines, err := leader.Speculate(fn)
		if err != nil || len(lines) == 0 {
			return leader.Revision(), err
		}
		rev := leader.Revision() + 1
		if _, err := follower.ApplyReplicated(rev, lines); err != nil {
			return 0, err
		}

		return leader.ApplyReplicated(rev, lines)
	})

	client, stop := serveRESP(t, leader)
	t.Cleanup(stop)
	ctx := t.Context()
	for _, command := range [][]any{
		{"HMSET", "h", "a", 1, "b", 2}, {"EXPIRE", "h", 100, "NX"}, {"EXPIRE", "h", 200, "GT"},
		{"ZADD", "z", 1, "a", 2, "b", 3, "c", 4, "d"}, {"ZREMRANGEBYSCORE", "z", "-inf", "(2"}, {"ZPOPMIN", "z"},
		{"ZADD", "gone", 1, "a"}, {"ZPOPMIN", "gone", 5}, {"ZADD", "gone2", 1, "a"}, {"ZREMRANGEBYSCORE", "gone2", 1, 1},
	} {
		mustRESP(t, fmt.Sprintf("%q", command), client.Do(ctx, command...).Err())
	}
	random := rand.New(rand.NewPCG(1, 0)) //nolint:gosec // A repeatable sequence, not a secret.
	for range 200 {
		_ = client.Do(ctx, randomCommand(random)...).Err()
	}

	want := everything(t, leader)
	for _, held := range []string{"h rev", "z rev"} {
		if !strings.Contains(want, held) {
			t.Fatalf("the leader holds no %q:\n%s", held, want)
		}
	}
	if strings.Contains(want, "gone") {
		t.Errorf("an emptied sorted set is still there:\n%s", want)
	}
	if got := everything(t, follower); got != want {
		t.Errorf("the follower holds:\n%s\nwant:\n%s", got, want)
	}
}

// The log is JSON, whose strings are UTF-8 and whose numbers are finite. Redis promises neither, for a
// key, a value or a name inside a collection, whether the log takes it whole or as a change.
func TestBytesAndInfinitiesSurviveARestart(t *testing.T) {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	const a, b, c = "\xff", "\xfe", "\U0010ffff"

	dir := t.TempDir()
	store, client, closing := openServed(t, dir)
	for _, command := range [][]any{
		{"SET", "all", all}, {"SET", a, "1"}, {"SET", b, "2"}, {"SET", "gone" + a, "x"}, {"DEL", "gone" + a},
		{"RPUSH", "list", all, "x"}, {"RPUSH", "list", a, b, c}, {"LSET", "list", 1, b}, {"LPUSH", "list", b},
		{"HSET", "hash", a, b, b, a, "plain", c}, {"HSET", "hash", c, a}, {"HDEL", "hash", b},
		{"SADD", "set", a, b, "plain"}, {"SADD", "set", c}, {"SREM", "set", b},
		{"ZADD", "zset", 1, a, 2, b, "inf", "top"}, {"ZADD", "zset", "-inf", c}, {"ZREM", "zset", b},
		{"ZADD", "zset2", 1, "x"}, {"ZINCRBY", "zset2", "-inf", "x"}, {"ZADD", "zset2", 3, "y"},
		{"RPUSH", "key" + a, "1"}, {"RPUSH", "key" + b, "2"}, {"RPUSH", "key" + a, "3"},
	} {
		mustRESP(t, fmt.Sprintf("%q", command), client.Do(t.Context(), command...).Err())
	}
	want := everything(t, store)
	closing()

	// The second restart reads what the first one rewrote.
	for range 2 {
		reopened, _, closing := openServed(t, dir)
		if got := everything(t, reopened); got != want {
			t.Fatalf("after a restart:\n%q\nwant:\n%q", got, want)
		}
		closing()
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
