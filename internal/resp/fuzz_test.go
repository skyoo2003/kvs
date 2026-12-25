package resp

import (
	"bytes"
	"runtime"
	"testing"
)

// Whatever a client sends must end in commands or an error, and a header must not make the reader allocate
// for bytes that never come.
func FuzzReadCommand(f *testing.F) {
	for _, seed := range []string{
		"*2\r\n$4\r\nECHO\r\n$2\r\nhi\r\n", "PING\r\n", "\r\n*0\r\n*-1\r\nPING\r\n", "*1048576\r\n$536870912\r\nx",
		"*1\r\n$-1\r\n", "*1\r\n$3\r\nabcd", "*99999999999999999999\r\n",
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, input []byte) {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		reader := NewReader(bytes.NewReader(input))
		for {
			args, err := reader.ReadCommand()
			if err != nil {
				break
			}
			total := 0
			for _, arg := range args {
				total += len(arg)
			}
			if total > len(input) {
				t.Fatalf("a command of %d bytes came out of %d", total, len(input))
			}
		}
		runtime.ReadMemStats(&after)
		if grown := after.TotalAlloc - before.TotalAlloc; grown > 8<<20+64*uint64(len(input)) {
			t.Errorf("reading %d bytes allocated %d", len(input), grown)
		}
	})
}
