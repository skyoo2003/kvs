package resp

import (
	"bufio"
	"io"
	"math"
	"strconv"
	"strings"
)

const crlf = "\r\n"

// The protocol versions a client can ask for with HELLO.
const (
	RESP2 = 2
	RESP3 = 3
)

// Writer writes replies in the protocol version it is set to. A type that RESP2 lacks goes out as what
// Redis sends a RESP2 client in its place, so a command says what it answers with and not for whom.
// Replies are buffered, so Flush must be called before the server waits on the client again.
type Writer struct {
	bw       *bufio.Writer
	protocol int
}

// NewWriter wraps w with reply buffering. It writes RESP2, which is what a connection speaks until HELLO.
func NewWriter(w io.Writer) *Writer {
	return &Writer{bw: bufio.NewWriter(w), protocol: RESP2}
}

// Protocol reports the version replies are written in.
func (w *Writer) Protocol() int {
	return w.protocol
}

// SetProtocol switches the replies written from now on to RESP2 or RESP3.
func (w *Writer) SetProtocol(version int) {
	w.protocol = version
}

// WriteSimple writes a simple string reply such as +OK.
func (w *Writer) WriteSimple(s string) error {
	return w.writeLine('+', s)
}

// WriteError writes an error reply. By convention the message starts with an uppercase
// code, as in "ERR unknown command".
func (w *Writer) WriteError(s string) error {
	return w.writeLine('-', s)
}

// WriteInt writes an integer reply.
func (w *Writer) WriteInt(n int64) error {
	return w.writeLine(':', strconv.FormatInt(n, 10))
}

// WriteNull writes the reply for a missing key, which is a null bulk string in RESP2.
func (w *Writer) WriteNull() error {
	if w.protocol == RESP3 {
		return w.writeLine('_', "")
	}

	return w.writeLine('$', "-1")
}

// WriteNullArray writes the reply for an aborted transaction, which is a null array in RESP2. RESP3 has
// one null for everything.
func (w *Writer) WriteNullArray() error {
	if w.protocol == RESP3 {
		return w.WriteNull()
	}

	return w.writeLine('*', "-1")
}

// WriteDouble writes a floating point reply, which is a bulk string in RESP2.
func (w *Writer) WriteDouble(value float64) error {
	if w.protocol != RESP3 {
		return w.WriteBulkString(FormatFloat(value))
	}

	// Written out in full the smallest double takes 326 bytes, and hiredis gives up on one that long.
	if size := math.Abs(value); !math.IsInf(value, 0) && (size >= 1e19 || (size > 0 && size < 1e-6)) {
		return w.writeLine(',', strconv.FormatFloat(value, 'e', -1, 64))
	}

	return w.writeLine(',', FormatFloat(value))
}

// WriteText writes text meant for a person, such as INFO. It is a verbatim string in RESP3.
func (w *Writer) WriteText(s string) error {
	if w.protocol != RESP3 {
		return w.WriteBulkString(s)
	}

	return w.writeBlob('=', "txt:"+s)
}

// WriteBulk writes a bulk string reply. A nil slice writes a null bulk string, so that a
// missing value and an empty value stay distinguishable.
func (w *Writer) WriteBulk(b []byte) error {
	if b == nil {
		return w.WriteNull()
	}

	if err := w.writeLine('$', strconv.Itoa(len(b))); err != nil {
		return err
	}
	if _, err := w.bw.Write(b); err != nil {
		return err
	}

	_, err := w.bw.WriteString(crlf)

	return err
}

// WriteBulkString writes s as a bulk string reply. Unlike WriteBulk an empty s is still
// an empty bulk string rather than a null.
func (w *Writer) WriteBulkString(s string) error {
	return w.writeBlob('$', s)
}

func (w *Writer) writeBlob(prefix byte, s string) error {
	if err := w.writeLine(prefix, strconv.Itoa(len(s))); err != nil {
		return err
	}
	if _, err := w.bw.WriteString(s); err != nil {
		return err
	}

	_, err := w.bw.WriteString(crlf)

	return err
}

// WriteArrayHeader announces an array reply of n elements, which the caller then writes
// one by one.
func (w *Writer) WriteArrayHeader(n int) error {
	return w.writeLine('*', strconv.Itoa(n))
}

// WriteMapHeader announces a map of n entries, which the caller then writes as a key and a value each.
// It is an array of both in RESP2.
func (w *Writer) WriteMapHeader(n int) error {
	if w.protocol != RESP3 {
		return w.WriteArrayHeader(2 * n)
	}

	return w.writeLine('%', strconv.Itoa(n))
}

// WriteSetHeader announces a set of n members, which is an array in RESP2.
func (w *Writer) WriteSetHeader(n int) error {
	if w.protocol != RESP3 {
		return w.WriteArrayHeader(n)
	}

	return w.writeLine('~', strconv.Itoa(n))
}

// WritePushHeader announces n elements that answer no command, which is an array in RESP2.
func (w *Writer) WritePushHeader(n int) error {
	if w.protocol != RESP3 {
		return w.WriteArrayHeader(n)
	}

	return w.writeLine('>', strconv.Itoa(n))
}

// WriteStrings writes items as an array of bulk strings.
func (w *Writer) WriteStrings(items []string) error {
	if err := w.WriteArrayHeader(len(items)); err != nil {
		return err
	}

	for _, item := range items {
		if err := w.WriteBulkString(item); err != nil {
			return err
		}
	}

	return nil
}

// WriteRaw writes bytes that are already in RESP form, which is how a caller that encoded a
// reply elsewhere splices it into the stream.
func (w *Writer) WriteRaw(encoded []byte) error {
	_, err := w.bw.Write(encoded)

	return err
}

// Flush sends every buffered reply.
func (w *Writer) Flush() error {
	return w.bw.Flush()
}

// writeLine writes one prefixed line, stripping CR and LF from s. Untrusted text such as
// a client-supplied command name reaches error replies, and without this a value
// containing CRLF would inject an extra protocol frame into the reply stream.
func (w *Writer) writeLine(prefix byte, s string) error {
	if err := w.bw.WriteByte(prefix); err != nil {
		return err
	}
	if _, err := w.bw.WriteString(stripNewlines(s)); err != nil {
		return err
	}

	_, err := w.bw.WriteString(crlf)

	return err
}

func stripNewlines(s string) string {
	if !strings.ContainsAny(s, crlf) {
		return s
	}

	return strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return ' '
		}

		return r
	}, s)
}

// FormatFloat renders a float the way Redis does: the shortest form that reads back
// as the same number, with no exponent and no trailing zeros.
func FormatFloat(value float64) string {
	switch {
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	}

	return strconv.FormatFloat(value, 'f', -1, 64)
}
