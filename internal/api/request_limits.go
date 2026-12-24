package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"
	"opensbx/models"
)

const bodyReadTimeout = 10 * time.Second

func limitRequestBody(c *gin.Context) {
	prepareRequestBody(c)
}

// Bind a single document before dispatch, retaining the models' binding tags.
func bindOneJSON(c *gin.Context, dst any) bool {
	dec := json.NewDecoder(c.Request.Body)
	if dec.Decode(dst) != nil || dec.Decode(new(json.RawMessage)) != io.EOF {
		badRequest(c, "body must contain exactly one JSON object")
		return false
	}
	if err := binding.Validator.ValidateStruct(dst); err != nil {
		badRequest(c, err.Error())
		return false
	}
	return true
}

// encoding/json silently replaces malformed UTF-8 and unpaired UTF-16 escapes.
// Check the original bytes before decoding; leave JSON syntax to the decoder.
func validJSONUnicode(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	for {
		i := bytes.IndexByte(data, '\\')
		if i < 0 {
			return true
		}
		data = data[i+1:]
		if len(data) == 0 {
			return false
		}
		if data[0] != 'u' {
			data = data[1:] // Includes escaped backslashes.
			continue
		}
		if len(data) < 5 {
			return false
		}
		high, err := strconv.ParseUint(string(data[1:5]), 16, 16)
		if err != nil {
			return false
		}
		data = data[5:]
		if !utf16.IsSurrogate(rune(high)) {
			continue
		}
		if len(data) < 6 || data[0] != '\\' || data[1] != 'u' {
			return false
		}
		low, err := strconv.ParseUint(string(data[2:6]), 16, 16)
		if err != nil || utf16.DecodeRune(rune(high), rune(low)) == utf8.RuneError {
			return false
		}
		data = data[6:]
	}
}

// Only management routes use this reader. MCP also uses the returned bytes
// for metadata extraction without reading the network stream a second time.
func prepareRequestBody(c *gin.Context) []byte {
	if c.Request.Body == nil || c.Request.Body == http.NoBody {
		return nil
	}
	body, err := readRequestBody(c)
	if err == nil {
		if !validJSONUnicode(body) {
			c.AbortWithStatusJSON(http.StatusBadRequest, ErrorResponse{Code: "BAD_REQUEST", Message: "request body must contain valid Unicode"})
			return nil
		}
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
