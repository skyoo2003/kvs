package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/skyoo2003/kvs/api/kvsv1"
	"github.com/skyoo2003/kvs/internal/cluster"
	"github.com/skyoo2003/kvs/internal/testport"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

// A write too large for a cluster has to read as a permanent error everywhere: a client sends it again if
// it looks like a redirect or an unknown outcome.
func TestAWriteTooLargeForAClusterIsAPlainError(t *testing.T) {
	const refused = "-ERR write too large: "
	part := strings.Repeat("x", 3<<20)

	store := kvs.NewStore()
	store.SetCodec(respCodec{})
	client := newRESPClient(t, store)
	// Before the cluster starts, so that the list is already over the limit in it.
	client.do(":4"+respCRLF, "RPUSH", "list", part, part, part, "last")
	client.do("+OK"+respCRLF, "SET", "greeting", "old")

	node, err := cluster.Start(cluster.Config{
		NodeID: "node", RaftAddr: testport.Addr(t), DataDir: t.TempDir(), Bootstrap: true, LogOutput: io.Discard,
	}, store)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() { _ = node.Close() })
	for deadline := time.Now().Add(hangTimeout); !node.IsLeader(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the node never became the leader")
		}
	}

	big := part + part + part
	for _, command := range [][]string{
		{"SET", "greeting", big},
		{"MSET", "greeting", part, "b", part, "c", part},
		{"EVAL", "redis.call('SET', KEYS[1], ARGV[1])", "1", "greeting", big},
		{"RPUSH", "list", "x"},
		{"EXPIRE", "list", "100"},
		{"RENAME", "list", "other"},
	} {
		if got := client.readLineFor(command...); !strings.HasPrefix(got, refused) {
			t.Errorf("%s answered %.80q, want %q", command[0], got, refused)
		}
	}
	client.do("+OK"+respCRLF, "MULTI")
	client.do("+QUEUED"+respCRLF, "SET", "small", "x")
	client.do("+QUEUED"+respCRLF, "SET", "greeting", big)
	if got := client.readLineFor("EXEC"); !strings.HasPrefix(got, refused) {
		t.Errorf("EXEC answered %.80q, want %q", got, refused)
	}

	recorder := httptest.NewRecorder()
	NewHTTPHandler(store).ServeHTTP(recorder,
		newTestRequest(t, http.MethodPut, "/v1/keys/greeting", strings.NewReader(`{"value":"`+big+`"}`)))
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("PUT status = %d, want %d: %s", recorder.Code, http.StatusRequestEntityTooLarge, recorder.Body)
	}

	conn := dialBufconn(t, store)
	defer closeClientConn(t, conn)
	// JSON writes each of these in six bytes, which is how a message gRPC accepts comes to be over the limit.
	_, err = kvsv1.NewKVStoreClient(conn).Put(t.Context(),
		&kvsv1.PutRequest{Key: "greeting", Value: strings.Repeat("<", len(part))})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("gRPC Put() error = %v, want %v", err, codes.InvalidArgument)
	}

	client.do("$3"+respCRLF+"old"+respCRLF, "GET", "greeting")
	client.do("*2"+respCRLF+"$-1"+respCRLF+"$-1"+respCRLF, "MGET", "b", "small")
	client.do(":4"+respCRLF, "LLEN", "list")
	client.do(":1"+respCRLF, "DEL", "list")
	client.do("+OK"+respCRLF, "SET", "greeting", "new")
}
