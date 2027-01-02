package proto

// MsgTrace carries the commands that an agent runs for a task of the server (Trace).
const MsgTrace = "trace"

// Trace says what was run for one task. Key is "cmd:" and the ID of the
// server's command, "job:" and the ID of a job, or "deploy:" and the ID of an
// installation.
type Trace struct {
	Key      string        `json:"key"`
	Commands []TaskCommand `json:"commands"`
}

// TaskCommand is one command as it was run. It is sent when it starts and when
// it ends, with the same ID.
type TaskCommand struct {
	ID     string `json:"id"`
	Step   string `json:"step,omitempty"`  // part of the task that it belongs to
	Where  string `json:"where,omitempty"` // empty for the machine that sends it
	Line   string `json:"line"`
	Output string `json:"output,omitempty"` // the end of it
	Error  string `json:"error,omitempty"`
	Done   bool   `json:"done"`
	// Ms is how long it ran, or has run until now. Clients have no reliable
	// clock, so the server works out the times.
	Ms int64 `json:"ms"`
}
