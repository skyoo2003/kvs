package server

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skyoo2003/kvs/internal/cluster"
	"github.com/skyoo2003/kvs/internal/resp"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

const (
	respOK   = "OK"
	respPong = "PONG"

	// respRedisVersion is what clients see in INFO and HELLO. Tooling gates features on it,
	// so it names the Redis dialect kvs speaks rather than the kvs release.
	respRedisVersion = "7.4.0"
	respServerName   = "kvs"

	respErrSyntax     = "ERR syntax error"
	respErrNotInteger = "ERR value is not an integer or out of range"
	respErrWrongType  = "WRONGTYPE Operation against a key holding the wrong kind of value"
	respErrDecrOver   = "ERR decrement would overflow"
	respErrNoAuth     = "NOAUTH Authentication required."
	respErrWrongPass  = "WRONGPASS invalid username-password pair or user is disabled."
	respErrMaxClients = "ERR max number of clients reached"

	// respMaxConns bounds the sessions the server holds at once, matching the Redis maxclients
	// default. Each one costs a goroutine, a read buffer, and a push budget, so without a
	// ceiling an exposed listener grows until the process runs out of memory.
	// ponytail: a constant, worth a config knob only once someone needs a different ceiling.
	respMaxConns = 10000

	// respHandshakeTimeout bounds how long a client may stay silent before its first command.
	// It only covers the handshake: a session that has spoken once may then idle forever, which
	// is what a pub/sub subscriber does and why Redis leaves its own timeout off by default.
	// The cost is that typing into a raw telnet session has to start within the window.
	respHandshakeTimeout = 30 * time.Second

	// respAcceptRetryMin and respAcceptRetryMax bound the wait before accepting again after an error
	// that passes, such as running out of file descriptors. They are what net/http waits.
	respAcceptRetryMin = 5 * time.Millisecond
	respAcceptRetryMax = time.Second

	// respPushDepth and respPushBytes bound one subscriber's backlog by both message count
	// and memory, the way Redis bounds a client output buffer. A subscriber that exceeds
	// either is disconnected, which is what keeps a publisher's cost independent of how
	// fast its subscribers read.
	respPushDepth = 1024
	respPushBytes = 8 * 1024 * 1024

	// respMaxQueuedBytes bounds one transaction's queue, the way respPushBytes bounds a
	// subscriber's backlog. A queue holds every command's arguments until EXEC, and EXEC then
	// encodes every reply into memory as well, so without a ceiling one client can queue until
	// the process runs out of memory. That takes the HTTP and gRPC servers down with it, since
	// all three share the process.
	// ponytail: per-connection, so the worst case is still this times respMaxConns, the same
	// shape as respPushBytes; a budget shared across connections only if that ever bites.
	respMaxQueuedBytes = 64 * 1024 * 1024

	// respQueueOverhead is charged per queued argument on top of its bytes, so that a batch of
	// tiny arguments is bounded by the same budget as a batch of large ones. It has to be per
	// argument rather than per command: one MSET may carry a million empty arguments, whose
	// slice headers and allocations cost tens of megabytes while their bytes cost nothing.
	respQueueOverhead = 64

	respErrQueueTooBig = "ERR transaction queue exceeds the per-connection budget"
)

// errRESPQuit reports that the client asked to end the session, so the connection should
// close once its reply is flushed.
var errRESPQuit = errors.New("resp: client quit")

// respHandler runs one command. args holds the command name followed by its arguments.
type respHandler func(c *respConn, args [][]byte) error

// respCommand describes one entry of the dispatch table. maxArgs is -1 when the command
// takes a variable number of arguments. Both bounds count the command name itself.
type respCommand struct {
	run     respHandler
	minArgs int
	maxArgs int
}

// RESPServer serves Redis and Valkey clients speaking RESP2 or RESP3 against a kvs.Store.
type RESPServer struct {
	store    *kvs.Store
	password string
	// cluster is set only when this node runs in one. Wired up at startup, before anything
	// serves, and read-only after that.
	cluster clusterNode
	broker  *respBroker
	cursors respCursors
	scripts respScripts
	lastID  atomic.Int64
	// commands counts every command that reached its handler, for INFO. Queued commands count
	// when EXEC runs them and calls made inside a script count too, which is how Redis counts.
	//
	// ponytail: one shared atomic per command; per-connection counters summed at INFO if it ever
	// shows in a profile.
	commands atomic.Int64

	mu       sync.Mutex
	conns    map[*respConn]struct{}
	listener net.Listener
	closed   bool
	done     chan struct{} // closed along with the server
}

// NewRESPServer creates a server backed by store, or by a fresh store when store is nil. An
// empty password leaves the server open, matching how Redis behaves without requirepass.
func NewRESPServer(store *kvs.Store, password string) *RESPServer {
	if store == nil {
		store = kvs.NewStore()
	}

	return &RESPServer{
		store:    store,
		password: password,
		broker:   newRESPBroker(),
		conns:    make(map[*respConn]struct{}),
		done:     make(chan struct{}),
	}
}

// SetCluster tells this server which cluster it belongs to. Call it before serving.
func (s *RESPServer) SetCluster(node clusterNode) {
	s.cluster = node
}

// Serve accepts clients until listener is closed or Close is called. A graceful close
// reports no error.
func (s *RESPServer) Serve(listener net.Listener) error {
	// Close has to reach the listener, or Accept below stays blocked after shutdown and keeps
	// the port bound for the rest of the process's life.
	if !s.trackListener(listener) {
		return nil
	}

	var retryIn time.Duration
	for {
		netConn, err := listener.Accept()
		if err != nil {
			if s.isClosed() {
				return nil
			}
			if !acceptMayRecover(err) {
				return fmt.Errorf("accept resp: %w", err)
			}

			retryIn = min(max(2*retryIn, respAcceptRetryMin), respAcceptRetryMax)
			log.Printf("resp: accept: %v; trying again in %s", err, retryIn)
			select {
			case <-s.done:
				return nil
			case <-time.After(retryIn):
			}

			continue
		}
		retryIn = 0

		conn := s.newConn(netConn)
		if s.isClosed() {
			_ = netConn.Close()

			return nil
		}
		if !s.track(conn) {
			// Over the ceiling: name the reason before hanging up, the way Redis does, so the
			// client reports a full server rather than a connection dropped without a word.
			_ = conn.writer.WriteError(respErrMaxClients)
			_ = conn.writer.Flush()
			_ = netConn.Close()

			continue
		}

		go func() {
			defer s.untrack(conn)

			conn.serve()
		}()
	}
}

// acceptMayRecover reports whether accepting can work again after err. Stopping the server over an error
// that passes would let anyone who opens enough connections take the whole process down.
func acceptMayRecover(err error) bool {
	// net.Error has this method too, but deprecated. net/http and gRPC decide by it all the same.
	var temporary interface{ Temporary() bool }

	return errors.As(err, &temporary) && temporary.Temporary()
}

// Close stops accepting clients and drops the connections that are still open, which
// unblocks their goroutines. It is safe to call more than once.
func (s *RESPServer) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
	conns := slices.Collect(maps.Keys(s.conns))
	clear(s.conns)
	listener := s.listener
	s.listener = nil
	s.mu.Unlock()

	if listener != nil {
		_ = listener.Close()
	}
	for _, conn := range conns {
		_ = conn.netConn.Close()
	}

	return nil
}

// trackListener hands the listener to Close, reporting false when the server is already closed
// and the caller should not start accepting.
func (s *RESPServer) trackListener(listener net.Listener) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return false
	}
	s.listener = listener

	return true
}

func (s *RESPServer) newConn(netConn net.Conn) *respConn {
	conn := &respConn{
		server:  s,
		netConn: netConn,
		writer:  resp.NewWriter(netConn),
		pushes:  make(chan respPush, respPushDepth),
		done:    make(chan struct{}),
	}
	// Replies are buffered, so they must reach the client before a read can block. Wiring
	// the flush into the read path covers that for every case, including a pipelined batch
	// whose last command arrives split across TCP segments.
	conn.reader = resp.NewReader(flushBeforeRead{conn: conn})
	conn.setAuthed(s.password == "")

	return conn
}

func (s *RESPServer) track(conn *respConn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed || len(s.conns) >= respMaxConns {
		return false
	}

	// Only once admitted, so INFO's total_connections_received leaves out the refused ones, as
	// Redis does.
	conn.id = s.lastID.Add(1)
	s.conns[conn] = struct{}{}

	return true
}

func (s *RESPServer) untrack(conn *respConn) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.conns, conn)
}

func (s *RESPServer) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.closed
}

func (s *RESPServer) connCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.conns)
}

// flushBeforeRead sends pending replies whenever the protocol reader is about to wait on
// the socket. A buffered reader only reaches its underlying reader when it cannot satisfy a
// read from its buffer, which is exactly when the client is owed a reply.
type flushBeforeRead struct {
	conn *respConn
}

func (f flushBeforeRead) Read(p []byte) (int, error) {
	if err := f.conn.flush(); err != nil {
		return 0, err
	}

	return f.conn.netConn.Read(p)
}

// respConn is one client session.
type respConn struct {
	server  *RESPServer
	netConn net.Conn
	reader  *resp.Reader
	writer  *resp.Writer
	id      int64
	name    string
	authed  bool

	// writeMu guards the writer. Pushed pub/sub messages are written by a second goroutine,
	// so a reply must be able to claim the writer for as long as it takes to write it whole.
	writeMu sync.Mutex

	// pushes carries pub/sub messages queued by other connections, and done closes when the
	// session ends. Queueing rather than writing inline is what keeps two publishing
	// connections from ever waiting on each other's writeMu.
	pushes    chan respPush
	pushBytes atomic.Int64
	done      chan struct{}

	// dropped marks the hang-up below as already reported. A closed connection stays in the
	// broker until its read loop notices, so every later publish trips the same budget, and
	// without this one slow subscriber under a fast publisher fills the log with one line per
	// message.
	dropped atomic.Bool

	// tx is the transaction a command should run in instead of opening its own. EXEC sets
	// it so that every queued command shares one lock hold and lands atomically.
	tx *kvs.Tx

	// inScript is set while a script runs. Its writer is then one the script reads RESP2 from, and says
	// nothing about what the connection speaks.
	inScript bool

	// Transaction state between MULTI and EXEC. Each WATCH adds a handle the store marks
	// when one of its keys changes. queuedBytes is what the queue costs so far, against
	// respMaxQueuedBytes.
	inMulti     bool
	queued      [][][]byte
	queuedBytes int
	queueError  bool
	watches     []*kvs.Watch

	// watched is the set of keys this connection already holds a handle for, so that a client
	// repeating WATCH does not register the same key twice. Without it a loop of WATCH calls
	// grows the store's watcher table without bound and makes every write to that key walk
	// every registration under the store's write lock.
	watched map[string]struct{}

	// Subscriptions held by this connection.
	channels map[string]struct{}
	patterns map[string]struct{}
}

// read runs fn against the store under a read lock, or inside the ambient transaction when
// one is already held.
func (c *respConn) read(fn func(tx *kvs.ReadTx) error) error {
	if c.tx != nil {
		return fn(&c.tx.ReadTx)
	}

	return c.server.store.Read(fn)
}

// write runs fn against the store under a write lock, or inside the ambient transaction
// when one is already held.
func (c *respConn) write(fn func(tx *kvs.Tx) error) error {
	if c.tx != nil {
		return fn(c.tx)
	}

	return c.server.store.Write(fn)
}

// writeFailure reports a command error to the client. Every error a command closure
// returns describes bad input or a type conflict, so echoing it is safe.
func (c *respConn) writeFailure(err error) error {
	// A write that arrived at the wrong node is not bad input: say where to take it instead.
	if errors.Is(err, kvs.ErrNotLeader) {
		return c.writer.WriteError(movedTo(err))
	}
	// Redis's word for it, which clients know to wait on.
	if errors.Is(err, kvs.ErrLoading) {
		return c.writer.WriteError("LOADING " + err.Error())
	}
	if errors.Is(err, cluster.ErrWriteTooLarge) {
		return c.writer.WriteError("ERR " + err.Error())
	}

	return c.writer.WriteError(err.Error())
}

// writeBulkArray writes an array of bulk strings where a nil element is a null, which is
// how the multi-key lookups report a value they could not find.
func (c *respConn) writeBulkArray(values [][]byte) error {
	if err := c.writer.WriteArrayHeader(len(values)); err != nil {
		return err
	}

	for _, value := range values {
		if err := c.writer.WriteBulk(value); err != nil {
			return err
		}
	}

	return nil
}

func (c *respConn) writeBulkStrings(items ...string) error {
	for _, item := range items {
		if err := c.writer.WriteBulkString(item); err != nil {
			return err
		}
	}

	return nil
}

func (c *respConn) flush() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	return c.writer.Flush()
}

func (c *respConn) serve() {
	defer func() {
		// A session parses untrusted bytes, so an unforeseen panic here would otherwise take
		// the HTTP and gRPC servers down with it. net/http guards each connection the same
		// way, and losing one client beats losing the process.
		if panicked := recover(); panicked != nil {
			log.Printf("resp: connection %d panicked: %v\n%s", c.id, panicked, debug.Stack())
		}

		c.server.broker.dropConn(c)
		c.clearWatches()
		close(c.done)
		_ = c.netConn.Close()
	}()

	// The pump writes to the same connection, so it needs the same net the loop below has: a
	// panic on a goroutine nobody recovers takes the process, and with it the HTTP and gRPC
	// servers, which is the outcome the recover above exists to prevent.
	go func() {
		defer func() {
			if panicked := recover(); panicked != nil {
				log.Printf("resp: connection %d push pump panicked: %v\n%s", c.id, panicked, debug.Stack())
				_ = c.netConn.Close()
			}
		}()

		c.pumpPushes()
	}()

	// A client that connects and then says nothing would otherwise hold its slot, goroutine,
	// and buffers for the life of the process. The deadline is lifted as soon as it speaks.
	_ = c.netConn.SetReadDeadline(time.Now().Add(respHandshakeTimeout))
	waitingForFirst := true

	for {
		args, err := c.reader.ReadCommand()
		if err != nil {
			c.reportReadError(err)

			return
		}
		if waitingForFirst {
			_ = c.netConn.SetReadDeadline(time.Time{})
			waitingForFirst = false
		}
		if len(args) == 0 {
			continue
		}

		if !c.runCommand(args) {
			_ = c.flush()

			return
		}
	}
}

// runCommand dispatches one command while holding the writer, so that a pushed message
// cannot land in the middle of the reply. It reports whether the session continues.
func (c *respConn) runCommand(args [][]byte) bool {
	// A web page can make a browser send a request here, whose body would run as inline commands. Redis
	// hangs up on the same two names.
	if bytes.EqualFold(args[0], []byte("POST")) || bytes.EqualFold(args[0], []byte("Host:")) {
		log.Printf("resp: dropping connection %d: it speaks HTTP", c.id)

		return false
	}

	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	err := c.dispatch(args)
	if err == nil && c.subscribed() {
		// A subscribed connection also receives pushed messages, so its reply has to reach
		// the client now rather than sit behind one.
		err = c.writer.Flush()
	}

	return err == nil
}

// pumpPushes writes the pub/sub messages other connections queued for this one.
func (c *respConn) pumpPushes() {
	for {
		select {
		case push := <-c.pushes:
			c.pushBytes.Add(-push.size())

			if !c.writePush(push) {
				_ = c.netConn.Close()

				return
			}
		case <-c.done:
			return
		}
	}
}

func (c *respConn) writePush(push respPush) bool {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	var err error
	if push.pattern == "" {
		if err = c.writer.WritePushHeader(3); err == nil {
			err = c.writeBulkStrings("message", push.channel, push.payload)
		}
	} else {
		if err = c.writer.WritePushHeader(4); err == nil {
			err = c.writeBulkStrings("pmessage", push.pattern, push.channel, push.payload)
		}
	}
	if err == nil {
		err = c.writer.Flush()
	}

	return err == nil
}

// deliver queues a pushed message. It never blocks: a subscriber that cannot keep up within
// its message and byte budget is dropped instead, which is what bounds the publisher's cost.
func (c *respConn) deliver(push respPush) {
	size := push.size()
	if c.pushBytes.Add(size) > respPushBytes {
		c.pushBytes.Add(-size)
		c.dropSlowSubscriber("backlog over the byte budget")

		return
	}

	select {
	case c.pushes <- push:
	case <-c.done:
		c.pushBytes.Add(-size)
	default:
		c.pushBytes.Add(-size)
		c.dropSlowSubscriber("backlog over the message budget")
	}
}

// dropSlowSubscriber hangs up on a subscriber that cannot keep up, and says so. The disconnect is
// deliberate, but without a line naming it an operator sees only a subscriber that vanishes.
func (c *respConn) dropSlowSubscriber(reason string) {
	if c.dropped.CompareAndSwap(false, true) {
		log.Printf("resp: dropping connection %d: %s", c.id, reason)
	}

	_ = c.netConn.Close()
}

// reportReadError tells the client about a malformed request before hanging up. A
// desynchronized stream cannot be recovered, which is why Redis also closes here.
func (c *respConn) reportReadError(err error) {
	if !errors.Is(err, resp.ErrProtocol) {
		return
	}

	// The writer is shared with the goroutine pumping pushed messages, so claim it the same
	// way every other reply does.
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	_ = c.writer.WriteError("ERR Protocol error: " + err.Error())
	_ = c.writer.Flush()
}

func (c *respConn) dispatch(args [][]byte) error {
	name := respUpper(args[0])

	cmd, ok := respCommandFor(name)
	if !ok {
		if c.inMulti {
			c.queueError = true
		}

		return c.writer.WriteError(fmt.Sprintf("ERR unknown command '%s'", args[0]))
	}
	if len(args) < cmd.minArgs || (cmd.maxArgs >= 0 && len(args) > cmd.maxArgs) {
		if c.inMulti {
			c.queueError = true
		}

		return c.wrongArgs(name)
	}
	if !c.authed && !respPreAuthCommands[name] {
		return c.writer.WriteError(respErrNoAuth)
	}
	if c.pubSubOnly() && !respSubscribeCommands[name] {
		return c.writer.WriteError(fmt.Sprintf(
			"ERR Can't execute '%s': only (P|S)SUBSCRIBE / (P|S)UNSUBSCRIBE / PING / QUIT / RESET are allowed",
			strings.ToLower(name),
		))
	}
	if c.inMulti && !respTransactionCommands[name] {
		if !c.queue(args) {
			return c.writer.WriteError(respErrQueueTooBig)
		}

		return c.writer.WriteSimple("QUEUED")
	}

	c.server.commands.Add(1)

	return cmd.run(c, args)
}

// queue adds args to the open transaction, refusing it once the queue is over budget. A refused
// command marks the transaction so that EXEC discards it: running the batch half-formed would
// apply some of the writes the client asked for and drop the rest without saying which.
func (c *respConn) queue(args [][]byte) bool {
	size := respQueueOverhead
	for _, arg := range args {
		size += len(arg) + respQueueOverhead
	}

	if c.queuedBytes+size > respMaxQueuedBytes {
		c.queueError = true

		return false
	}

	c.queued = append(c.queued, args)
	c.queuedBytes += size

	return true
}

func (c *respConn) wrongArgs(name string) error {
	return c.writer.WriteError(fmt.Sprintf("ERR wrong number of arguments for '%s' command", strings.ToLower(name)))
}

func (c *respConn) unknownSubcommand(container string, args [][]byte) error {
	sub := ""
	if len(args) > 1 {
		sub = string(args[1])
	}

	return c.writer.WriteError(fmt.Sprintf(
		"ERR Unknown subcommand or wrong number of arguments for '%s'. Try %s HELP.",
		sub, strings.ToUpper(container),
	))
}

// setAuthed records whether the client may use the server, and with it how much one command may carry.
// Commands are read whole before anything looks at them, so a client that has yet to authenticate could
// otherwise fill the memory of a server it has no password for.
func (c *respConn) setAuthed(authed bool) {
	c.authed = authed
	if authed {
		c.reader.SetLimits(resp.DefaultLimits)
	} else {
		c.reader.SetLimits(resp.UnauthenticatedLimits)
	}
}

func (c *respConn) checkPassword(candidate []byte) bool {
	return passwordMatches(candidate, c.server.password)
}
