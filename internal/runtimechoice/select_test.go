package runtimechoice

import (
	"context"
	"errors"
	"io"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"
)

func TestFirecrackerRequiresExplicitSelectionOnSupportedLinuxHost(t *testing.T) {
	for _, platform := range []string{"linux/amd64", "linux/arm64"} {
		if err := CheckFirecrackerHost(platform); err != nil {
			t.Errorf("%s: %v", platform, err)
		}
	}
	for _, platform := range []string{"linux/386", "linux/riscv64", "darwin/arm64", "windows/amd64"} {
		if err := CheckFirecrackerHost(platform); err == nil {
			t.Errorf("accepted %s", platform)
		}
	}
	for _, goos := range []string{"linux", "darwin", "windows"} {
		got, err := Select(t.Context(), "firecracker", goos, true, nil, nil)
		if goos == "linux" && (runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64") {
			if got != "firecracker" || err != nil {
				t.Errorf("explicit selection = %q, %v", got, err)
			}
		} else if got != "" || err == nil || !strings.Contains(err.Error(), "requires Linux") {
			t.Errorf("unexpected selection on %s: %q, %v", goos, got, err)
		}
	}
	var out strings.Builder
	got, err := Select(t.Context(), "", "darwin", true, strings.NewReader("firecracker\n1\n"), &out)
	if got != "docker" || err != nil || strings.Contains(out.String(), "firecracker") {
		t.Fatalf("unexpected interactive selection %q, %v: %s", got, err, out.String())
	}
}

func TestSelectExplicitRuntimeBypassesInteractiveInput(t *testing.T) {
	for _, runtime := range []string{"docker", "container"} {
		t.Run(runtime, func(t *testing.T) {
			got, err := Select(context.Background(), runtime, "darwin", true, strings.NewReader("2\n"), nil)
			if err != nil || got != runtime {
				t.Fatalf("Select() = %q, %v; want %q", got, err, runtime)
			}
		})
	}
	if _, err := Select(context.Background(), "docker ", "darwin", true, strings.NewReader("2\n"), nil); err == nil {
		t.Fatal("invalid explicit runtime accepted")
	}
}

func TestSelectDefaultsToDockerWithoutInteractiveDarwinTTY(t *testing.T) {
	for _, tc := range []struct {
		name string
		os   string
		tty  bool
	}{{"linux tty", "linux", true}, {"darwin non-tty", "darwin", false}} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Select(context.Background(), "", tc.os, tc.tty, strings.NewReader("2\n"), nil)
			if err != nil || got != "docker" {
				t.Fatalf("Select() = %q, %v; want docker", got, err)
			}
		})
	}
}

func TestSelectInteractiveDefaultsRetriesInvalidAndAcceptsAppleContainer(t *testing.T) {
	var output strings.Builder
	got, err := Select(context.Background(), "", "darwin", true, strings.NewReader("what\n Apple Container \n"), &output)
	if err != nil || got != "container" {
		t.Fatalf("Select() = %q, %v; want container", got, err)
	}
	if !strings.Contains(output.String(), "Please enter") || strings.Count(output.String(), "Select runtime:") != 2 {
		t.Fatalf("unexpected prompt/retry output %q", output.String())
	}
	got, err = Select(context.Background(), "", "darwin", true, strings.NewReader("\n"), &strings.Builder{})
	if err != nil || got != "docker" {
		t.Fatalf("empty selection = %q, %v; want docker", got, err)
	}
}

func TestSelectInteractiveEOFAndCancellation(t *testing.T) {
	if got, err := Select(context.Background(), "", "darwin", true, strings.NewReader(""), &strings.Builder{}); err != nil || got != "docker" {
		t.Fatalf("EOF selection = %q, %v; want docker", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Block the read so EOF cannot race cancellation.
	reader, writer := io.Pipe()
	defer writer.Close()
	_, err := Select(ctx, "", "darwin", true, reader, &strings.Builder{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled selection error = %v, want context.Canceled", err)
	}
}

type promptWriter struct{ remaining int }

func (w *promptWriter) Write(p []byte) (int, error) {
	if w.remaining == 0 {
		return 0, io.ErrClosedPipe
	}
	w.remaining--
	return len(p), nil
}

func TestSelectFailsOnBrokenPromptOrInvalidFinalInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   io.Reader
		out  io.Writer
		want string
	}{
		{"prompt", strings.NewReader("1\n"), &promptWriter{}, io.ErrClosedPipe.Error()},
		{"retry", strings.NewReader("3\n1\n"), &promptWriter{1}, io.ErrClosedPipe.Error()},
		{"read", iotest.ErrReader(io.ErrUnexpectedEOF), io.Discard, "unexpected EOF"},
		{"invalid EOF", strings.NewReader("3"), io.Discard, "invalid runtime selection"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Select(t.Context(), "", "darwin", true, tc.in, tc.out)
			if got != "" || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Select() = %q, %v; want failure containing %q", got, err, tc.want)
			}
		})
	}
}
