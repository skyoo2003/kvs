package app

import (
	"strings"
	"testing"

	"github.com/skyoo2003/kvs/internal/cluster"
	"github.com/skyoo2003/kvs/internal/server"
	"github.com/skyoo2003/kvs/internal/testport"
)

func TestRecoverNeedsToKnowTheNode(t *testing.T) {
	_, _, err := runCLI(t, "recover", "--data-dir", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "--raft-addr") {
		t.Fatalf("recover without --raft-addr error = %v, want it to name what is missing", err)
	}
}

// The settings come from where serve gets them, and only the flag confirms.
func TestRecoverReadsTheSettingsOfServe(t *testing.T) {
	dir, addr, id := t.TempDir(), testport.Addr(t), "127.0.0.1:6399"
	cfg := server.Config{DataDir: dir, RaftAddr: addr}
	store, err := server.OpenStore(cfg)
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	node, err := cluster.Start(cluster.Config{NodeID: id, RaftAddr: addr, DataDir: dir, Bootstrap: true}, store)
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := node.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	t.Setenv("KVS_DATA_DIR", dir)
	t.Setenv("KVS_RAFT_ADDR", addr)
	t.Setenv("KVS_RESP_ADDR", id)
	for want, args := range map[string][]string{
		"Nothing was changed": {"recover"},
		"Done.":               {"recover", "--yes"},
	} {
		out, _, err := runCLI(t, args...)
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%v = %q, %v, want it to say %q", args, out, err, want)
		}
	}
}
