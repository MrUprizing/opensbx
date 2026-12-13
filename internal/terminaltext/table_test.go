package terminaltext

import (
	"math"
	"strings"
	"testing"
)

func TestBytesUsesBinaryBoundaries(t *testing.T) {
	for n, want := range map[uint64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB",
		1 << 20: "1.0 MiB", 1 << 30: "1.0 GiB", 1 << 40: "1.0 TiB",
		1 << 50: "1.0 PiB", 1 << 60: "1.0 EiB", math.MaxUint64: "16.0 EiB",
	} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestTableEscapesCellBoundariesAndTerminalControls(t *testing.T) {
	var out strings.Builder
	err := Table(&out, []string{"NAME", "STATUS"}, [][]string{{"demo", "up\tok\n\x1b[0m"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := "NAME  STATUS\ndemo  up\\tok\\n\\x1b[0m\n"; out.String() != want {
		t.Fatalf("table = %q, want %q", out.String(), want)
	}
}
