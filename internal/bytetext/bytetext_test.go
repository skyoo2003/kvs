package bytetext_test

import (
	"encoding/json"
	"testing"
	"unicode/utf8"

	"github.com/skyoo2003/kvs/internal/bytetext"
)

func TestTextIsLeftAlone(t *testing.T) {
	for _, text := range []string{"", "hello", "키", "\x00\x7f", "\ufffd", "\U0010ff7f"} {
		if got := bytetext.Escape(text); got != text {
			t.Errorf("Escape(%q) = %q, want it unchanged", text, got)
		}
	}
}

func FuzzEscapeSurvivesJSON(f *testing.F) {
	all := make([]byte, 256)
	for i := range all {
		all[i] = byte(i)
	}
	for _, seed := range []string{
		string(all), "a\xffb", "\xf4\x8f", "\xed\xa0\x80", "\U0010ff80", "\U0010ffff", "\U0010ff80\xff", "키\xed\x82",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, want string) {
		escaped := bytetext.Escape(want)
		if !utf8.ValidString(escaped) {
			t.Fatalf("Escape(%q) = %q, which is not UTF-8", want, escaped)
		}

		data, err := json.Marshal(escaped)
		if err != nil {
			t.Fatalf("Marshal() error = %v", err)
		}
		var decoded string
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("Unmarshal() error = %v", err)
		}
		if got := bytetext.Unescape(decoded); got != want {
			t.Errorf("came back as %q, want %q", got, want)
		}
	})
}
