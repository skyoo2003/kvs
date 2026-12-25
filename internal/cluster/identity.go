package cluster

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
)

// Raft tells its messages apart by term and index alone. Two clusters both have an entry 7 of term 2, so
// a node that takes messages from the wrong one mixes the two histories without noticing. That is what
// happens when the first node of a cluster loses its disk: the command that used to restart it now
// starts a new cluster, on an address the old one still calls a member.
//
// So a cluster has an id. Its first leader draws one and has the cluster agree on it like on a write, a
// node keeps the first it learns next to its Raft log, and every message between nodes carries it. Only
// Recover replaces it.

// clusterIDKey is where the Raft store keeps the id. Losing the one means losing the other.
var clusterIDKey = []byte("kvs-cluster-id")

// clusterIDMark comes between a node's address and the id of its cluster in the header of a message.
// The address is the one field of a message that Raft leaves to its transport to encode. A node from
// before there were ids takes the whole for the address, which it only prints and compares.
const clusterIDMark = "#"

// recoveredMark starts the id of a cluster made by Recover. Nobody in it has run without an id, so there a
// message without one can only come from the old cluster.
const recoveredMark = "recovered-"

// identity is the id of the cluster this node is in, or nothing until it has learned one.
type identity struct {
	stable raft.StableStore

	mu sync.Mutex
	id string
}

func loadIdentity(stable raft.StableStore) (*identity, error) {
	id, err := stable.Get(clusterIDKey)
	if err != nil && !errors.Is(err, raftboltdb.ErrKeyNotFound) {
		return nil, fmt.Errorf("read the cluster id: %w", err)
	}

	return &identity{stable: stable, id: string(id)}, nil
}

func (i *identity) get() string {
	i.mu.Lock()
	defer i.mu.Unlock()

	return i.id
}

// adopt keeps id for good, unless there is one already.
func (i *identity) adopt(id string) error {
	i.mu.Lock()
	defer i.mu.Unlock()

	if i.id != "" {
		return nil
	}
	if err := i.stable.Set(clusterIDKey, []byte(id)); err != nil {
		return fmt.Errorf("store the cluster id: %w", err)
	}
	i.id = id

	return nil
}

// guardedTransport is a transport that says which cluster this node is in with everything it sends, and
// shows what it receives to admit before Raft gets to see it.
type guardedTransport struct {
	*raft.NetworkTransport
	identity *identity
	rpcs     chan raft.RPC

	// admit is set, once, by guard. Until then messages wait.
	admit func(cluster string) error
	// learn is set with it, and sees what a leader sends once it is admitted.
	learn func(request *raft.AppendEntriesRequest)
	ready chan struct{}

	closing sync.Once
	done    chan struct{}
}

func newGuardedTransport(inner *raft.NetworkTransport, id *identity) *guardedTransport {
	return &guardedTransport{
		NetworkTransport: inner, identity: id,
		rpcs: make(chan raft.RPC), ready: make(chan struct{}), done: make(chan struct{}),
	}
}

// guard starts letting messages through, those that admit has no objection to. learn is called from one
// goroutine only.
func (t *guardedTransport) guard(admit func(cluster string) error, learn func(*raft.AppendEntriesRequest)) {
	t.admit, t.learn = admit, learn
	close(t.ready)

	go func() {
		for {
			select {
			case rpc := <-t.NetworkTransport.Consumer():
				if !t.admitted(rpc) {
					continue
				}
				if request, ok := rpc.Command.(*raft.AppendEntriesRequest); ok {
					t.learn(request)
				}
				select {
				case t.rpcs <- rpc:
				case <-t.done:
					return
				}
			case <-t.done:
				return
			}
		}
	}()
}

// admitted reports whether Raft may see rpc, and answers it if not.
func (t *guardedTransport) admitted(rpc raft.RPC) bool {
	message, ok := rpc.Command.(raft.WithRPCHeader)
	if !ok {
		return true
	}

	_, cluster, _ := strings.Cut(string(message.GetRPCHeader().Addr), clusterIDMark)
	if err := t.admit(cluster); err != nil {
		rpc.Respond(nil, err)

		return false
	}

	return true
}

func (t *guardedTransport) Consumer() <-chan raft.RPC { return t.rpcs }

// SetHeartbeatHandler covers the heartbeats, which do not go through Consumer.
func (t *guardedTransport) SetHeartbeatHandler(handle func(rpc raft.RPC)) {
	t.NetworkTransport.SetHeartbeatHandler(func(rpc raft.RPC) {
		select {
		case <-t.ready:
		case <-t.done:
			rpc.Respond(nil, raft.ErrTransportShutdown)

			return
		}
		if t.admitted(rpc) {
			handle(rpc)
		}
	})
}

func (t *guardedTransport) EncodePeer(id raft.ServerID, addr raft.ServerAddress) []byte {
	peer := t.NetworkTransport.EncodePeer(id, addr)
	if cluster := t.identity.get(); cluster != "" {
		peer = append(peer, clusterIDMark+cluster...)
	}

	return peer
}

func (t *guardedTransport) DecodePeer(peer []byte) raft.ServerAddress {
	addr, _, _ := strings.Cut(string(peer), clusterIDMark)

	return raft.ServerAddress(addr)
}

func (t *guardedTransport) AppendEntries(
	id raft.ServerID, target raft.ServerAddress, request *raft.AppendEntriesRequest, reply *raft.AppendEntriesResponse,
) error {
	shorten(request)

	return t.NetworkTransport.AppendEntries(id, target, request, reply)
}

func (t *guardedTransport) AppendEntriesPipeline(
	id raft.ServerID, target raft.ServerAddress,
) (raft.AppendPipeline, error) {
	pipeline, err := t.NetworkTransport.AppendEntriesPipeline(id, target)

	return shortPipeline{pipeline}, err
}

type shortPipeline struct{ raft.AppendPipeline }

func (p shortPipeline) AppendEntries(
	request *raft.AppendEntriesRequest, reply *raft.AppendEntriesResponse,
) (raft.AppendFuture, error) {
	shorten(request)

	return p.AppendPipeline.AppendEntries(request, reply)
}

// shorten leaves out the entries that would take a message over maxMessage, but never the first one. Raft
// looks at what request still holds once it is sent, and goes on from there.
func shorten(request *raft.AppendEntriesRequest) {
	size := 0
	for i, entry := range request.Entries {
		if size += len(entry.Data); size > maxMessage && i > 0 {
			request.Entries = request.Entries[:i]

			return
		}
	}
}

// Close is called twice, by Raft when it stops and by Node.Close.
func (t *guardedTransport) Close() error {
	t.closing.Do(func() { close(t.done) })

	return t.NetworkTransport.Close()
}
