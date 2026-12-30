package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

func (f *facade) runtimeEvents(ctx context.Context, after *int64) (sandbox.EventBatch, error) {
	source, ok := f.app.(sandbox.EventSource)
	if !ok {
		return sandbox.EventBatch{}, sandbox.ErrUnsupported
	}
	return source.RuntimeEvents(ctx, after)
}

// @Summary List or follow runtime events
// @Description Request text/event-stream to follow. Resume after a committed ID with Last-Event-ID. An expired cursor requires a fresh snapshot.
// @Tags sandboxes
// @Produce json,text/event-stream
// @Param Last-Event-ID header integer false "Exclusive SSE cursor"
// @Success 200 {object} models.SandboxEvents
// @Failure 400,410,500 {object} ErrorResponse
// @Security ApiKeyAuth
// @Router /events [get]
func (h *Handler) runtimeEvents(c *gin.Context) {
	stream := c.GetHeader("Accept") == "text/event-stream"
	var after *int64
	if values := c.Request.Header.Values("Last-Event-ID"); len(values) > 0 {
		n, err := strconv.ParseUint(values[0], 10, 63)
		if !stream || err != nil || len(values) != 1 {
			badRequest(c, "Last-Event-ID requires one nonnegative integer and Accept: text/event-stream")
			return
		}
		after = new(int64(n))
	}
	batch, err := h.app.runtimeEvents(c.Request.Context(), after)
	if errors.Is(err, sandbox.ErrEventCursor) {
		c.JSON(http.StatusGone, ErrorResponse{Code: "EVENT_HISTORY_EXPIRED", Message: "event cursor unavailable; request a fresh snapshot"})
		return
	}
	if err != nil {
		internalError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Vary", "Accept")
	if !stream {
		c.JSON(http.StatusOK, models.SandboxEvents{Events: eventDTOs(batch.Events)})
		return
	}
	c.Header("Content-Type", "text/event-stream")
	controller := http.NewResponseController(c.Writer)
	defer controller.SetWriteDeadline(time.Time{})
	write := func(frame string) error {
		_ = controller.SetWriteDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c.Writer, frame); err != nil {
			return err
		}
		return controller.Flush()
	}
	ctx := c.Request.Context()
	cursor := int64(0)
	if after != nil {
		cursor = *after
	}
	if err := write(": connected\n\n"); err != nil {
		return
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil && h.terminalCtx.Err() == nil {
		for i, e := range eventDTOs(batch.Events) {
			if batch.Events[i].Obsolete || e.Type == "sandbox.expiring" && e.ExpiresAt != nil && !time.Now().Before(*e.ExpiresAt) {
				if write(fmt.Sprintf("id: %d\n\n", e.ID)) != nil {
					return
				}
				cursor = e.ID
				continue
			}
			data, err := json.Marshal(e)
			if err != nil || write(fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", e.ID, e.Type, data)) != nil {
				return
			}
			cursor = e.ID
		}
		if !batch.More {
			select {
			case <-ctx.Done():
				return
			case <-h.terminalCtx.Done():
				return
			case <-ticker.C:
				if write(": heartbeat\n\n") != nil {
					return
				}
				batch.Events = nil
				continue
			case <-batch.Changed:
			}
		}
		batch, err = h.app.runtimeEvents(ctx, &cursor)
		if err != nil {
			if errors.Is(err, sandbox.ErrEventCursor) {
				_ = write("event: error\ndata: {\"code\":\"EVENT_HISTORY_EXPIRED\"}\n\n")
			}
			return
		}
	}
}
