package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"opensbx/internal/client"
	"opensbx/internal/terminaltext"
	"opensbx/internal/transfer"
)

// transferFiles is the CLI integration point for push/pull. pos is
// TARGET, LOCAL/GUEST, GUEST/LOCAL; sandbox ID resolution happens upstream.
func transferFiles(ctx context.Context, c *client.Client, action, id string, pos []string, asJSON bool, out, stderr io.Writer) error {
	if len(pos) != 3 {
		return fmt.Errorf("file %s requires TARGET and two paths", action)
	}
	result := struct {
		Action  string `json:"action"`
		Sandbox string `json:"sandbox_id"`
		Path    string `json:"path"`
		Status  string `json:"status"`
	}{Action: action, Sandbox: id, Status: "complete"}
	switch action {
	case "push":
		local, guest := pos[1], pos[2]
		info, err := os.Lstat(local)
		if err != nil {
			return err
		}
		var src *os.File
		media := "application/octet-stream"
		if info.IsDir() {
			media = "application/x-tar"
			src, err = os.CreateTemp("", "opensbx-push-*")
			if err != nil {
				return err
			}
			defer os.Remove(src.Name())
			defer src.Close()
			if err := prepareDirectoryUpload(local, src); err != nil {
				return err
			}
		} else if info.Mode().IsRegular() {
			if info.Size() > transfer.MaxTransferBytes {
				return fmt.Errorf("transfer exceeds 1 GiB")
			}
			src, err = os.Open(local)
			if err != nil {
				return err
			}
			defer src.Close()
		} else {
			return fmt.Errorf("local source must be a regular file or directory")
		}
		source := io.Reader(src)
		if !asJSON && terminaltext.IsTTY(stderr) {
			source = &progressReader{r: src, stderr: stderr, action: "Uploading"}
		}
		err = c.UploadTransfer(ctx, id, guest, media, info.Mode().IsRegular() && info.Mode()&0111 != 0, source)
		if err != nil {
			return err
		}
		result.Path = guest
	case "pull":
		guest, local := pos[1], pos[2]
		file, err := os.CreateTemp("", "opensbx-pull-*.tar")
		if err != nil {
			return err
		}
		name := file.Name()
		defer os.Remove(name)
		var destination io.Writer = file
		if !asJSON && terminaltext.IsTTY(stderr) {
			destination = &progressWriter{w: file, stderr: stderr, action: "Downloading"}
		}
		err = c.DownloadTransfer(ctx, id, guest, destination)
		if !asJSON && terminaltext.IsTTY(stderr) {
			_, _ = fmt.Fprintln(stderr)
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if err := transfer.ExtractDownload(name, local, guest); err != nil {
			return err
		}
		result.Path = local
	default:
		return fmt.Errorf("unknown file transfer action %q", action)
	}
	if asJSON {
		return output(out, result, true)
	}
	_, err := fmt.Fprintf(out, "%s %s %s\n", action, terminaltext.Escape(result.Path, false), result.Status)
	return err
}

func prepareDirectoryUpload(dir string, dst io.WriteSeeker) error {
	if err := transfer.CreateTarContents(dir, dst); err != nil {
		return err
	}
	_, err := dst.Seek(0, io.SeekStart)
	return err
}

type progressReader struct {
	r      io.Reader
	stderr io.Writer
	action string
	n      int64
}

func (r *progressReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	if n > 0 {
		_, _ = fmt.Fprintf(r.stderr, "\r%s %d bytes", r.action, r.n)
	}
	if err == io.EOF {
		_, _ = fmt.Fprintln(r.stderr)
	}
	return n, err
}

type progressWriter struct {
	w      io.Writer
	stderr io.Writer
	action string
	n      int64
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.n += int64(n)
	if n > 0 {
		_, _ = fmt.Fprintf(w.stderr, "\r%s %d bytes", w.action, w.n)
	}
	return n, err
}
