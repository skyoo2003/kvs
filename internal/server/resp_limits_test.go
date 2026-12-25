package server

import (
	"strings"
	"testing"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

func TestRESPLimitsWhatAClientMaySendBeforeAuth(t *testing.T) {
	const refusal = "-ERR Protocol error"
	large := strings.Repeat("x", 100_000)

	// Only the header is sent, so an answer means that nothing waited for the payload.
	for name, request := range map[string]string{
		"many arguments": "*1000\r\n",
		"a long one":     "*2\r\n$4\r\nAUTH\r\n$1000000\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			client := newRESPClientWithPassword(t, kvs.NewStore(), "s3cret")
			client.writeRaw(request)
			if line := client.readLine(); !strings.HasPrefix(line, refusal) {
				t.Errorf("reply = %q, want %q", line, refusal)
			}
		})
	}

	t.Run("lifted by AUTH and back after RESET", func(t *testing.T) {
		client := newRESPClientWithPassword(t, kvs.NewStore(), "s3cret")
		client.do("+OK"+respCRLF, respCmdAuth, "s3cret")
		client.do("+OK"+respCRLF, "SET", "key", large)
		client.do("+RESET"+respCRLF, respCmdReset)
		if line := client.readLineFor("SET", "key", large); !strings.HasPrefix(line, refusal) {
			t.Errorf("reply after RESET = %q, want %q", line, refusal)
		}
	})

	t.Run("lifted by HELLO", func(t *testing.T) {
		client := newRESPClientWithPassword(t, kvs.NewStore(), "s3cret")
		// The longest form there is, with the next command already behind it.
		client.send(respCmdHello, "2", respCmdAuth, "default", "s3cret", "SETNAME", "someone")
		client.send("SET", "key", large)
		for {
			line := client.readLine()
			if strings.HasPrefix(line, "-") {
				t.Fatalf("reply = %q", line)
			}
			if line == "+OK" {
				return
			}
		}
	})

	t.Run("absent without a password", func(t *testing.T) {
		newRESPClient(t, kvs.NewStore()).do("+OK"+respCRLF, "SET", "key", large)
	})
}

func limitReplies(t *testing.T, limit int) {
	t.Helper()

	restore := respMaxReplyBytes
	respMaxReplyBytes = limit
	t.Cleanup(func() { respMaxReplyBytes = restore })
}

// The replies are what does not fit, so the batch must neither stop half way nor be reported as refused.
func TestRESPExecWithTooLargeAReplyIsStillApplied(t *testing.T) {
	limitReplies(t, 10_000)
	client := newRESPClient(t, kvs.NewStore())
	client.do("+OK"+respCRLF, "SET", "big", strings.Repeat("x", 6_000))

	client.do("+OK"+respCRLF, respCmdMulti)
	for _, command := range [][]string{{"SET", "a", "1"}, {"GET", "big"}, {"GET", "big"}, {"SET", "b", "2"}} {
		client.do("+QUEUED"+respCRLF, command...)
	}
	client.do("-"+respErrExecReplyTooBig+respCRLF, respCmdExec)
	client.do("*2"+respCRLF+"$1"+respCRLF+"1"+respCRLF+"$1"+respCRLF+"2"+respCRLF, "MGET", "a", "b")

	// The limit is on one batch, and not on the connection.
	client.do("+OK"+respCRLF, respCmdMulti)
	client.do("+QUEUED"+respCRLF, "STRLEN", "big")
	client.do("*1"+respCRLF+":6000"+respCRLF, respCmdExec)
}

func TestRESPScriptRepliesAreLimited(t *testing.T) {
	limitReplies(t, 10_000)
	client := newRESPClient(t, kvs.NewStore())
	client.do("+OK"+respCRLF, "SET", "big", strings.Repeat("x", 6_000))

	client.do("-"+respErrScriptReplyTooBig+respCRLF, respCmdEval,
		"redis.call('SET', 'a', '1') local v = redis.call('GET', 'big') return {v, v}", "0")
	client.do("$1"+respCRLF+"1"+respCRLF, "GET", "a")

	// One reply the script reads is held whole too. The script hears of it and may go on.
	client.do("$"+itoa(len(respErrCallReplyTooBig))+respCRLF+respErrCallReplyTooBig+respCRLF, respCmdEval,
		"return redis.pcall('MGET', 'big', 'big').err", "0")
	client.do(":6000"+respCRLF, respCmdEval,
		"redis.pcall('MGET', 'big', 'big') return #redis.call('GET', 'big')", "0")

	// Doubled at every level, this table would take four billion replies to write out.
	client.do("-"+respErrScriptReplyTooBig+respCRLF, respCmdEval,
		"local t = {1} for _ = 1, 31 do t = {t, t} end return t", "0")
}
