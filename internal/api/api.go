// Package api holds the messages exchanged between the client and the server.
package api

// Version is set at build time with -ldflags "-X agy-meter/internal/api.Version=...".
var Version = "dev"

const (
	Schema   = 1
	MaxBatch = 500
)

type EnrollRequest struct {
	Code    string `json:"code"`
	Name    string `json:"name"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Version string `json:"version"`
	// Previous is the hash of the token this device holds already. A server that knows it,
	// for example because only its address changed, goes on with the same device.
	Previous []byte `json:"previous,omitempty"`
}

type EnrollReply struct {
	Token  string `json:"token"`
	Salt   []byte `json:"salt"`
	Device string `json:"device"`
	Owner  string `json:"owner"`
}

// Report is everything a device ever sends. All times are Unix seconds.
type Report struct {
	Schema   int       `json:"schema"`
	SentAt   int64     `json:"sent_at"`
	Client   Client    `json:"client"`
	Accounts []Account `json:"accounts,omitempty"`
	Usage    []Call    `json:"usage,omitempty"`
	Quota    []Reading `json:"quota,omitempty"`
	Pending  int       `json:"pending"`
	Problem  string    `json:"problem,omitempty"`
}

type Client struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	Agy     string `json:"agy,omitempty"`
}

// Account identifies a Google account without revealing its address.
type Account struct {
	Key     string `json:"key"`
	Email   string `json:"email"` // already masked on the device
	Plan    string `json:"plan,omitempty"`
	Current bool   `json:"current,omitempty"`
}

// AcctAPIKey is the account of calls made with a personal Gemini API key.
const AcctAPIKey = "api_key"

// The programs that agy runs in. The App and the newer IDE cannot be told apart: they share
// a data directory and mark their conversations the same way.
const (
	AppCLI    = "cli"
	AppDesk   = "app"
	AppIDE    = "ide" // before 2.1 the IDE had a directory of its own
	AppVSCode = "vscode"
	AppVS     = "vs"
	AppT3     = "t3"
	AppACP    = "acp"
)

// Call is the token usage of one model call. Acct is empty when unknown.
type Call struct {
	ID         string `json:"id"`
	TS         int64  `json:"ts"`
	Acct       string `json:"acct,omitempty"`
	Model      string `json:"model"`
	Label      string `json:"label,omitempty"`
	Input      int64  `json:"input"`
	CacheRead  int64  `json:"cache_read"`
	CacheWrite int64  `json:"cache_write"`
	Output     int64  `json:"output"` // includes Thinking
	Thinking   int64  `json:"thinking"`
	App        string `json:"app,omitempty"`
}

// Reading is one quota gauge as shown by agy.
type Reading struct {
	Acct      string  `json:"acct"`
	Bucket    string  `json:"bucket"`
	Group     string  `json:"group,omitempty"`
	Window    string  `json:"window,omitempty"`
	Models    string  `json:"models,omitempty"`
	Remaining float64 `json:"remaining"`
	ResetAt   int64   `json:"reset_at"` // 0 while the window has not started
	At        int64   `json:"at"`
}

type Reply struct {
	ServerTime int64 `json:"server_time"`
	// QuotaAt is when any device last read the quota of each account sent as current,
	// so that several devices on one account do not all query it.
	QuotaAt map[string]int64 `json:"quota_at,omitempty"`
	Version string           `json:"version"`
	Pace
}

// Pace is how often a device should report and ask agy for the quota.
type Pace struct {
	// NoPoll asks the client not to run agy for the quota by itself.
	NoPoll bool `json:"no_poll,omitempty"`
	// Every is how many seconds to leave between reports of new usage; 0 sends it at once.
	Every int64 `json:"every,omitempty"`
	// Idle is after how many seconds to ask for the quota although nothing was used; 0 for never.
	Idle int64 `json:"idle,omitempty"`
}

// Manifest lists the client builds the server offers.
type Manifest struct {
	Version string          `json:"version"`
	Files   map[string]File `json:"files"`
}

type File struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}
