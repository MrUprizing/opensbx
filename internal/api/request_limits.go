package api

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"opensbx/models"
)

const bodyReadTimeout = 10 * time.Second

func limitRequestBody(c *gin.Context) {
	prepareRequestBody(c)
}

// Only management routes use this reader. MCP also uses the returned bytes
// for metadata extraction without reading the network stream a second time.
func prepareRequestBody(c *gin.Context) []byte {
	if c.Request.Body == nil || c.Request.Body == http.NoBody {
		return nil
	}
	body, err := readRequestBody(c)
	if err == nil {
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
		return body
	}
	status, code := http.StatusBadRequest, "BAD_REQUEST"
	var tooLarge *http.MaxBytesError
	var timeout net.Error
	switch {
	case errors.As(err, &tooLarge):
		status, code = http.StatusRequestEntityTooLarge, "REQUEST_TOO_LARGE"
	case errors.As(err, &timeout) && timeout.Timeout():
		status, code = http.StatusRequestTimeout, "TIMEOUT"
	}
	c.Header("Connection", "close")
	c.AbortWithStatusJSON(status, ErrorResponse{Code: code, Message: "request body must be readable within 1 MiB and 10 seconds"})
	return nil
}

func readRequestBody(c *gin.Context) (body []byte, err error) {
	controller := http.NewResponseController(c.Writer)
	readTimeout := bodyReadTimeout
	if server, ok := c.Request.Context().Value(http.ServerContextKey).(*http.Server); ok && server.ReadTimeout > 0 && server.ReadTimeout < readTimeout {
		readTimeout = server.ReadTimeout
	}
	deadlineErr := controller.SetReadDeadline(time.Now().Add(readTimeout))
	if deadlineErr != nil && !errors.Is(deadlineErr, http.ErrNotSupported) {
		_ = c.Request.Body.Close()
		return nil, deadlineErr
	}
	limited := http.MaxBytesReader(c.Writer, c.Request.Body, models.MaxRequestBytes)
	defer func() {
		if err != nil && deadlineErr == nil {
			// Prevent Close from draining a slow, incomplete rejected body.
			_ = controller.SetReadDeadline(time.Now())
		}
		_ = limited.Close()
		if deadlineErr == nil {
			if resetErr := controller.SetReadDeadline(time.Time{}); err == nil {
				err = resetErr
			}
		}
	}()
	return io.ReadAll(limited)
}
