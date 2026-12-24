// Package testport gives tests an address to bind later, or to bind again.
package testport

import (
	"math/rand/v2"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
)

// The range is below the ports that Linux, macOS and Windows give to whoever asks for any free one. A
// port from those can go to another listener or connection between letting go of it and binding it.
const (
	firstPort = 20000
	portCount = 12000
)

// taken counts the ports given out. It starts at random because packages are tested at the same time,
// each in a process of its own.
var taken = func() *atomic.Uint32 {
	var start atomic.Uint32
	start.Store(rand.Uint32N(portCount)) //nolint:gosec // Which port a test gets is no secret.

	return &start
}()

// Addr returns a loopback address that is free and that it has not returned before in this process.
func Addr(tb testing.TB) string {
	tb.Helper()

	var lc net.ListenConfig
	for range portCount {
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(firstPort+int(taken.Add(1)%portCount)))
		listener, err := lc.Listen(tb.Context(), "tcp", addr)
		if err != nil {
			continue
		}
		if err := listener.Close(); err != nil {
			tb.Fatalf("Close() error = %v", err)
		}

		return addr
	}
	tb.Fatal("no free port")

	return ""
}
