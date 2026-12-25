package server

import (
	"context"
	"strings"

	lua "github.com/yuin/gopher-lua"

	"github.com/skyoo2003/kvs/internal/luapattern"
	"github.com/skyoo2003/kvs/internal/resp"
)

// The time limit of a script is checked between two instructions of the interpreter, so a library function
// is out of its reach until it returns. The ones that can take longer than their input is long are here
// again, in a form that stops in time. They answer what the originals do.

// respMaxLuaString is the longest string they build, which is the longest value a key can hold.
// A variable rather than a constant so its tests need not fill it.
var respMaxLuaString = resp.MaxBulkLength

const respErrLuaStringTooBig = "resulting string too large"

func respLimitLuaStrings(state *lua.LState) {
	table, _ := state.GetGlobal(lua.StringLibName).(*lua.LTable)
	state.SetFuncs(table, map[string]lua.LGFunction{
		"find":   respLuaFind,
		"match":  respLuaMatch,
		"gmatch": respLuaGmatch,
		"gfind":  respLuaGmatch,
		"gsub":   respLuaGsub,
		"rep":    respLuaRep,
	})
}

func respLuaMatches(state *lua.LState, text, pattern string, from, limit int) []*luapattern.MatchData {
	ctx := state.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	matches, err := luapattern.Find(ctx, pattern, []byte(text), from, limit)
	if err != nil {
		state.RaiseError("%s", err.Error())
	}

	return matches
}

// respLuaCapture is the value of one capture: a position, or the text between two.
func respLuaCapture(text string, match *luapattern.MatchData, index int) lua.LValue {
	if match.IsPosCapture(index) {
		return lua.LNumber(match.Capture(index))
	}

	return lua.LString(text[match.Capture(index):match.Capture(index+1)])
}

// respPushLuaCaptures pushes the captures of a match, and says how many. Index 0 is the whole match.
func respPushLuaCaptures(state *lua.LState, text string, match *luapattern.MatchData) int {
	for i := 2; i < match.CaptureLength(); i += 2 {
		state.Push(respLuaCapture(text, match, i))
	}

	return match.CaptureLength()/2 - 1
}

// respLuaStart turns the position a search is to start at, which counts from the end if negative, into
// an offset.
func respLuaStart(text string, position int) int {
	if position < 0 {
		position += len(text) + 1
	}

	return max(position-1, 0)
}

func respLuaFind(state *lua.LState) int {
	text, pattern := state.CheckString(1), state.CheckString(2)
	if pattern == "" {
		state.Push(lua.LNumber(1))
		state.Push(lua.LNumber(0))

		return 2
	}
	from := respLuaStart(text, state.OptInt(3, 1))

	if lua.LVAsBool(state.Get(4)) {
		at := -1
		if from <= len(text) {
			at = strings.Index(text[from:], pattern)
		}
		if at < 0 {
			state.Push(lua.LNil)

			return 1
		}
		state.Push(lua.LNumber(from + at + 1))
		state.Push(lua.LNumber(from + at + len(pattern)))

		return 2
	}

	matches := respLuaMatches(state, text, pattern, from, 1)
	if len(matches) == 0 {
		state.Push(lua.LNil)

		return 1
	}
	state.Push(lua.LNumber(matches[0].Capture(0) + 1))
	state.Push(lua.LNumber(matches[0].Capture(1)))

	return 2 + respPushLuaCaptures(state, text, matches[0])
}

func respLuaMatch(state *lua.LState) int {
	text, pattern := state.CheckString(1), state.CheckString(2)

	matches := respLuaMatches(state, text, pattern, respLuaStart(text, state.OptInt(3, 1)), 1)
	if len(matches) == 0 {
		state.Push(lua.LNil)

		return 1
	}

	return respPushLuaMatch(state, text, matches[0])
}

// respPushLuaMatch pushes the captures of a match, or the whole of it if it has none.
func respPushLuaMatch(state *lua.LState, text string, match *luapattern.MatchData) int {
	if match.CaptureLength() == 2 {
		state.Push(respLuaCapture(text, match, 0))

		return 1
	}

	return respPushLuaCaptures(state, text, match)
}

func respLuaGmatch(state *lua.LState) int {
	text, pattern := state.CheckString(1), state.CheckString(2)

	matches := respLuaMatches(state, text, pattern, 0, -1)
	state.Push(state.NewFunction(func(state *lua.LState) int {
		if len(matches) == 0 {
			state.Push(lua.LNil)

			return 1
		}
		match := matches[0]
		matches = matches[1:]

		return respPushLuaMatch(state, text, match)
	}))

	return 1
}

func respLuaGsub(state *lua.LState) int {
	text, pattern := state.CheckString(1), state.CheckString(2)
	state.CheckTypes(3, lua.LTString, lua.LTTable, lua.LTFunction)
	replacement := state.CheckAny(3)

	matches := respLuaMatches(state, text, pattern, 0, state.OptInt(4, -1))

	built := respLuaBuilder{state: state}
	done := 0
	for _, match := range matches {
		built.add(text[done:match.Capture(0)])
		done = match.Capture(1)
		built.addReplacement(text, match, replacement)
	}
	built.add(text[done:])

	state.Push(lua.LString(built.String()))
	state.Push(lua.LNumber(len(matches)))

	return 2
}

// respLuaBuilder puts a string together, and raises an error in the script when it takes too long or gets
// too large.
type respLuaBuilder struct {
	strings.Builder
	state *lua.LState
}

func (b *respLuaBuilder) add(piece string) {
	if b.Len()+len(piece) > respMaxLuaString {
		b.state.RaiseError(respErrLuaStringTooBig)
	}
	_, _ = b.WriteString(piece) // It never fails.
}

// addReplacement adds what a match is replaced with: a template, or what a table or a function has for its
// first capture. Those two keep the match by answering nil or false.
func (b *respLuaBuilder) addReplacement(text string, match *luapattern.MatchData, replacement lua.LValue) {
	// A long template can come to nothing at every match, so the size does not bound the time.
	if ctx := b.state.Context(); ctx != nil && ctx.Err() != nil {
		b.state.RaiseError("%s", ctx.Err().Error())
	}

	var value lua.LValue
	switch replacement := replacement.(type) {
	case *lua.LTable:
		index := 0
		if match.CaptureLength() > 2 {
			index = 2
		}
		value = b.state.GetTable(replacement, respLuaCapture(text, match, index))
	case *lua.LFunction:
		b.state.Push(replacement)
		b.state.Call(respPushLuaMatch(b.state, text, match), 1)
		value = b.state.Get(-1)
		b.state.Pop(1)
	default:
		b.addTemplate(text, match, lua.LVAsString(replacement))

		return
	}

	if lua.LVIsFalse(value) {
		b.add(text[match.Capture(0):match.Capture(1)])
	} else {
		b.add(lua.LVAsString(value))
	}
}

// addTemplate adds a template with its %0 to %9 filled in and its %% made one.
func (b *respLuaBuilder) addTemplate(text string, match *luapattern.MatchData, template string) {
	for {
		at := strings.IndexByte(template, '%')
		if at < 0 || at == len(template)-1 {
			b.add(template)

			return
		}
		b.add(template[:at])

		switch next := template[at+1]; {
		case next == '%':
			b.add("%")
		case next >= '0' && next <= '9':
			index := 2 * int(next-'0')
			if index == 2 && match.CaptureLength() == 2 {
				index = 0 // With no captures, %1 is the whole match.
			}
			if index >= match.CaptureLength() {
				b.state.RaiseError("invalid capture index")
			}
			b.add(lua.LVAsString(respLuaCapture(text, match, index)))
		default:
			b.add(template[at : at+2])
		}
		template = template[at+2:]
	}
}

func respLuaRep(state *lua.LState) int {
	text, count := state.CheckString(1), max(state.CheckInt(2), 0)
	if text != "" && count > respMaxLuaString/len(text) {
		state.RaiseError(respErrLuaStringTooBig)
	}
	state.Push(lua.LString(strings.Repeat(text, count)))

	return 1
}
