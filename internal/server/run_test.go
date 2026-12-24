package server

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skyoo2003/kvs/internal/datadir"
	"github.com/skyoo2003/kvs/pkg/kvs"
)

func TestNamesNoHost(t *testing.T) {
	for id, want := range map[string]bool{
		":6379": true, "0.0.0.0:6379": true, "[::]:6379": true,
		"127.0.0.1:6379": false, "[::1]:6379": false, "kvs-0:6379": false, "node-a": false,
	} {
		if got := namesNoHost(id); got != want {
			t.Errorf("namesNoHost(%q) = %v, want %v", id, got, want)
		}
	}
}

func TestClusterRefusesAnIDEveryNodeWouldShare(t *testing.T) {
	cfg := Config{NodeID: ":6379", DataDir: t.TempDir(), RaftAddr: freeAddr(t)}

	node, err := startCluster(t.Context(), cfg, kvs.NewStore())
	if err == nil {
		_ = node.Close()
		t.Fatal("startCluster() error = nil, want a refusal")
	}
	if !strings.Contains(err.Error(), "--node-id") {
		t.Errorf("startCluster() error = %v, want it to name --node-id", err)
	}
	if _, statErr := os.Stat(filepath.Join(cfg.DataDir, datadir.RaftName)); statErr == nil {
		t.Error("the refused node left Raft state behind, so a second start would be let through")
	}
}

// The id is in the Raft state, so refusing a node that already has some would strand its data.
func TestClusterKeepsAnExistingNodeWithASharedID(t *testing.T) {
	cfg := Config{NodeID: "node-a", DataDir: t.TempDir(), RaftAddr: freeAddr(t)}

	for _, id := range []string{"node-a", ":6379"} {
		cfg.NodeID = id
		node, err := startCluster(t.Context(), cfg, kvs.NewStore())
		if err != nil {
			t.Fatalf("startCluster() as %s error = %v", id, err)
		}
		if err := node.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig
	listener, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() error = %v", err)
	}
	defer func() { _ = listener.Close() }()

	return listener.Addr().String()
}
