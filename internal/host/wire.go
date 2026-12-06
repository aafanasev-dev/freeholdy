package host

// The FreeholdyNode agent API (served by internal/nodeagent, called by Remote). Every
// request carries `Authorization: Bearer <node secret>`.
//
//	POST   /v1/run                 RunRequest → RunResponse
//	GET    /v1/proc                WebSocket: one process (ProcStart first, see below)
//	POST   /v1/fs/manifest?path=   → fsync.Manifest of the node's copy (null = missing)
//	POST   /v1/fs/push?path=       body: fsync patch → applied to the node's copy
//	POST   /v1/fs/pull?path=       body: the caller's fsync.Manifest → fsync patch
//	GET    /v1/fs/stat?path=       → {"exists": bool}
//	DELETE /v1/fs?path=            remove a path
//	GET    /v1/info                → Hardware
//
// The process socket: the client's first text frame is a ProcStart. Then binary frames
// from the client are stdin (pty input); text frames are ProcControl (eof, terminate,
// resize). The agent sends binary frames whose first byte is the stream (1 stdout,
// 2 stderr) and, last, a text ProcControl{Type: "exit", Code} — or {Type: "error"} when
// the process could not start. Closing the socket kills the process.

// RunRequest is a synchronous command.
type RunRequest struct {
	Argv      []string `json:"argv"`
	Dir       string   `json:"dir,omitempty"`
	Env       []string `json:"env,omitempty"` // added to the agent's own environment
	Stdin     string   `json:"stdin,omitempty"`
	TimeoutMS int64    `json:"timeout_ms,omitempty"`
}

// RunResponse is its result.
type RunResponse struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Code     int    `json:"code"`
	Error    string `json:"error,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
}

// ProcStart opens a process socket.
type ProcStart struct {
	Argv []string `json:"argv"`
	Dir  string   `json:"dir,omitempty"`
	Env  []string `json:"env,omitempty"` // added to the agent's own environment
	Pty  bool     `json:"pty,omitempty"`
	Raw  bool     `json:"raw,omitempty"`
}

// ProcControl is a text frame on a process socket.
type ProcControl struct {
	Type    string `json:"type"` // eof | terminate | resize | exit | error
	GraceMS int64  `json:"grace_ms,omitempty"`
	Rows    int    `json:"rows,omitempty"`
	Cols    int    `json:"cols,omitempty"`
	Code    int    `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// Stream bytes on a process socket.
const (
	StreamStdout byte = 1
	StreamStderr byte = 2
)

// Hardware is what a node reports about its machine.
type Hardware struct {
	CPUModel      string `json:"cpu_model"`
	CPUs          int    `json:"cpus"`
	RAMTotal      int64  `json:"ram_total"`
	RAMAvail      int64  `json:"ram_avail"`
	DiskTotal     int64  `json:"disk_total"`
	DiskAvail     int64  `json:"disk_avail"`
	Arch          string `json:"arch"`
	OS            string `json:"os"`
	Kernel        string `json:"kernel"`
	DockerVersion string `json:"docker_version"`
	AgentVersion  string `json:"agent_version"`
	Load1         string `json:"load1"`
}
