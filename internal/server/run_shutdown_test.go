package server

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	grpchealthv1 "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

// A health Watch stays open for as long as the client likes, so one was enough to keep kvs running
// after it had been told to stop.
func TestShutdownDoesNotWaitForAnOpenStream(t *testing.T) {
	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	stopped := make(chan error, 1)
	go func() { stopped <- RunListeners(ctx, kvs.NewStore(), Listeners{GRPC: listener}) }()

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	defer closeClientConn(t, conn)

	watch, err := grpchealthv1.NewHealthClient(conn).Watch(t.Context(), &grpchealthv1.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("Watch() error = %v", err)
	}
	if _, err := watch.Recv(); err != nil {
		t.Fatalf("Recv() error = %v", err)
	}

	stop()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("RunListeners() error = %v", err)
		}
	case <-time.After(3 * shutdownTimeout):
		t.Fatal("still running with one stream open")
	}
}
