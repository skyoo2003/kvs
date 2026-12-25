package resp

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

func TestWriterRepliesMatchTheWireFormat(t *testing.T) {
	tests := []struct {
		name  string
		write func(w *Writer) error
		want  string
	}{
		{
			name:  "simple string",
			write: func(w *Writer) error { return w.WriteSimple("OK") },
			want:  "+OK\r\n",
		},
		{
			name:  "error",
			write: func(w *Writer) error { return w.WriteError("ERR unknown command") },
			want:  "-ERR unknown command\r\n",
		},
		{
			name:  "integer",
			write: func(w *Writer) error { return w.WriteInt(-42) },
			want:  ":-42\r\n",
		},
		{
			name:  "bulk string",
			write: func(w *Writer) error { return w.WriteBulk([]byte("hello")) },
			want:  "$5\r\nhello\r\n",
		},
		{
			name:  "bulk string keeps a crlf payload intact",
			write: func(w *Writer) error { return w.WriteBulk([]byte("a\r\nb")) },
			want:  "$4\r\na\r\nb\r\n",
		},
		{
			name:  "nil bulk is a null",
			write: func(w *Writer) error { return w.WriteBulk(nil) },
			want:  "$-1\r\n",
		},
		{
			name:  "empty string bulk is not a null",
			write: func(w *Writer) error { return w.WriteBulkString("") },
			want:  "$0\r\n\r\n",
		},
		{
			name:  "null",
			write: func(w *Writer) error { return w.WriteNull() },
			want:  "$-1\r\n",
		},
		{
			name:  "null array",
			write: func(w *Writer) error { return w.WriteNullArray() },
			want:  "*-1\r\n",
		},
		{
			name:  "array of bulk strings",
			write: func(w *Writer) error { return w.WriteStrings([]string{"a", "bc"}) },
			want:  "*2\r\n$1\r\na\r\n$2\r\nbc\r\n",
		},
		{
			name:  "empty array",
			write: func(w *Writer) error { return w.WriteStrings(nil) },
			want:  "*0\r\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			writer := NewWriter(&buf)

			if err := tt.write(writer); err != nil {
				t.Fatalf("write error = %v", err)
			}
			if err := writer.Flush(); err != nil {
				t.Fatalf("Flush() error = %v", err)
			}

			if buf.String() != tt.want {
				t.Fatalf("reply = %q, want %q", buf.String(), tt.want)
			}
		})
	}
}

// TestWriterTypesFollowTheProtocol pins what each type RESP3 added goes out as in both versions.
func TestWriterTypesFollowTheProtocol(t *testing.T) {
	double := func(value float64) func(w *Writer) error {
		return func(w *Writer) error { return w.WriteDouble(value) }
	}
	tests := []struct {
		name  string
		write func(w *Writer) error
		resp2 string
		resp3 string
	}{
		{"null", (*Writer).WriteNull, "$-1\r\n", "_\r\n"},
		{"null array", (*Writer).WriteNullArray, "*-1\r\n", "_\r\n"},
		{"nil bulk", func(w *Writer) error { return w.WriteBulk(nil) }, "$-1\r\n", "_\r\n"},
		{"map", func(w *Writer) error { return w.WriteMapHeader(2) }, "*4\r\n", "%2\r\n"},
		{"set", func(w *Writer) error { return w.WriteSetHeader(2) }, "*2\r\n", "~2\r\n"},
		{"push", func(w *Writer) error { return w.WritePushHeader(3) }, "*3\r\n", ">3\r\n"},
		{"text", func(w *Writer) error { return w.WriteText("a\r\n") }, "$3\r\na\r\n\r\n", "=7\r\ntxt:a\r\n\r\n"},
		{"double", double(1.5), "$3\r\n1.5\r\n", ",1.5\r\n"},
		{"zero", double(0), "$1\r\n0\r\n", ",0\r\n"},
		{"infinity", double(math.Inf(1)), "$3\r\ninf\r\n", ",inf\r\n"},
		{"negative infinity", double(math.Inf(-1)), "$4\r\n-inf\r\n", ",-inf\r\n"},
		{"large", double(1e20), "$21\r\n100000000000000000000\r\n", ",1e+20\r\n"},
		{
			"smallest", double(math.SmallestNonzeroFloat64),
			"$326\r\n0." + strings.Repeat("0", 323) + "5\r\n", ",5e-324\r\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			writer := NewWriter(&buf)
			for _, version := range []int{RESP2, RESP3, RESP2} {
				writer.SetProtocol(version)
				if err := tt.write(writer); err != nil {
					t.Fatalf("write error = %v", err)
				}
			}
			if err := writer.Flush(); err != nil {
				t.Fatalf("Flush() error = %v", err)
			}

			if want := tt.resp2 + tt.resp3 + tt.resp2; buf.String() != want {
				t.Fatalf("replies = %q, want %q", buf.String(), want)
			}
		})
	}
}

func TestWriterStripsNewlinesFromLineReplies(t *testing.T) {
	var buf bytes.Buffer
	writer := NewWriter(&buf)

	// A command name echoed back into an error reply is client-controlled, so a payload
	// carrying CRLF must not be able to append a frame of its own.
	if err := writer.WriteError("ERR unknown command 'evil\r\n+INJECTED'"); err != nil {
		t.Fatalf("WriteError() error = %v", err)
	}
	if err := writer.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}

	const want = "-ERR unknown command 'evil  +INJECTED'\r\n"
	if buf.String() != want {
		t.Fatalf("reply = %q, want %q", buf.String(), want)
	}
}

func TestWriterBuffersUntilFlush(t *testing.T) {
	var buf bytes.Buffer
	writer := NewWriter(&buf)

	if err := writer.WriteSimple("PONG"); err != nil {
		t.Fatalf("WriteSimple() error = %v", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("buffer = %q, want the reply to be held until Flush", buf.String())
	}

	if err := writer.Flush(); err != nil {
		t.Fatalf("Flush() error = %v", err)
	}
	if buf.String() != "+PONG\r\n" {
		t.Fatalf("reply = %q, want %q", buf.String(), "+PONG\r\n")
	}
}
