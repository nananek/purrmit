package protocol

// HelloGuide is the guide text that exec hello returns. An agent that
// reads only this event should be able to send a correct first request.
const HelloGuide = `purrmit agent guide

One request per connection. Open a new SSH connection for each request. Write exactly one JSON object to stdin, then close it (EOF). Responses are NDJSON: one JSON event per line. The SSH exit status is the command exit code, or 1 when nothing ran.

Exec commands:
- hello: returns this guide, the configured targets, and the timeout limits. No stdin and no approval.
- request: runs a shell command.
- fetch: reads a file.
- create: writes a new file.
- edit: applies a patch to an existing file.
Every exec command other than hello needs the user's approval, including fetch.

Common fields:
- explanation: required. What the request does and why.
- target: required. A target name from the targets list in this event.
- cwd: optional. Absolute path for the working directory.
- timeout_sec: optional. Execution timeout in seconds. Defaults to limits.default_exec_timeout_sec, maximum limits.max_exec_timeout_sec.

Fields per exec command:
- request: command (required).
- fetch: path (required).
- create: path and content (required), mode (optional, octal string such as "0644"). create never overwrites an existing file.
- edit: path, patch, and expected_sha256 (required). Fetch the file first and compute the SHA-256 of its current content yourself. patch is a unified diff for one file.

Do not modify files with sed or redirection inside request. Use create for new files and edit for existing files.

The full specification is in docs/cloud-agent.md of the purrmit repository.`

// ShortGuide is the short hint carried by pending and error events. It
// reaches an agent that sent a request without reading the guide first.
const ShortGuide = "First time? Run the exec command hello to read the guide. To change files, use create or edit instead of sed or redirection inside request."

// HelloTarget is one target entry in the hello event. It carries only
// what the agent needs: SSH target destinations and ports are left out.
type HelloTarget struct {
	Name string `json:"name"`
	Type string `json:"type"`
	Cwd  string `json:"cwd,omitempty"`
}

// HelloLimits is the execution timeout configuration shown to the agent.
type HelloLimits struct {
	DefaultExecTimeoutSec int `json:"default_exec_timeout_sec"`
	MaxExecTimeoutSec     int `json:"max_exec_timeout_sec"`
}

// HelloEvent is the response to exec hello.
type HelloEvent struct {
	Event   string        `json:"event"`
	Guide   string        `json:"guide"`
	Targets []HelloTarget `json:"targets"`
	Limits  HelloLimits   `json:"limits"`
}

func NewHello(guide string, targets []HelloTarget, limits HelloLimits) HelloEvent {
	if targets == nil {
		targets = []HelloTarget{}
	}
	return HelloEvent{Event: "hello", Guide: guide, Targets: targets, Limits: limits}
}
