package client

import (
	"encoding/json"
	"io"
	"os"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/api"
)

// snapshot is what the status line command leaves for the background process. The
// address is masked before it is written.
type snapshot struct {
	At    int64         `json:"at"`
	Key   string        `json:"key"`
	Email string        `json:"email"`
	Plan  string        `json:"plan"`
	Agy   string        `json:"agy"`
	Quota []api.Reading `json:"quota"`
}

// TakeStatusLine stores account and quota from a status line payload.
func TakeStatusLine(payload []byte) {
	cfg, err := LoadConfig()
	if err != nil {
		return
	}
	now := time.Now()
	s, err := agycli.ParseStatus(payload, now)
	if err != nil || s.Email == "" {
		return
	}
	b, _ := json.Marshal(snapshot{At: now.Unix(), Key: cfg.AccountKey(s.Email), Email: MaskEmail(s.Email), Plan: s.Plan, Agy: s.Version, Quota: s.Quota})
	WriteFile(file("statusline.json"), b, 0o600)
}

func (d *Daemon) takeStatus(now time.Time) {
	st, err := os.Stat(file("statusline.json"))
	if err != nil || st.ModTime().Equal(d.statusMod) {
		return
	}
	d.statusMod = st.ModTime()
	b, err := os.ReadFile(file("statusline.json"))
	var s snapshot
	if err != nil || json.Unmarshal(b, &s) != nil || s.Key == "" {
		return
	}
	if now.Unix()-s.At > 600 { // left over from before a restart
		return
	}
	own := d.homes[0]
	own.asked, own.again, own.tries, own.note, own.out = now, time.Time{}, 0, "", ""
	own.apiKey, own.stale = usesAPIKey(), false
	d.agyVersion = s.Agy
	d.setLogin(own, login{ts: s.At, key: s.Key, email: s.Email, plan: s.Plan})
	d.addReadings(s.Key, s.Quota)
}

// Kick wakes the background process after a hook. The hook input holds the user's
// prompt; it is drained so agy does not see a broken pipe, and never looked at.
func Kick(event string, stdin io.Reader) {
	io.Copy(io.Discard, stdin)
	WriteFile(file("kick"), []byte(event), 0o600)
}

// Running reports whether a background process holds the lock.
func Running() bool {
	release, ok, err := lock(false)
	if ok {
		release()
	}
	return err == nil && !ok
}

// State is shown by `agy-meter status`.
type State struct {
	PID      int    `json:"pid"`
	Version  string `json:"version"`
	LastSync int64  `json:"last_sync"`
	LastTry  int64  `json:"last_try"`
	Error    string `json:"error,omitempty"`
	Pending  int    `json:"pending"`
	Problem  string `json:"problem,omitempty"`

	Accounts []AccountState `json:"accounts,omitempty"`
	Pace     api.Pace       `json:"pace"`
}

func (s State) save() {
	b, _ := json.Marshal(s)
	WriteFile(file("state.json"), b, 0o600)
}

func ReadState() (s State) {
	b, _ := os.ReadFile(file("state.json"))
	json.Unmarshal(b, &s)
	return
}

// writePID replaces what a previous process left in the state file.
func writePID() {
	s := ReadState()
	s.PID, s.Version = os.Getpid(), api.Version
	s.save()
}

func (d *Daemon) writeState(now time.Time, err error, pending int) {
	s := ReadState()
	s.LastTry, s.Pending, s.Problem, s.Error = now.Unix(), pending, d.problem(), ""
	if err != nil {
		s.Error = err.Error()
	} else {
		s.LastSync = now.Unix()
	}
	s.Accounts, s.Pace = d.accounts(), d.pace
	s.save()
}
