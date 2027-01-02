package proto

// CmdGuard tells a client to watch the server (Guard), or with null to stop.
const CmdGuard = "guard.set"

// Guard is what a client does when the server is gone. The server writes the
// messages beforehand, so the client doesn't have to know any service.
type Guard struct {
	After int          `json:"after"` // seconds without the server
	DNS   []string     `json:"dns"`   // to use then, because the client's usual one is the server
	Lost  []WebRequest `json:"lost"`  // to send when the server is gone
	Back  []WebRequest `json:"back"`  // and when it is there again
}

// WebRequest is a message to a service on the internet.
type WebRequest struct {
	Way    string            `json:"way"`
	URL    string            `json:"url"`
	Header map[string]string `json:"header,omitempty"`
	Body   []byte            `json:"body"`
}
