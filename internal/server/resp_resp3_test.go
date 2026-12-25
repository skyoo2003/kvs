package server

import (
	"strings"
	"testing"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

// respHelloReply is the handshake of the first client of a server.
func respHelloReply(protocol int) string {
	header, proto, id := "%7", ":3", ":1"
	if protocol == 2 {
		header, proto, id = "*14", "$1|2", "$1|1"
	}

	return header + "|$6|server|$3|kvs|$7|version|$5|7.4.0|$5|proto|" + proto + "|$2|id|" + id +
		"|$4|mode|$10|standalone|$4|role|$6|master|$7|modules|*0|"
}

// doWire is do with | for the line ends, so that a table of replies can be read.
func (c *respClient) doWire(want, command string) {
	c.t.Helper()

	c.do(strings.ReplaceAll(want, "|", respCRLF), strings.Split(command, " ")...)
}

// TestRESPReplyTypes holds every command that answers differently in RESP3 to the bytes Redis 8.12.2
// sends for it, and to what a RESP2 client gets, which must not change.
func TestRESPReplyTypes(t *testing.T) {
	setup := []string{
		"SET s v", "HSET h f v", "SADD set m", "RPUSH l a b", "ZADD z 1.5 a 2 b inf c",
	}
	tests := []struct{ command, resp2, resp3 string }{
		{"GET missing", "$-1|", "_|"},
		{"GET s", "$1|v|", "$1|v|"},
		{"SET s w NX", "$-1|", "_|"},
		{"SET none w XX GET", "$-1|", "_|"},
		{"GETDEL missing", "$-1|", "_|"},
		{"GETEX missing", "$-1|", "_|"},
		{"MGET s missing", "*2|$1|v|$-1|", "*2|$1|v|_|"},
		{"INCRBYFLOAT f 1.5", "$3|1.5|", "$3|1.5|"},
		{"HGET h nope", "$-1|", "_|"},
		{"HMGET h f nope", "*2|$1|v|$-1|", "*2|$1|v|_|"},
		{"HGETALL h", "*2|$1|f|$1|v|", "%1|$1|f|$1|v|"},
		{"HGETALL missing", "*0|", "%0|"},
		{"HKEYS h", "*1|$1|f|", "*1|$1|f|"},
		{"HVALS h", "*1|$1|v|", "*1|$1|v|"},
		{"HINCRBYFLOAT h n 1.5", "$3|1.5|", "$3|1.5|"},
		{"HDEL h n", ":1|", ":1|"},
		{"HSCAN h 0", "*2|$1|0|*2|$1|f|$1|v|", "*2|$1|0|*2|$1|f|$1|v|"},
		{"LINDEX l 9", "$-1|", "_|"},
		{"LPOP missing", "$-1|", "_|"},
		{"LPOP missing 2", "*-1|", "_|"},
		{"LRANGE l 0 -1", "*2|$1|a|$1|b|", "*2|$1|a|$1|b|"},
		{"SMEMBERS set", "*1|$1|m|", "~1|$1|m|"},
		{"SMEMBERS missing", "*0|", "~0|"},
		{"SINTER set set", "*1|$1|m|", "~1|$1|m|"},
		{"SUNION set missing", "*1|$1|m|", "~1|$1|m|"},
		{"SDIFF set missing", "*1|$1|m|", "~1|$1|m|"},
		{"SRANDMEMBER set", "$1|m|", "$1|m|"},
		{"SRANDMEMBER set -2", "*2|$1|m|$1|m|", "*2|$1|m|$1|m|"},
		{"SRANDMEMBER missing", "$-1|", "_|"},
		{"SSCAN set 0", "*2|$1|0|*1|$1|m|", "*2|$1|0|*1|$1|m|"},
		{"SPOP set 1", "*1|$1|m|", "~1|$1|m|"},
		{"SPOP set", "$-1|", "_|"},
		{"ZSCORE z a", "$3|1.5|", ",1.5|"},
		{"ZSCORE z nope", "$-1|", "_|"},
		{"ZMSCORE z a nope c", "*3|$3|1.5|$-1|$3|inf|", "*3|,1.5|_|,inf|"},
		{"ZINCRBY z 1 b", "$1|3|", ",3|"},
		{"ZRANK z nope", "$-1|", "_|"},
		{"ZRANGE z 0 1", "*2|$1|a|$1|b|", "*2|$1|a|$1|b|"},
		{"ZRANGE z 0 1 WITHSCORES", "*4|$1|a|$3|1.5|$1|b|$1|3|", "*2|*2|$1|a|,1.5|*2|$1|b|,3|"},
		{"ZREVRANGE z 0 0 WITHSCORES", "*2|$1|c|$3|inf|", "*1|*2|$1|c|,inf|"},
		{"ZRANGEBYSCORE z 0 2 WITHSCORES", "*2|$1|a|$3|1.5|", "*1|*2|$1|a|,1.5|"},
		{"ZREVRANGEBYSCORE z 2 0 WITHSCORES", "*2|$1|a|$3|1.5|", "*1|*2|$1|a|,1.5|"},
		{"ZRANGE missing 0 -1 WITHSCORES", "*0|", "*0|"},
		{"ZSCAN z 0", "*2|$1|0|*6|$1|a|$3|1.5|$1|b|$1|3|$1|c|$3|inf|", "*2|$1|0|*6|$1|a|$3|1.5|$1|b|$1|3|$1|c|$3|inf|"},
		{"ZPOPMIN z", "*2|$1|a|$3|1.5|", "*2|$1|a|,1.5|"},
		{"ZPOPMIN z 1", "*2|$1|b|$1|3|", "*1|*2|$1|b|,3|"},
		{"ZPOPMIN missing", "*0|", "*0|"},
		{"CONFIG GET maxmemory", "*2|$9|maxmemory|$1|0|", "%1|$9|maxmemory|$1|0|"},
		{"CONFIG GET nosuch", "*0|", "%0|"},
		{"COMMAND DOCS", "*0|", "%0|"},
		{"CLIENT GETNAME", "$-1|", "_|"},
		{"UNSUBSCRIBE", "*3|$11|unsubscribe|$-1|:0|", ">3|$11|unsubscribe|_|:0|"},
	}

	for _, protocol := range []int{2, 3} {
		t.Run("RESP"+itoa(protocol), func(t *testing.T) {
			client := newRESPClient(t, kvs.NewStore())
			for _, command := range setup {
				client.readLineFor(strings.Split(command, " ")...)
			}
			client.doWire(respHelloReply(protocol), "HELLO "+itoa(protocol))

			for _, tt := range tests {
				want := tt.resp2
				if protocol == 3 {
					want = tt.resp3
				}
				client.doWire(want, tt.command)
			}
		})
	}
}

func TestRESPInfoIsVerbatimInRESP3(t *testing.T) {
	client := newRESPClient(t, kvs.NewStore())
	client.doWire(respHelloReply(3), "HELLO 3")

	for command, start := range map[string]string{"INFO": "txt:# Server", "CLIENT INFO": "txt:id=1 "} {
		header := client.readLineFor(strings.Split(command, " ")...)
		if !strings.HasPrefix(header, "=") {
			t.Fatalf("%s header = %q, want a verbatim string", command, header)
		}
		client.expect(start)
		// The rest has the length the header promised, or the next reply would not follow it.
		size := 0
		for _, digit := range header[1:] {
			size = size*10 + int(digit-'0')
		}
		if _, err := client.br.Discard(size - len(start)); err != nil {
			t.Fatal(err)
		}
		client.expect(respCRLF)
	}
}

func TestRESPSwitchesProtocol(t *testing.T) {
	client := newRESPClient(t, kvs.NewStore())

	client.doWire("$-1|", "GET k")
	client.doWire(respHelloReply(3), "HELLO 3")
	client.doWire("_|", "GET k")

	// Without a version, and with one or an option kvs does not know, it stays what it was.
	client.doWire(respHelloReply(3), "HELLO")
	client.doWire("-"+respErrNoProto+"|", "HELLO 4")
	client.doWire("-"+respErrSyntax+"|", "HELLO 2 NOPE")
	client.doWire("_|", "GET k")

	client.doWire(respHelloReply(2), "HELLO 2")
	client.doWire("$-1|", "GET k")
	client.doWire(respHelloReply(2), "HELLO")

	client.doWire(respHelloReply(3), "HELLO 3 SETNAME me")
	client.doWire("$2|me|", "CLIENT GETNAME")
	client.doWire("+RESET|", "RESET")
	client.doWire("$-1|", "GET k")
}

func TestRESPHelloAuthenticatesBeforeItSwitches(t *testing.T) {
	client := newRESPClientWithPassword(t, kvs.NewStore(), "s3cret")

	client.doWire("-"+respErrNoAuth+"|", "HELLO 3")
	client.doWire("-"+respErrWrongPass+"|", "HELLO 3 AUTH default nope")
	client.doWire("+OK|", "AUTH s3cret")
	client.doWire("$-1|", "GET k")
	client.doWire(respHelloReply(3), "HELLO 3 AUTH default s3cret")
	client.doWire("_|", "GET k")
}

func TestRESPTransactionInRESP3(t *testing.T) {
	client := newRESPClient(t, kvs.NewStore())
	client.doWire(respHelloReply(3), "HELLO 3")
	client.doWire(":1|", "HSET h f v")
	client.doWire(":1|", "ZADD z 1 a")

	client.doWire("+OK|", "MULTI")
	for _, command := range []string{"GET k", "HGETALL h", "ZRANGE z 0 -1 WITHSCORES", "LPOP l 2"} {
		client.doWire("+QUEUED|", command)
	}
	client.doWire("*4|_|%1|$1|f|$1|v|*1|*2|$1|a|,1|_|", "EXEC")

	client.doWire("+OK|", "WATCH h")
	client.doWire(":1|", "HSET h g v")
	client.doWire("+OK|", "MULTI")
	client.doWire("+QUEUED|", "GET k")
	client.doWire("_|", "EXEC")

	// A HELLO in the batch holds for what follows it, after EXEC too.
	client.doWire("+OK|", "MULTI")
	client.doWire("+QUEUED|", "HELLO 2")
	client.doWire("+QUEUED|", "GET k")
	client.doWire("*2|"+respHelloReply(2)+"$-1|", "EXEC")
	client.doWire("$-1|", "GET k")
}

func TestRESPScriptInRESP3(t *testing.T) {
	client := newRESPClient(t, kvs.NewStore())
	client.doWire(":1|", "HSET h f v")
	client.doWire(":1|", "ZADD z 1.5 a")

	// Redis reads the tables that name a type for a RESP2 client too. kvs has always answered those with an
	// empty array there, and still does.
	tests := []struct{ script, resp2, resp3 string }{
		{"return {1, false, true}", "*3|:1|$-1|:1|", "*3|:1|_|:1|"},
		{"return nil", "$-1|", "_|"},
		{"return redis.call('GET', 'k') == false", ":1|", ":1|"},
		{"return redis.call('HGETALL', 'h')", "*2|$1|f|$1|v|", "*2|$1|f|$1|v|"},
		{"return redis.call('ZSCORE', 'z', 'a')", "$3|1.5|", "$3|1.5|"},
		{"return redis.call('ZRANGE', 'z', 0, -1, 'WITHSCORES')", "*2|$1|a|$3|1.5|", "*2|$1|a|$3|1.5|"},
		{"return {double = 1.5}", "*0|", ",1.5|"},
		{"return {map = {a = {double = 2}}}", "*0|", "%1|$1|a|,2|"},
		{"return {set = {a = true}}", "*0|", "~1|$1|a|"},
	}
	for _, protocol := range []int{2, 3} {
		client.doWire(respHelloReply(protocol), "HELLO "+itoa(protocol))
		for _, tt := range tests {
			want := tt.resp2
			if protocol == 3 {
				want = tt.resp3
			}
			client.do(strings.ReplaceAll(want, "|", respCRLF), respCmdEval, tt.script, "0")
		}
	}

	client.doWire("+OK|", "MULTI")
	client.do("+QUEUED"+respCRLF, respCmdEval, "return {false, redis.call('HGETALL', 'h')}", "0")
	client.doWire("+QUEUED|", "HGETALL h")
	client.doWire("*2|*2|_|*2|$1|f|$1|v|%1|$1|f|$1|v|", "EXEC")
}

// A push cannot be mistaken for a reply, so a RESP3 subscriber goes on using its connection.
func TestRESPSubscriberInRESP3(t *testing.T) {
	clients := newRESPClients(t, 2)
	subscriber, publisher := clients[0], clients[1]
	subscriber.send("HELLO", "3")
	if header := subscriber.readLine(); header != "%7" {
		t.Fatalf("HELLO header = %q, want a map", header)
	}
	for subscriber.readLine() != "*0" {
		// The rest of the handshake, which other tests check.
	}

	subscriber.doWire(">3|$9|subscribe|$4|news|:1|", "SUBSCRIBE news")
	subscriber.doWire(">3|$10|psubscribe|$2|n*|:2|", "PSUBSCRIBE n*")
	publisher.doWire(":2|", "PUBLISH news hi")
	subscriber.expect(strings.ReplaceAll(
		">3|$7|message|$4|news|$2|hi|>4|$8|pmessage|$2|n*|$4|news|$2|hi|", "|", respCRLF))

	subscriber.doWire("+PONG|", "PING")
	subscriber.doWire("$2|hi|", "PING hi")
	subscriber.doWire("_|", "GET k")
	subscriber.do("_"+respCRLF, respCmdEval, "return redis.call('GET', 'k')", "0")
	subscriber.doWire("+OK|", "MULTI")
	subscriber.doWire("+QUEUED|", "GET k")
	subscriber.doWire("*1|_|", "EXEC")
	subscriber.doWire(">3|$12|punsubscribe|$2|n*|:1|", "PUNSUBSCRIBE")

	// Its own message comes as a push after the reply.
	subscriber.doWire(":1|>3|$7|message|$4|news|$2|me|", "PUBLISH news me")

	// Back in RESP2 a subscriber is held to what RESP2 allows.
	subscriber.send("HELLO", "2")
	if header := subscriber.readLine(); header != "*14" {
		t.Fatalf("HELLO header = %q, want an array", header)
	}
	for subscriber.readLine() != "*0" {
		// The same.
	}
	if line := subscriber.readLineFor("GET", "k"); !strings.HasPrefix(line, "-ERR Can't execute 'get'") {
		t.Fatalf("GET = %q, want it refused", line)
	}
	publisher.doWire(":1|", "PUBLISH news hi")
	subscriber.expect(respMessageFrame("news", "hi"))
}

func TestRESPReplyLimitsInRESP3(t *testing.T) {
	limitReplies(t, 10_000)
	client := newRESPClient(t, kvs.NewStore())
	client.doWire(respHelloReply(3), "HELLO 3")
	client.doWire("+OK|", "SET big "+strings.Repeat("x", 6_000))

	client.doWire("+OK|", "MULTI")
	client.doWire("+QUEUED|", "MGET big big")
	client.doWire("-"+respErrExecReplyTooBig+"|", "EXEC")
	client.do("-"+respErrScriptReplyTooBig+respCRLF, respCmdEval,
		"local v = redis.call('GET', 'big') return {map = {a = v, b = v}}", "0")
	client.doWire("_|", "GET k")
}
