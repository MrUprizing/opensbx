package sandbox

import (
	"bytes"
	"io"
	"testing"
)

func TestCanonicalTerminalEOF(t *testing.T) {
	for text, want := range map[string]string{
		"": "\x04", "hello": "\x04\x04", "a\nb": "\x04\x04",
		"hello\n": "\x04", "hello\r": "\x04", "hello\x04": "\x04",
		"\x16": "\x16\x04\x04", "abc\x16": "\x16\x04\x04",
		"abc\x16\x04": "\x04\x04", "\x16\n": "\x04\x04", "\x16\r": "\x04\x04",
		"\x16\x16": "\x04\x04", "\x16\x16\x16": "\x16\x04\x04",
		"\x16\x16\x04": "\x04", "\x16\x04\n": "\x04", "\x16a\r": "\x04",
	} {
		// Each bit selects a boundary between adjacent bytes. Every partition
		// must produce the same wire bytes, even with empty writes in between.
		for cuts := range 1 << max(0, len(text)-1) {
			var dst bytes.Buffer
			in := TerminalInput{Dst: &dst}
			start := 0
			for i := range len(text) {
				if cuts&(1<<i) != 0 || i == len(text)-1 {
					_, _ = in.Write([]byte(text[start : i+1]))
					_, _ = in.Write(nil)
					start = i + 1
				}
			}
			in.EOF()
			if dst.String() != text+want {
				t.Errorf("input %q, cuts %b: got %q, want %q", text, cuts, dst.String(), text+want)
				break
			}
		}
	}
}

type partialTerminalWriter struct {
	bytes.Buffer
	limit int
}

func (w *partialTerminalWriter) Write(p []byte) (int, error) {
	if w.limit >= 0 {
		n, _ := w.Buffer.Write(p[:w.limit])
		w.limit = -1
		return n, io.ErrShortWrite
	}
	return w.Buffer.Write(p)
}

func TestTerminalEOFTracksOnlyWrittenBytes(t *testing.T) {
	const input = "a\x16\x04\n"
	for n, want := range []string{"\x04", "\x04\x04", "\x16\x04\x04", "\x04\x04"} {
		dst := &partialTerminalWriter{limit: n}
		in := TerminalInput{Dst: dst}
		if got, err := in.Write([]byte(input)); got != n || err != io.ErrShortWrite {
			t.Fatalf("write: got %d, %v; want %d, short write", got, err, n)
		}
		in.EOF()
		if dst.String() != input[:n]+want {
			t.Errorf("accepted %d bytes: got %q, want %q", n, dst.String(), input[:n]+want)
		}
	}
}
