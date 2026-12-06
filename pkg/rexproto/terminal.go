// Package rexproto defines the control plane to sandbox-agent terminal contract.
package rexproto

import (
	"encoding/json"
	"net/http"
	"strings"
)

const (
	DataProtocol = "rex.data.terminal.v1"
	TerminalPath = "/rex/terminal"
	MaxMessage   = 1 << 20
)

type Call struct {
	Method string          `json:"method"`
	Args   json.RawMessage `json:"args,omitempty"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
}

type Result struct {
	Payload json.RawMessage `json:"payload,omitempty"`
	Error   *Error          `json:"error,omitempty"`
}

func Failure(code, message string, status int) *Error {
	return &Error{Code: code, Message: message, Status: status}
}

func InvalidArguments() *Error {
	return Failure("bad_request", "invalid terminal arguments", http.StatusBadRequest)
}

func IsAgentTerminalPath(path string) bool {
	parts := strings.Split(path, "/")
	return len(parts) == 8 && parts[1] == "api" && parts[2] == "projects" &&
		parts[4] == "sandboxes" && parts[6] == "rex" && parts[7] == "terminal"
}

func IsPoolTerminalPath(path string) bool {
	parts := strings.Split(path, "/")
	return len(parts) == 10 && parts[1] == "api" && parts[2] == "project" &&
		parts[4] == "pool" && parts[6] == "sandboxes" && parts[8] == "rex" && parts[9] == "terminal"
}
