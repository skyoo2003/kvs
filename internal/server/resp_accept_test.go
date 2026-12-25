package server

import (
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

// exhaustedListener fails to accept the way a process without file descriptors to spare does, for as
// long as failures lasts.
type exhaustedListener struct {
	net.Listener
	failures atomic.Int64
}

func (l *exhaustedListener) Accept() (net.Conn, error) {
	if l.failures.Add(-1) >= 0 {
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: os.NewSyscallError("accept", syscall.EMFILE)}
	}

	return l.Listener.Accept()
}

func serveExhausted(t *testing.T, failures int64) (server *RESPServer, addr string, served <-chan error) {
	t.Helper()

	var lc net.ListenConfig
	inner, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	listener := &exhaustedListener{Listener: inner}
	listener.failures.Store(failures)

	server = NewRESPServer(kvs.NewStore(), "")
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	return server, inner.Addr().String(), done
}

func TestRESPServeOutlastsRunningOutOfFileDescriptors(t *testing.T) {
	_, addr, _ := serveExhausted(t, 3)

	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("PING\r\n")); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	reply := make([]byte, len("+PONG\r\n"))
	if _, err := conn.Read(reply); err != nil || string(reply) != "+PONG\r\n" {
		t.Fatalf("PING after the failures = %q, %v, want +PONG", reply, err)
	}
}

func TestRESPCloseEndsTheWaitToAcceptAgain(t *testing.T) {
	server, _, served := serveExhausted(t, 1<<40)
	// Long enough for the wait to have grown well past the bound below.
	time.Sleep(700 * time.Millisecond)

	start := time.Now()
	_ = server.Close()
	if err := <-served; err != nil {
		t.Errorf("Serve() error = %v, want nil", err)
	}
	if waited := time.Since(start); waited > 200*time.Millisecond {
		t.Errorf("Serve() returned %s after Close(), want at once", waited)
	}
}
