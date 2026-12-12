package models

type RunRequest struct {
	Sandbox CreateSandboxRequest `json:"sandbox"`
	Exec    ExecCommandRequest   `json:"exec"`
}

// RunEvent is one NDJSON record. Data is base64 to preserve arbitrary bytes.
type RunEvent struct {
	Type     string `json:"type"`
	Data     []byte `json:"data,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Error    string `json:"error,omitempty"`
}

type RunResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// TerminalRequest is the first text message. Only /runs/terminal accepts
// sandbox options; /sandboxes/{id}/terminal targets an existing sandbox.
type TerminalRequest struct {
	Sandbox     *CreateSandboxRequest `json:"sandbox,omitempty"`
	Exec        ExecCommandRequest    `json:"exec"`
	Interactive bool                  `json:"interactive"`
	TerminalControl
}

type TerminalControl struct {
	Type   string `json:"type"`
	Width  uint16 `json:"width,omitempty"`
	Height uint16 `json:"height,omitempty"`
}
