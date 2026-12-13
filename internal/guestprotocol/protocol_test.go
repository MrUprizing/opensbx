//go:build linux

package guestprotocol

import (
	"bytes"
	"encoding/binary"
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
