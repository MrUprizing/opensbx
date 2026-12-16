//go:build linux

package guestprotocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"opensbx/internal/sandbox"
)

func TestFragmentedFramesAndBinaryData(t *testing.T) {
	var wire bytes.Buffer
	payload := []byte{0, 0xff, '\n', 'S', 'B', 'X', '1'}
	for _, f := range []Frame{{Kind: "stdin", Data: payload}, {Kind: "exit", Result: &Result{Code: 37}}} {
		if err := Write(&wire, f); err != nil {
			t.Fatal(err)
		}
	}
	r := iotest.OneByteReader(&wire)
	f, err := Read(r)
	if err != nil || f.Kind != "stdin" || !bytes.Equal(f.Data, payload) {
		t.Fatalf("input: %+v %v", f, err)
	}
	f, err = Read(r)
	if err != nil || f.Result == nil || f.Result.Code != 37 {
		t.Fatalf("exit: %+v %v", f, err)
	}
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestFrameTransportErrors(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	if err := r.CloseWithError(io.ErrUnexpectedEOF); err != nil {
		t.Fatal(err)
	}
	if err := Write(w, Frame{Kind: "ping"}); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("write to disconnected peer: %v", err)
	}
	if _, err := Read(strings.NewReader("SBX1")); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial frame prefix: %v", err)
	}
}

func TestWriteRejectsInvalidFramesAndShortWrites(t *testing.T) {
	for _, frame := range []Frame{
		{Kind: "stdin", Data: make([]byte, MaxChunk+1)},
		{Kind: "unknown", Data: []byte("x")},
		{Kind: "write", Data: make([]byte, MaxFile+1)},
		{Kind: "ping", Message: strings.Repeat("x", maxHeader)},
	} {
		err := Write(io.Discard, frame)
		if !errors.Is(err, sandbox.ErrInvalidInput) {
			t.Fatalf("Write(%q) error = %v", frame.Kind, err)
		}
	}
	if err := Write(shortWriter{}, Frame{Kind: "ping"}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write error = %v", err)
	}
}

func TestReadRejectsMalformedAndTruncatedFrames(t *testing.T) {
	for _, wire := range [][]byte{
		[]byte("NOPE" + strings.Repeat("\x00", 8)),
		append([]byte("SBX1"), make([]byte, 8)...),
		append([]byte("SBX1\x00\x00\x00\x02\x00\x00\x00\x00"), '{', '}'),
		append([]byte("SBX1\x00\x00\x00\x0b\x00\x00\x00\x00"), []byte(`{"Kind":`)...),
		append([]byte("SBX1\x00\x00\x00\x04\x00\x00\x00\x00"), []byte(`{"Kind":"stdin"}`)...),
		append([]byte("SBX1\x00\x00\x00\x10\x00\x00\x00\x02"), []byte(`{"Kind":"stdin"}`)...),
	} {
		if _, err := Read(bytes.NewReader(wire)); err == nil {
			t.Fatalf("Read accepted malformed frame %q", wire)
		}
	}
	results := make(map[string]Result)
	for i := range MaxCommands + 1 {
		results[string(rune('a'+i))] = Result{}
	}
	var oversizedResults bytes.Buffer
	raw, err := json.Marshal(Frame{Kind: "exit", Results: results})
	if err != nil {
		t.Fatal(err)
	}
	var header [12]byte
	copy(header[:4], "SBX1")
	binary.BigEndian.PutUint32(header[4:8], uint32(len(raw)))
	oversizedResults.Write(header[:])
	oversizedResults.Write(raw)
	if _, err := Read(&oversizedResults); err == nil {
		t.Fatal("Read accepted too many command results")
	}
}

func TestFailureAndExpectMapGuestErrors(t *testing.T) {
	for _, tc := range []struct {
		err  error
		kind string
		want error
	}{
		{sandbox.ErrCommandNotFound, "missing", sandbox.ErrCommandNotFound},
		{sandbox.ErrCommandFinished, "finished", sandbox.ErrCommandFinished},
		{sandbox.ErrLogTruncated, "truncated", sandbox.ErrLogTruncated},
		{sandbox.ErrUnsupported, "unsupported", sandbox.ErrUnsupported},
		{sandbox.ErrInvalidInput, "invalid", sandbox.ErrInvalidInput},
		{errors.New("backend failed"), "error", nil},
	} {
		frame := Failure(tc.err)
		if frame.Kind != tc.kind {
			t.Fatalf("Failure kind = %q, want %q", frame.Kind, tc.kind)
		}
		if err := frame.Expect("success"); tc.want != nil && !errors.Is(err, tc.want) {
			t.Fatalf("Expect error = %v, want %v", err, tc.want)
		}
	}
	if got := Failure(errors.New(strings.Repeat("x", 2048))); len(got.Message) != 1024 {
		t.Fatalf("Failure message length = %d", len(got.Message))
	}
	if err := (Frame{Kind: "success"}).Expect("success"); err != nil {
		t.Fatal(err)
	}
	if err := (Frame{Kind: "wat"}).Expect("success"); err == nil {
		t.Fatal("Expect accepted unknown response")
	}
	if err := (Frame{Kind: "error", Message: strings.Repeat("x", 2048)}).Expect("ok"); err == nil || len(err.Error()) > 1031 {
		t.Fatalf("unbounded guest error: %v", err)
	}
}

func TestValidatePathRejectsEmptyLongAndInvalidUTF8(t *testing.T) {
	for _, path := range []string{"", strings.Repeat("x", 4096), string([]byte{0xff}), "nul\x00byte"} {
		if err := ValidatePath(path); !errors.Is(err, sandbox.ErrInvalidInput) {
			t.Errorf("ValidatePath(%q) error = %v", path, err)
		}
	}
	if err := ValidatePath("/tmp/file"); err != nil {
		t.Fatal(err)
	}
}

func TestDeclaredLengthsRejectedBeforePayloadRead(t *testing.T) {
	for _, tc := range []struct {
		kind string
		n    uint32
	}{
		{"write", MaxFile + 1}, {"stdin", MaxChunk + 1}, {"tail", MaxLog + 1}, {"ok", 1}, {"unknown", 1},
	} {
		var wire bytes.Buffer
		if err := Write(&wire, Frame{Kind: tc.kind}); err != nil {
			t.Fatal(err)
		}
		binary.BigEndian.PutUint32(wire.Bytes()[8:], tc.n)
		if _, err := Read(&wire); err == nil || errors.Is(err, io.EOF) {
			t.Fatalf("%s: %v", tc.kind, err)
		}
	}
	if _, err := Read(strings.NewReader("SBX1\xff\xff\xff\xff\x00\x00\x00\x00")); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("header: %v", err)
	}
}

func TestProcessInputLimits(t *testing.T) {
	for _, p := range []sandbox.ProcessRequest{
		{}, {Command: "x", Args: []string{"a\x00b"}}, {Command: "x", Env: map[string]string{"a=b": "unsafe"}},
		{Command: "x", Args: make([]string, 1025)}, {Command: "x", Cwd: strings.Repeat("a", 64<<10)},
	} {
		if err := ValidateProcess(&p); !errors.Is(err, sandbox.ErrInvalidInput) {
			t.Fatalf("invalid request accepted: %v", err)
		}
	}
	if err := ValidateProcess(&sandbox.ProcessRequest{Command: "echo", Args: []string{"--", "", "$HOME\n"}, Env: map[string]string{"A": "b=c"}}); err != nil {
		t.Fatal(err)
	}
}
