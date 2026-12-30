//go:build linux

// Package guestprotocol is shared by the static Linux init and the host.
// Each connection carries one operation. Only sessions are bidirectional
// after the initial request. Binary payloads never pass through JSON.
package guestprotocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"opensbx/internal/sandbox"
)

const (
	Port        = 10789
	MaxFile     = 4 << 20
	MaxChunk    = 32 << 10
	MaxLog      = 256 << 10
	MaxCommands = 128
	maxHeader   = 512 << 10
)

type Config struct {
	Env                                     []string
	Mounts                                  []sandbox.Mount `json:",omitempty"`
	User, WorkingDir, Address, Gateway, DNS string
	Security                                sandbox.SecurityPolicy
}

type Stats struct {
	Counters           sandbox.Counters `json:",omitzero"`
	CPU                float64
	Usage, Limit, PIDs uint64
}

type Result struct {
	Code       int
	FinishedAt int64
}

type Frame struct {
	SingleSample bool `json:",omitempty"`
	Kind         string
	Config       *Config                 `json:",omitempty"`
	Process      *sandbox.ProcessRequest `json:",omitempty"`
	Window       sandbox.Window          `json:",omitzero"`
	ID           string                  `json:",omitempty"`
	Signal       int                     `json:",omitempty"`
	Path         string                  `json:",omitempty"`
	Stats        *Stats                  `json:",omitempty"`
	Result       *Result                 `json:",omitempty"`
	Results      map[string]Result       `json:",omitempty"`
	Message      string                  `json:",omitempty"`
	Data         []byte                  `json:"-"`
}

func limit(kind string) int {
	switch kind {
	case "write", "file":
		return MaxFile
	case "tail":
		return MaxLog
	case "stdin", "stdout", "stderr":
		return MaxChunk
	default:
		return 0
	}
}

// A versioned prefix bounds both allocations before decoding either body.
func Write(w io.Writer, f Frame) error {
	b, err := json.Marshal(f)
	if err != nil || len(b) > maxHeader || len(f.Data) > limit(f.Kind) {
		return fmt.Errorf("%w: invalid guest frame", sandbox.ErrInvalidInput)
	}
	var h [12]byte
	copy(h[:], "SBX1")
	binary.BigEndian.PutUint32(h[4:], uint32(len(b)))
	binary.BigEndian.PutUint32(h[8:], uint32(len(f.Data)))
	// Send the prefix and JSON in one vsock write. Keep binary payloads
	// separate so large file transfers never need a second copy.
	for _, p := range [][]byte{append(h[:], b...), f.Data} {
		if len(p) == 0 {
			continue
		}
		if n, err := w.Write(p); err != nil {
			return err
		} else if n != len(p) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func Read(r io.Reader) (Frame, error) {
	var h [12]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Frame{}, err
	}
	size, n := binary.BigEndian.Uint32(h[4:]), binary.BigEndian.Uint32(h[8:])
	if string(h[:4]) != "SBX1" || size == 0 || size > maxHeader {
		return Frame{}, errors.New("invalid guest frame header")
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		return Frame{}, err
	}
	var f Frame
	if json.Unmarshal(b, &f) != nil || f.Kind == "" || n > uint32(limit(f.Kind)) || len(f.Results) > MaxCommands {
		return Frame{}, errors.New("invalid guest frame")
	}
	if n > 0 {
		f.Data = make([]byte, n)
		if _, err := io.ReadFull(r, f.Data); err != nil {
			return Frame{}, err
		}
	}
	return f, nil
}

func Failure(err error) Frame {
	f := Frame{Kind: "error", Message: err.Error()}
	if len(f.Message) > 1024 {
		f.Message = f.Message[:1024]
	}
	switch {
	case errors.Is(err, sandbox.ErrCommandNotFound):
		f.Kind = "missing"
	case errors.Is(err, sandbox.ErrCommandFinished):
		f.Kind = "finished"
	case errors.Is(err, sandbox.ErrLogTruncated):
		f.Kind = "truncated"
	case errors.Is(err, sandbox.ErrUnsupported):
		f.Kind = "unsupported"
	case errors.Is(err, sandbox.ErrInvalidInput):
		f.Kind = "invalid"
	}
	return f
}

func (f Frame) Expect(kind string) error {
	if f.Kind == kind {
		return nil
	}
	switch f.Kind {
	case "missing":
		return sandbox.ErrCommandNotFound
	case "finished":
		return sandbox.ErrCommandFinished
	case "truncated":
		return sandbox.ErrLogTruncated
	case "unsupported":
		return fmt.Errorf("%w: %s", sandbox.ErrUnsupported, f.Message)
	case "invalid":
		return sandbox.ErrInvalidInput
	case "error":
		return fmt.Errorf("guest: %.1024s", f.Message)
	default:
		return errors.New("unexpected guest response")
	}
}

func valid(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func ValidateProcess(p *sandbox.ProcessRequest) error {
	if p == nil || p.Command == "" || len(p.Args)+len(p.Env) > 1022 || !valid(p.Command) || !valid(p.Cwd) {
		return sandbox.ErrInvalidInput
	}
	n := len(p.Command) + len(p.Cwd) + 2
	for _, arg := range p.Args {
		n += len(arg) + 1
		if !valid(arg) {
			return sandbox.ErrInvalidInput
		}
	}
	for k, v := range p.Env {
		n += len(k) + len(v) + 2
		if k == "" || strings.Contains(k, "=") || !valid(k) || !valid(v) {
			return sandbox.ErrInvalidInput
		}
	}
	if n > 64<<10 {
		return sandbox.ErrInvalidInput
	}
	return nil
}

func ValidatePath(path string) error {
	if path == "" || len(path) >= 4096 || !valid(path) {
		return sandbox.ErrInvalidInput
	}
	return nil
}
