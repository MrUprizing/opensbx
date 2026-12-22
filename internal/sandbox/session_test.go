package sandbox

import (
	"bytes"
	"testing"
)

func TestCanonicalTerminalEOF(t *testing.T) {
	for text, want := range map[string]string{
		"": "\x04", "hello": "\x04\x04", "a\nb": "\x04\x04",
		"hello\n": "\x04", "hello\r": "\x04", "hello\x04": "\x04",
	} {
		var dst bytes.Buffer
		in := TerminalInput{Dst: &dst}
		for _, b := range []byte(text) {
			_, _ = in.Write([]byte{b})
		}
		_, _ = in.Write(nil)
		in.EOF()
		if dst.String() != text+want {
			t.Errorf("input %q: got %q, want %q", text, dst.String(), text+want)
		}
	}
}
