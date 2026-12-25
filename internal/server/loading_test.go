package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/skyoo2003/kvs/api/kvsv1"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

// newLoadingStore is the store of a follower that has started and not caught up.
func newLoadingStore() *kvs.Store {
	store := kvs.NewStore()
	store.SetLoading(true)
	store.SetReplicator(func(func(*kvs.Tx) error) (int64, error) {
		return 0, &kvs.NotLeaderError{Leader: "127.0.0.1:6381"}
	})

	return store
}

func TestALoadingNodeRefusesReadsOverRESP(t *testing.T) {
	const (
		loading = "-LOADING kvs is catching up with its cluster" + respCRLF
		moved   = "-MOVED 0 127.0.0.1:6381" + respCRLF
	)

	store := newLoadingStore()
	server := NewRESPServer(store, "")
	server.SetCluster(&fakeCluster{leaderID: "127.0.0.1:6381"})
	client := newRESPClientTo(t, server)

	for _, command := range []string{
		"GET k", "MGET k", "EXISTS k", "TYPE k", "TTL k", "PTTL k", "STRLEN k", "GETRANGE k 0 1",
		"DBSIZE", "KEYS *", "SCAN 0", "RANDOMKEY",
		"HGET k f", "HGETALL k", "HLEN k", "HMGET k f", "HEXISTS k f", "HSCAN k 0",
		"LRANGE k 0 -1", "LLEN k", "LINDEX k 0",
		"SMEMBERS k", "SISMEMBER k m", "SCARD k", "SRANDMEMBER k", "SUNION k", "SSCAN k 0",
		"ZSCORE k m", "ZMSCORE k m", "ZCARD k", "ZCOUNT k 0 1", "ZRANGE k 0 -1", "ZRANGEBYSCORE k 0 1", "ZRANK k m",
		"ZSCAN k 0",
	} {
		client.do(loading, strings.Fields(command)...)
	}

	// These go to the leader wherever they are sent.
	client.do(moved, "SET", "k", "v")
	client.do(moved, "EVAL", "return redis.call('GET', KEYS[1])", "1", "k")
	client.do("+OK"+respCRLF, "MULTI")
	client.do("+QUEUED"+respCRLF, "GET", "k")
	client.do(moved, "EXEC")

	// These say nothing about the data, and a cluster needs some of them to form.
	client.do("+PONG"+respCRLF, "PING")
	client.do("+OK"+respCRLF, "KVS.JOIN", "x", "127.0.0.1:7901")
	client.do("+OK"+respCRLF, "KVS.LEAVE", "x")

	store.SetLoading(false)
	client.do("$-1"+respCRLF, "GET", "k")
}

func TestInfoSaysThatANodeIsLoading(t *testing.T) {
	store := newLoadingStore()
	client := newRESPClient(t, store)

	for _, want := range []bool{true, false} {
		store.SetLoading(want)
		client.send("INFO")
		if info := client.readBulk(); strings.Contains(info, "loading:1") != want {
			t.Errorf("INFO with loading %v = %q", want, info)
		}
	}
}

func TestInfoSaysWhetherTheLogTakesWrites(t *testing.T) {
	for want, err := range map[string]error{"ok": nil, "err": errors.New("disk full")} {
		store := kvs.NewStore()
		store.SetReplicator(func(func(*kvs.Tx) error) (int64, error) { return 0, err })
		client := newRESPClient(t, store)

		client.send("INFO")
		if info := client.readBulk(); !strings.Contains(info, "aof_last_write_status:"+want+respCRLF) {
			t.Errorf("INFO with a log that answers %v = %q", err, info)
		}
	}
}

func TestALoadingNodeRefusesReadsOverHTTP(t *testing.T) {
	store := newLoadingStore()
	handler := NewHTTPHandler(store)

	for _, tt := range []struct {
		loading bool
		want    map[string]int
	}{
		{true, map[string]int{
			"/v1/keys/k": http.StatusServiceUnavailable, "/readyz": http.StatusServiceUnavailable, "/healthz": http.StatusOK,
		}},
		{false, map[string]int{"/v1/keys/k": http.StatusNotFound, "/readyz": http.StatusOK, "/healthz": http.StatusOK}},
	} {
		store.SetLoading(tt.loading)
		for path, want := range tt.want {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, newTestRequest(t, http.MethodGet, path, http.NoBody))
			if recorder.Code != want {
				t.Errorf("GET %s with loading %v = %d, want %d", path, tt.loading, recorder.Code, want)
			}
		}
	}
}

func TestALoadingNodeRefusesReadsOverGRPC(t *testing.T) {
	conn := dialBufconn(t, newLoadingStore())
	defer closeClientConn(t, conn)

	_, err := kvsv1.NewKVStoreClient(conn).Get(t.Context(), &kvsv1.GetRequest{Key: "k"})
	if status.Code(err) != codes.Unavailable {
		t.Errorf("Get() error = %v, want %v", err, codes.Unavailable)
	}
}
