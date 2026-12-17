package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/sync/semaphore"
	"opensbx/internal/sandbox"
	"opensbx/internal/transfer"
)

const transferTimeout = 30 * time.Minute

// REST and MCP share one process-wide staging budget. Never wait for more
// space while already holding a partial archive.
var (
	uploadSlots  = make(chan struct{}, 4)
	stageBytes   = semaphore.NewWeighted(transfer.MaxTransferBytes)
	errStageBusy = errors.New("upload staging capacity exhausted; retry later")
)

type stageWriter struct {
	ctx      context.Context
	file     *os.File
	reserved int64
}

func (w *stageWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n := int64(len(p))
	if !stageBytes.TryAcquire(n) {
		return 0, errStageBusy
	}
	w.reserved += n
	return w.file.Write(p)
}

// Only the guest shell interprets this fixed program. Paths are positional
// arguments, never shell source. Verify stdin length before publishing.
const putScript = `set -eu
dest=$1
parent=$(dirname -- "$dest")
mkdir -p -- "$parent"
if [ -e "$dest" ] || [ -L "$dest" ]; then exit 1; fi
tmp=$(mktemp -d "$parent/.opensbx-transfer.XXXXXX")
trap 'rm -rf -- "$tmp"' EXIT
cat > "$tmp/data"
test "$(wc -c < "$tmp/data")" -eq "$2"
if [ "$3" = tar ]; then
  mkdir "$tmp/tree"
  tar -xpf "$tmp/data" -C "$tmp/tree"
  # Reserve the exact destination before replacing our own empty directory.
  mkdir -- "$dest"
  if ! mv -T -- "$tmp/tree" "$dest"; then
    rmdir -- "$dest"
    exit 1
  fi
else
  chmod "$3" "$tmp/data"
  ln -T -- "$tmp/data" "$dest"
fi`

const getScript = `set -eu
test -e "$1" && test ! -L "$1"
exec tar -C "$(dirname -- "$1")" -cf - -- "$(basename -- "$1")"`

func (h *Handler) registerTransfers(v1 *gin.RouterGroup) {
	const route = "/sandboxes/:id/files/transfer"
	v1.PUT(route, h.push)
	v1.GET(route, limitRequestBody, h.pull)
}

func (f *facade) transfer(ctx context.Context, id, guest, script string, in io.ReadCloser, out io.Writer, extra ...string) error {
	if !path.IsAbs(guest) || guest == "/" || path.Clean(guest) != guest || strings.ContainsAny(guest, "\x00\r\n") {
		return fmt.Errorf("%w: expected an absolute, clean guest path below /", sandbox.ErrInvalidInput)
	}
	app, ok := f.app.(sandbox.SessionRuntime)
	if !ok {
		return sandbox.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(ctx, transferTimeout)
	defer cancel()
	req := sandbox.ProcessRequest{Command: "/bin/sh", Args: append([]string{"-c", script, "opensbx-transfer", guest}, extra...)}
	code, err := app.Session(ctx, sandbox.SandboxID(id), req, sandbox.Session{Input: in, Out: out, Err: io.Discard})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("guest transfer exited with status %d; check paths, permissions and guest utilities", code)
	}
	return nil
}

func (f *facade) transferPush(ctx context.Context, id, guest, mode string, body io.Reader) error {
	select {
	case uploadSlots <- struct{}{}:
		defer func() { <-uploadSlots }()
	default:
		return errStageBusy
	}
	stage, err := os.CreateTemp("", "opensbx-upload-*")
	if err != nil {
		return err
	}
	dst := &stageWriter{ctx: ctx, file: stage}
	defer func() { stageBytes.Release(dst.reserved) }()
	defer os.Remove(stage.Name())
	defer stage.Close()
	if mode == "tar" {
		err = transfer.NormalizeTar(body, dst)
	} else {
		_, err = io.Copy(dst, body)
	}
	if err != nil {
		return err
	}
	if _, err = stage.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return f.transfer(ctx, id, guest, putScript, stage, io.Discard, strconv.FormatInt(dst.reserved, 10), mode)
}

type idleReader struct {
	io.Reader
	controller *http.ResponseController
	end        time.Time
}

func (r idleReader) Read(p []byte) (int, error) {
	until := time.Now().Add(30 * time.Second)
	if r.end.Before(until) {
		until = r.end
	}
	_ = r.controller.SetReadDeadline(until)
	return r.Reader.Read(p)
}

// @Summary Upload a binary file or a directory archive to a new path
// @Tags files
// @Accept application/octet-stream,application/x-tar
// @Param id path string true "Sandbox ID"
// @Param path query string true "Absolute guest destination"
// @Param executable query bool false "Mark a raw file executable"
// @Param body body string true "Raw bytes or tar (1 GiB maximum)"
// @Success 204
// @Failure 400,404,408,413,415,500,503 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /sandboxes/{id}/files/transfer [put]
func (h *Handler) push(c *gin.Context) {
	mode := "0644"
	switch c.ContentType() {
	case "application/x-tar":
		mode = "tar"
	case "application/octet-stream":
		if c.Query("executable") == "true" {
			mode = "0755"
		}
	default:
		c.AbortWithStatus(http.StatusUnsupportedMediaType)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), transferTimeout)
	defer cancel()
	end, _ := ctx.Deadline()
	controller := http.NewResponseController(c.Writer)
	defer controller.SetReadDeadline(time.Time{})
	body := http.MaxBytesReader(c.Writer, c.Request.Body, transfer.MaxTransferBytes)
	err := h.app.transferPush(ctx, c.Param("id"), c.Query("path"), mode, idleReader{body, controller, end})
	var large *http.MaxBytesError
	var timeout net.Error
	switch {
	case err == nil:
		c.Status(http.StatusNoContent)
	case errors.Is(err, errStageBusy):
		c.AbortWithStatusJSON(503, ErrorResponse{Code: "BUSY", Message: err.Error()})
	case errors.As(err, &large):
		c.AbortWithStatusJSON(413, ErrorResponse{Code: "REQUEST_TOO_LARGE", Message: "transfer exceeds 1 GiB"})
	case errors.As(err, &timeout) && timeout.Timeout():
		requestTimeout(c, "transfer timed out")
	case errors.Is(err, transfer.ErrInvalidArchive):
		badRequest(c, "invalid directory archive")
	default:
		internalError(c, err)
	}
}

type download struct {
	dst        io.Writer
	controller *http.ResponseController
	remaining  int64
}

func (w *download) Write(data []byte) (int, error) {
	if int64(len(data)) > w.remaining {
		return 0, errors.New("download exceeds 1 GiB")
	}
	w.remaining -= int64(len(data))
	_ = w.controller.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return w.dst.Write(data)
}

// @Summary Download a guest file or directory as tar
// @Description Require X-OpenSBX-Transfer-Status: complete trailer and validate untrusted archive entries before extraction.
// @Tags files
// @Produce application/x-tar
// @Param id path string true "Sandbox ID"
// @Param path query string true "Absolute guest source"
// @Success 200 {file} file
// @Failure 400,404,408,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /sandboxes/{id}/files/transfer [get]
func (h *Handler) pull(c *gin.Context) {
	const status = "X-OpenSBX-Transfer-Status"
	c.Header("Trailer", status)
	c.Header("Content-Type", "application/x-tar")
	w := &download{c.Writer, http.NewResponseController(c.Writer), transfer.MaxTransferBytes}
	defer w.controller.SetWriteDeadline(time.Time{})
	err := h.app.transfer(c.Request.Context(), c.Param("id"), c.Query("path"), getScript, nil, w)
	if err != nil {
		if !c.Writer.Written() {
			c.Writer.Header().Del("Trailer")
			c.Writer.Header().Del("Content-Type")
			internalError(c, err)
		}
		return
	}
	c.Writer.Flush()
	c.Header(status, "complete")
}
