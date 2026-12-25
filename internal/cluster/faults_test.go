//go:build unix

package cluster_test

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anishathalye/porcupine"

	"github.com/skyoo2003/kvs/internal/resp"
	"github.com/skyoo2003/kvs/internal/server"
	"github.com/skyoo2003/kvs/internal/testport"
)

const nodeConfigEnv = "KVS_TEST_NODE_CONFIG"

// TestNodeProcess is one node of the cluster below, in a process of its own so that it can be killed and
// paused.
func TestNodeProcess(t *testing.T) {
	raw := os.Getenv(nodeConfigEnv)
	if raw == "" {
		t.Skip("it is run by TestSoakIsLinearizableUnderFaults")
	}

	var cfg server.Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	store, err := server.OpenStore(cfg)
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
	defer stop()
	if err := server.Run(ctx, cfg, store); err != nil {
		t.Fatalf("Run() error = %v", err)
	}
}

// Clients write and read a few keys while nodes are killed, paused, wiped and restarted all at once. Every
// answer they got has to fit one order of events in which each takes effect between its request and its
// reply. The reads go through EXEC with a write next to them, which is what the documentation says to do
// for a value that is certainly current. A plain GET would fail this test when a leader is paused.
func TestSoakIsLinearizableUnderFaults(t *testing.T) {
	soak, err := time.ParseDuration(flag.Lookup("soak").Value.String())
	if err != nil || soak == 0 {
		t.Skip("soak run is off; pass -soak <duration>, or run make soak")
	}

	c := &faultyCluster{t: t, started: time.Now()}
	for i := range 3 {
		c.nodes = append(c.nodes, &process{
			dir:  filepath.Join(t.TempDir(), strconv.Itoa(i)),
			resp: testport.Addr(t), raft: testport.Addr(t), http: testport.Addr(t), grpc: testport.Addr(t),
		})
	}
	c.start(c.nodes[0], "")
	c.settle(c.nodes[:1])
	for _, node := range c.nodes[1:] {
		c.start(node, c.nodes[0].resp)
	}
	c.settle(c.nodes)

	stop := make(chan struct{})
	var clients sync.WaitGroup
	for id := range 6 {
		clients.Go(func() { c.runClient(id, stop) })
	}

	faults := []struct {
		name   string
		inject func()
	}{
		{"kill a node", func() { c.kill(c.anyNode()) }},
		{"pause the leader", c.pauseLeader},
		{"kill every node", func() { c.kill(c.nodes...) }},
		{"wipe a node", func() { c.wipe(c.anyNode()) }},
	}
	counts := make(map[string]int)
	for round := 0; time.Since(c.started) < soak && !t.Failed(); round++ {
		time.Sleep(time.Second)
		fault := faults[round%len(faults)]
		fault.inject()
		c.settle(c.nodes)
		counts[fault.name]++
		c.epoch.Add(1)
	}
	close(stop)
	clients.Wait()

	c.check(counts)
}

type process struct {
	dir                    string
	resp, raft, http, grpc string
	cmd                    *exec.Cmd
}

type faultyCluster struct {
	t       *testing.T
	started time.Time
	nodes   []*process
	// epoch is part of every key. Checking gets slow when a key has a long history.
	epoch atomic.Int64
	// leader is the address that took the last write.
	leader atomic.Value

	mu      sync.Mutex
	history []porcupine.Operation
	unknown int
}

func (c *faultyCluster) start(node *process, join string) {
	c.t.Helper()

	cfg, err := json.Marshal(server.Config{
		HTTPAddr: node.http, GRPCAddr: node.grpc, RESPAddr: node.resp, RaftAddr: node.raft, NodeID: node.resp,
		DataDir: node.dir, JoinAddr: join,
	})
	if err != nil {
		c.t.Fatalf("Marshal() error = %v", err)
	}
	//nolint:gosec // It runs this very test binary.
	node.cmd = exec.CommandContext(c.t.Context(), os.Args[0], "-test.run=^TestNodeProcess$", "-test.timeout=0")
	node.cmd.Env = append(os.Environ(), nodeConfigEnv+"="+string(cfg))
	if err := node.cmd.Start(); err != nil {
		c.t.Fatalf("Start() error = %v", err)
	}
	c.t.Cleanup(func() { _ = node.cmd.Process.Kill() })
}

func (c *faultyCluster) anyNode() *process {
	return c.nodes[rand.IntN(len(c.nodes))] //nolint:gosec // Which node it hits is no secret.
}

func (c *faultyCluster) kill(nodes ...*process) {
	for _, node := range nodes {
		_ = node.cmd.Process.Kill()
	}
	for _, node := range nodes {
		_ = node.cmd.Wait()
	}
	time.Sleep(time.Second)
	for _, node := range nodes {
		c.start(node, "")
	}
}

// pauseLeader stops the leader for long enough that the others replace it. It wakes up in the belief that
// it still leads.
func (c *faultyCluster) pauseLeader() {
	for _, node := range c.nodes {
		if node.resp == c.leader.Load() {
			_ = node.cmd.Process.Signal(syscall.SIGSTOP)
			time.Sleep(4 * time.Second)
			_ = node.cmd.Process.Signal(syscall.SIGCONT)
		}
	}
}

// wipe replaces a node the way the documentation says to.
func (c *faultyCluster) wipe(node *process) {
	c.t.Helper()

	_ = node.cmd.Process.Kill()
	_ = node.cmd.Wait()
	if err := os.RemoveAll(node.dir); err != nil {
		c.t.Fatalf("RemoveAll() error = %v", err)
	}

	rest := make([]*process, 0, len(c.nodes)-1)
	for _, other := range c.nodes {
		if other != node {
			rest = append(rest, other)
		}
	}
	c.eventually("the wiped node to be removed", func() bool {
		for _, other := range rest {
			if _, err := ask(other.resp, []string{"KVS.LEAVE", node.resp}); err == nil {
				c.start(node, other.resp)

				return true
			}
		}

		return false
	})
}

// settle waits until the nodes take a write and all of them have it.
func (c *faultyCluster) settle(nodes []*process) {
	c.t.Helper()

	mark := strconv.FormatInt(time.Since(c.started).Nanoseconds(), 10)
	c.eventually("a write to be taken", func() bool {
		for _, node := range nodes {
			if _, err := ask(node.resp, []string{"SET", "settled", mark}); err == nil {
				c.leader.Store(node.resp)

				return true
			}
		}

		return false
	})
	for _, node := range nodes {
		c.eventually(node.resp+" to catch up", func() bool {
			got, err := ask(node.resp, []string{"GET", "settled"})

			return err == nil && got == mark
		})
	}
}

func (c *faultyCluster) eventually(what string, check func() bool) {
	c.t.Helper()

	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if check() {
			return
		}
	}
	c.t.Fatalf("timed out waiting for %s", what)
}

type access struct {
	key   string
	write bool
	value string
}

func (c *faultyCluster) runClient(id int, stop <-chan struct{}) {
	target := c.nodes[id%len(c.nodes)].resp
	var conn *client
	for number := 0; ; number++ {
		select {
		case <-stop:
			return
		default:
		}

		if conn == nil {
			var err error
			if conn, err = dial(target); err != nil {
				time.Sleep(20 * time.Millisecond)
				target = c.nodes[number%len(c.nodes)].resp

				continue
			}
		}

		//nolint:gosec // What a client does next is no secret.
		in := access{key: fmt.Sprintf("%d-%d", c.epoch.Load(), rand.IntN(3)), write: rand.IntN(2) == 0}
		unique := fmt.Sprintf("%d.%d", id, number)
		commands := [][]string{{"SET", in.key, unique}}
		if in.write {
			in.value = unique
		} else {
			commands = [][]string{{"MULTI"}, {"SET", "fence", unique}, {"GET", in.key}, {"EXEC"}}
		}

		call := time.Since(c.started)
		answer, err := conn.do(commands...)
		c.record(id, in, answer, err, call)

		var refusal errorReply
		switch {
		case err == nil:
			c.leader.Store(target)
		case errors.As(err, &refusal):
			conn.Close()
			conn = nil
			if _, leader, ok := strings.Cut(string(refusal), "MOVED 0 "); ok {
				target = leader
			} else {
				target = c.nodes[number%len(c.nodes)].resp
				time.Sleep(20 * time.Millisecond)
			}
		default:
			conn.Close()
			conn = nil
			target = c.nodes[number%len(c.nodes)].resp
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// record keeps what a client learned. A write with no clear answer may take effect at any later time, and
// a read without one says nothing.
func (c *faultyCluster) record(id int, in access, answer string, err error, call time.Duration) {
	op := porcupine.Operation{ClientId: id, Input: in, Output: answer, Call: int64(call)}
	op.Return = int64(time.Since(c.started))

	c.mu.Lock()
	defer c.mu.Unlock()

	if err != nil {
		var refusal errorReply
		refused := errors.As(err, &refusal) &&
			(strings.Contains(string(refusal), "MOVED") || strings.Contains(string(refusal), "CLUSTERDOWN"))
		if !in.write || refused {
			return
		}
		op.Return = int64(1) << 62
		c.unknown++
	}
	c.history = append(c.history, op)
}

func (c *faultyCluster) check(counts map[string]int) {
	c.t.Helper()

	model := porcupine.Model{
		Partition: func(history []porcupine.Operation) [][]porcupine.Operation {
			byKey := make(map[string][]porcupine.Operation)
			for _, op := range history {
				in, _ := op.Input.(access)
				byKey[in.key] = append(byKey[in.key], op)
			}
			parts := make([][]porcupine.Operation, 0, len(byKey))
			for _, part := range byKey {
				parts = append(parts, part)
			}

			return parts
		},
		Init: func() any { return "" },
		Step: func(state, input, output any) (bool, any) {
			in, _ := input.(access)
			if in.write {
				return true, in.value
			}

			return output == state, state
		},
		DescribeOperation: func(input, output any) string { return fmt.Sprintf("%+v -> %v", input, output) },
	}

	result, info := porcupine.CheckOperationsVerbose(model, c.history, 10*time.Minute)
	c.t.Logf("%d answers, %d writes with an unknown outcome, faults %v: %s", len(c.history), c.unknown, counts, result)
	if result != porcupine.Ok {
		path := filepath.Join(os.TempDir(), "kvs-history.html")
		_ = porcupine.VisualizePath(model, info, path)
		c.t.Errorf("the answers fit no single order (%s), see %s", result, path)
	}
}

// errorReply is an error the server answered, as opposed to no answer.
type errorReply string

func (e errorReply) Error() string { return string(e) }

type client struct {
	net.Conn
	reader *bufio.Reader
}

const answerTimeout = 2 * time.Second

func dial(addr string) (*client, error) {
	conn, err := (&net.Dialer{Timeout: answerTimeout}).Dial("tcp", addr)
	if err != nil {
		return nil, err
	}

	return &client{Conn: conn, reader: bufio.NewReader(conn)}, nil
}

func (c *client) Close() { _ = c.Conn.Close() }

func ask(addr string, command []string) (string, error) {
	c, err := dial(addr)
	if err != nil {
		return "", err
	}
	defer c.Close()

	return c.do(command)
}

// do sends the commands together and returns the last bulk or line of the last reply.
func (c *client) do(commands ...[]string) (string, error) {
	_ = c.SetDeadline(time.Now().Add(answerTimeout))
	writer := resp.NewWriter(c)
	for _, command := range commands {
		if err := writer.WriteArrayHeader(len(command)); err != nil {
			return "", err
		}
		for _, arg := range command {
			if err := writer.WriteBulkString(arg); err != nil {
				return "", err
			}
		}
	}
	if err := writer.Flush(); err != nil {
		return "", err
	}

	var last string
	var refused error
	for range commands {
		answer, err := c.read()
		var refusal errorReply
		if err != nil && !errors.As(err, &refusal) {
			return "", err
		}
		if refused == nil {
			refused = err
		}
		last = answer
	}

	return last, refused
}

func (c *client) read() (string, error) {
	line, err := c.reader.ReadString('\n')
	if err != nil {
		return "", err
	}
	kind, rest := line[0], strings.TrimSpace(line[1:])
	count, _ := strconv.Atoi(rest)
	switch kind {
	case '-':
		return "", errorReply(rest)
	case '$':
		if count < 0 {
			return "", nil
		}
		value := make([]byte, count+2)
		if _, err = io.ReadFull(c.reader, value); err != nil {
			return "", err
		}

		return string(value[:count]), nil
	case '*':
		var last string
		for range count {
			if last, err = c.read(); err != nil {
				return "", err
			}
		}

		return last, nil
	}

	return rest, nil
}
