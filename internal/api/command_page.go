package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"opensbx/internal/sandbox"
)

// Only public identities cross the transport boundary. The cursor is a
// position, never a substitute for resolving the request's sandbox.
type commandCursor struct {
	SandboxID string            `json:"s"`
	StartedAt int64             `json:"t"`
	ID        sandbox.CommandID `json:"c"`
}

func (c commandCursor) encode() string {
	data, _ := json.Marshal(c)
	return "v1." + base64.RawURLEncoding.EncodeToString(data)
}

func commandPage(id string, limit *int, cursor *string) (*sandbox.CommandPage, error) {
	if limit == nil && cursor == nil {
		return nil, nil
	}
	page := &sandbox.CommandPage{Limit: sandbox.DefaultCommandPageSize}
	if limit != nil {
		if *limit < 1 || *limit > sandbox.MaxCommandPageSize {
			return nil, fmt.Errorf("%w: limit must be between 1 and %d", sandbox.ErrInvalidInput, sandbox.MaxCommandPageSize)
		}
		page.Limit = *limit
	}
	if cursor != nil {
		invalid := fmt.Errorf("%w: invalid command cursor for this sandbox", sandbox.ErrInvalidInput)
		payload, ok := strings.CutPrefix(*cursor, "v1.")
		if !ok || len(*cursor) > 2048 {
			return nil, invalid
		}
		data, err := base64.RawURLEncoding.DecodeString(payload)
		var c commandCursor
		if err != nil || json.Unmarshal(data, &c) != nil || c.SandboxID != id || c.ID == "" || c.encode() != *cursor {
			return nil, invalid
		}
		page.After = &sandbox.CommandCursor{StartedAt: c.StartedAt, ID: c.ID}
	}
	return page, nil
}
