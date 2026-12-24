package server

import (
	"bytes"
	"errors"
	"io"

	"github.com/skyoo2003/kvs/internal/resp"
)

const (
	respErrExecReplyTooBig   = "ERR the transaction was applied, but its replies exceed the per-connection budget"
	respErrScriptReplyTooBig = "ERR the script ran, but its reply exceeds the per-connection budget"
	respErrCallReplyTooBig   = "ERR reply exceeds the per-connection budget"
)

// respMaxReplyBytes bounds the replies EXEC and EVAL hold in memory. A few bytes of request can ask for
// the same large value any number of times, so respMaxQueuedBytes does not bound them. The largest
// value there can be still fits, with its framing.
// A variable rather than a constant so its tests need not fill it.
var respMaxReplyBytes = resp.MaxBulkLength + 1024

var errRESPReplyTooBig = errors.New("resp: reply over the budget")

// respReplyBuffer holds replies up to respMaxReplyBytes. Past that it lets go of what it has, sets over,
// and accepts the rest without keeping it.
type respReplyBuffer struct {
	bytes.Buffer
	over bool
}

func (b *respReplyBuffer) Write(p []byte) (int, error) {
	if b.over || b.Len()+len(p) > respMaxReplyBytes {
		b.Buffer, b.over = bytes.Buffer{}, true

		return len(p), nil
	}

	return b.Buffer.Write(p)
}

func (b *respReplyBuffer) Reset() {
	b.Buffer.Reset()
	b.over = false
}

// respStopWhenOver fails the write that takes its buffer over the budget, for a reply that can be
// abandoned half way.
type respStopWhenOver struct{ buffer *respReplyBuffer }

var _ io.Writer = respStopWhenOver{}

func (w respStopWhenOver) Write(p []byte) (int, error) {
	n, err := w.buffer.Write(p)
	if w.buffer.over {
		return 0, errRESPReplyTooBig
	}

	return n, err
}
