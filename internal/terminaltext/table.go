package terminaltext

import (
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/mattn/go-isatty"
)

func IsTTY(out io.Writer) bool {
	if w, ok := out.(interface{ Unwrap() io.Writer }); ok {
		out = w.Unwrap()
	}
	f, ok := out.(*os.File)
	return ok && (isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd()))
}

func Table(out io.Writer, header []string, rows [][]string) error {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if _, disabled := os.LookupEnv("NO_COLOR"); !disabled && os.Getenv("TERM") != "dumb" && IsTTY(out) {
		if _, err := io.WriteString(out, "\x1b[1m"); err != nil {
			return err
		}
		header[len(header)-1] += "\x1b[0m"
	}
	fmt.Fprintln(w, strings.Join(header, "\t"))
	for _, row := range rows {
		for i, cell := range row {
			row[i] = Escape(cell, false)
		}
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	return w.Flush()
}

func Bytes(n uint64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	size := float64(n)
	for _, unit := range []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"} {
		size /= 1024
		if size < 1024 {
			return fmt.Sprintf("%.1f %s", size, unit)
		}
	}
	return fmt.Sprintf("%d B", n)
}
