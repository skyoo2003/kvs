// Package bytetext carries arbitrary bytes through text that has to be UTF-8, which is what JSON
// strings are. encoding/json does not refuse other bytes. It replaces them, and two names that differ
// only there become one.
package bytetext

import (
	"strings"
	"unicode/utf8"
)

// Each byte that is not part of valid UTF-8 becomes the rune base plus the byte, which puts all of them
// in the last 128 code points there are. Those are for private use and mean nothing to anyone else. One
// that is in the text already is escaped byte by byte too, which is what makes Unescape exact.
const (
	base    = 0x10FF00
	escaped = base + 0x80
	// leader starts the UTF-8 of every escaped rune, and of few others.
	leader = "\xf4\x8f"
)

// Escape returns s as valid UTF-8. Text that is valid already comes back as it is.
func Escape(s string) string {
	if utf8.ValidString(s) && !strings.Contains(s, leader) {
		return s
	}

	var out strings.Builder
	for s != "" {
		r, size := utf8.DecodeRuneInString(s)
		if r >= escaped || (r == utf8.RuneError && size == 1) {
			for i := range size {
				out.WriteRune(base + rune(s[i]))
			}
		} else {
			out.WriteString(s[:size])
		}
		s = s[size:]
	}

	return out.String()
}

// Unescape returns the string Escape was given.
func Unescape(s string) string {
	if !strings.Contains(s, leader) {
		return s
	}

	var out strings.Builder
	for s != "" {
		r, size := utf8.DecodeRuneInString(s)
		if r >= escaped {
			out.WriteByte(byte(r - base)) //nolint:gosec // Escaped runes are base plus one byte.
		} else {
			out.WriteString(s[:size])
		}
		s = s[size:]
	}

	return out.String()
}
