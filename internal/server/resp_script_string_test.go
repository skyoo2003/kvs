package server

import (
	"context"
	"strings"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"

	"github.com/skyoo2003/kvs/pkg/kvs"
)

// Everything runs in both the replaced functions and the originals, which have to agree.
func TestRESPScriptStringFunctionsAnswerAsBefore(t *testing.T) {
	run := func(limited bool, expression string) string {
		state := lua.NewState()
		defer state.Close()
		state.SetContext(context.Background())
		if limited {
			respLimitLuaStrings(state)
		}
		if err := state.DoString("local t = {" + expression + "} local s = #t " +
			"for i = 1, 6 do s = s .. '|' .. tostring(t[i]) end return s"); err != nil {
			return "error"
		}

		return state.Get(-1).String()
	}

	for _, expression := range []string{
		`string.find('hello world', 'o w')`, `string.find('hello', 'l+')`, `string.find('hello', '(l)(l)()')`,
		`string.find('hello', 'x')`, `string.find('hello', '')`, `string.find('a.b', '.', 2, true)`,
		`string.find('a.b', '.', 1, true)`, `string.find('hello', 'l', -2)`, `string.find('hello', 'l', -20)`,
		`string.find('hello', 'l', 0)`, `string.find('hello', '%')`, `string.find('hello', '(l')`,
		`string.find('hello', 'l', 20)`, `string.find('hello', '^h')`, `string.find('hello', 'o$')`,
		`string.match('key=value', '(%w+)=(%w+)')`, `string.match('hello', 'l+')`, `string.match('hello', '()ll()')`,
		`string.match('2026-12-25', '(%d+)-(%d+)-(%d+)')`, `string.match('hello', 'l', -1) == nil`,
		`string.match('f(a(b)c)d', '%b()')`, `string.match('abab', '(ab)%1')`, `string.match('x]y', '[]]')`,
		`string.gsub('hello world', 'o', '0')`, `string.gsub('hello', '', '-')`, `string.gsub('hello', 'l', 'L', 1)`,
		`string.gsub('hello', '(h)(e)', '%2%1')`, `string.gsub('hello', 'l', '%0%0')`, `string.gsub('hello', 'l', '%1')`,
		`string.gsub('hello', 'l', '%%')`, `string.gsub('hello', '(l)', '%2')`, `string.gsub('hello', 'l', '%x')`,
		`string.gsub('hello', 'l', '%')`, `string.gsub('hello', '()l', '%1')`, `string.gsub('hello', 'x', 'y')`,
		`string.gsub('$a $b', '%$(%w)', {a = 1})`, `string.gsub('hello', '()l', {[3] = 'x'})`,
		`string.gsub('hello', '(l)(.)', function(a, b) return b .. a end)`,
		`string.gsub('hello', 'l', function() return nil end)`, `string.gsub('hello', 'l', function() return 1 end)`,
		`('x'):rep(3)`, `('x'):rep(0)`, `('x'):rep(-1)`, `(''):rep(1e9)`, `('hello'):gsub('l', 'L')`,
		`(function() local r = '' for k, v in string.gmatch('a=1,b=2', '(%w)=(%w)') do r = r .. k .. v end return r end)()`,
		`(function() local r = '' for w in ('one two'):gmatch('%a+') do r = r .. w .. ';' end return r end)()`,
	} {
		if got, want := run(true, expression), run(false, expression); got != want {
			t.Errorf("%s = %q, want %q", expression, got, want)
		}
	}
}

// None of these reaches another instruction of the interpreter for minutes, or ever.
func TestRESPEvalStopsInsideAStringFunction(t *testing.T) {
	restore := respScriptTimeout
	respScriptTimeout = 50 * time.Millisecond
	t.Cleanup(func() { respScriptTimeout = restore })

	const backtrack = "('a*'):rep(12) .. 'b'"
	for name, script := range map[string]string{
		"find":       "return string.find(('a'):rep(200), " + backtrack + ")",
		"match":      "return string.match(('a'):rep(200), " + backtrack + ")",
		"gmatch":     "return string.gmatch(('a'):rep(200), " + backtrack + ")",
		"gsub":       "return string.gsub(('a'):rep(200), " + backtrack + ", '')",
		"a method":   "return (('a'):rep(200)):find(" + backtrack + ")",
		"in a pcall": "while true do pcall(string.find, ('a'):rep(200), " + backtrack + ") end",
		"brackets":   "return string.find(('('):rep(1e6), '%b()')",
		"a long set": "return string.find(('a'):rep(1e6), '[' .. ('b'):rep(1e5) .. ']')",
		"a capture":  "return string.find(('a'):rep(1e5), '(a*)%1b')",
		"a template": "return #string.gsub(('a'):rep(1e6), '()', ('%%'):rep(100))",
	} {
		t.Run(name, func(t *testing.T) {
			client := newRESPClient(t, kvs.NewStore())
			started := time.Now()
			if line := client.readLineFor(respCmdEval, script, "0"); !strings.HasPrefix(line, "-ERR Script exceeded") {
				t.Errorf("reply = %q, want the time limit error", line)
			}
			if took := time.Since(started); took > 3*time.Second {
				t.Errorf("it took %v to stop", took)
			}
		})
	}
}

func TestRESPScriptStringsAreLimited(t *testing.T) {
	restore := respMaxLuaString
	respMaxLuaString = 1000
	t.Cleanup(func() { respMaxLuaString = restore })
	client := newRESPClient(t, kvs.NewStore())

	client.do(":1000"+respCRLF, respCmdEval, "return #('ab'):rep(500)", "0")
	for _, script := range []string{
		"return ('ab'):rep(501)", "return ('ab'):rep(2^62)",
		"return string.gsub(('a'):rep(500), 'a', 'xyz')",
	} {
		if line := client.readLineFor(respCmdEval, script, "0"); !strings.Contains(line, respErrLuaStringTooBig) {
			t.Errorf("%s = %q, want %q", script, line, respErrLuaStringTooBig)
		}
	}
}

// The parser calls itself for every open capture, and a stack that runs out ends the process.
func TestRESPScriptPatternsHaveAtMost32Captures(t *testing.T) {
	client := newRESPClient(t, kvs.NewStore())

	client.do(":1"+respCRLF, "EVAL", "return string.find('a', ('('):rep(32) .. 'a' .. (')'):rep(32))", "0")
	for _, pattern := range []string{"('('):rep(2e7)", "('()'):rep(33)", "('(a?)'):rep(33)"} {
		line := client.readLineFor("EVAL", "return string.find('a', "+pattern+")", "0")
		if !strings.Contains(line, "too many captures") {
			t.Errorf("a pattern of %s = %q, want an error about too many captures", pattern, line)
		}
	}
}
