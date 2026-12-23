// Package agycli talks to the official agy program through its documented commands
// and status line payload. It never touches credentials.
package agycli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"agy-meter/internal/api"
)

type CLI struct {
	Path string // the agy executable
	Log  string // where its log goes; by default every run would leave a new file
	// Flags and Env select another data directory than ~/.gemini.
	Flags, Env []string
}

// ErrSignedOut is what a SignedOut with any reason counts as.
var ErrSignedOut = errors.New("agy is not signed in")

// SignedOut means that nobody is signed in, with the reason if agy gives one.
type SignedOut struct{ Reason string }

func (e SignedOut) Error() string   { return "没有登录" + e.Reason }
func (e SignedOut) Is(t error) bool { return t == ErrSignedOut }

// TooOld means that this agy cannot tell who is signed in: login --status came with 1.5.28
// and usage with 1.5.22, and newer apps store sign-ins that older versions cannot read.
type TooOld struct {
	Version    string
	Unreadable bool
}

func (e TooOld) Error() string {
	if e.Unreadable {
		return "agy " + e.Version + " 太旧，读不出新版应用保存的登录"
	}
	return "agy " + e.Version + " 太旧，无法查询登录的账号"
}

var notSignedIn = regexp.MustCompile(`not signed in(?: \(([^)\n]*)\))?`)

// signedOut tells apart what agy says after "not signed in".
func (c CLI) signedOut(ctx context.Context, reason string) error {
	switch {
	case reason == "":
		return SignedOut{}
	case strings.Contains(reason, "unrecognized"):
		return TooOld{c.Version(ctx), true}
	case strings.Contains(reason, "expired"):
		return SignedOut{"（登录已过期或被撤销，请重新登录）"}
	case strings.Contains(reason, "onboarding"):
		return SignedOut{"（企业版登录还没有完成）"}
	}
	return SignedOut{"（" + address.ReplaceAllString(reason, "***") + "）"}
}

// failed turns the failure of a command into something that helps. Addresses are left out,
// because the text may end up on the server.
func (c CLI) failed(ctx context.Context, command, errout string, err error) error {
	if strings.Contains(errout, `unexpected argument "`+command+`"`) {
		return TooOld{Version: c.Version(ctx)}
	}
	for _, line := range strings.Split(errout, "\n") {
		if line = strings.TrimSpace(address.ReplaceAllString(line, "***")); strings.HasPrefix(line, "Error") || strings.HasPrefix(line, "flag") {
			if r := []rune(line); len(r) > 160 {
				line = string(r[:160]) + "…"
			}
			return fmt.Errorf("agy %s: %w（%s）", command, err, line)
		}
	}
	return fmt.Errorf("agy %s: %w", command, err)
}

var address = regexp.MustCompile(`[^\s<>"'(]+@[^\s<>"')]+`)

// Find returns the agy executable, or "" when it is not installed.
func Find(explicit string) string {
	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
	}
	if explicit != "" {
		return explicit
	}
	if p, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	}
	home, _ := os.UserHomeDir() // services often run with a minimal PATH
	for _, dir := range []string{filepath.Join(home, ".local", "bin"), filepath.Join(os.Getenv("LOCALAPPDATA"), "agy", "bin"),
		"/usr/local/bin", "/opt/homebrew/bin", "/usr/bin"} {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// Bundled returns the agy that the IDE and the editor extensions download for themselves
// and keep up to date, or "". Who uses only those has no other one.
func Bundled() string {
	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
	}
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".gemini", "bin", name)
	if st, err := os.Stat(p); err != nil || st.IsDir() {
		return ""
	}
	return p
}

type capped struct {
	bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); room > 0 {
		c.Buffer.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (c CLI) run(ctx context.Context, args ...string) (stdout, stderr string, err error) {
	if c.Path == "" {
		return "", "", errors.New("agy is not installed")
	}
	args = append(append([]string{}, c.Flags...), args...)
	if c.Log != "" {
		args = append([]string{"--log-file", c.Log}, args...)
	}
	cmd := exec.CommandContext(ctx, c.Path, args...)
	cmd.Dir = os.TempDir()
	cmd.Env = append(append(os.Environ(), "AGY_CLI_DISABLE_AUTO_UPDATE=true"), c.Env...)
	cmd.WaitDelay = 3 * time.Second
	hide(cmd)
	out, errb := &capped{max: 1 << 20}, &capped{max: 1 << 16}
	cmd.Stdout, cmd.Stderr = out, errb
	err = cmd.Run()
	return out.String(), errb.String(), err
}

func (c CLI) Version(ctx context.Context) string {
	out, _, err := c.run(ctx, "--version")
	if err != nil || len(out) > 40 {
		return ""
	}
	return strings.TrimSpace(out)
}

var signedIn = regexp.MustCompile(`(?m)^Signed in as ([^\s@]+@[^\s@()]+?)(?:[.\s(]*$|\s+\()`)

// Account returns the address of the signed-in Google account.
func (c CLI) Account(ctx context.Context) (string, error) {
	out, errout, err := c.run(ctx, "login", "--status")
	if err != nil {
		if m := notSignedIn.FindStringSubmatch(errout); m != nil {
			return "", c.signedOut(ctx, m[1])
		}
		return "", c.failed(ctx, "login", errout, err)
	}
	return parseAccount(out)
}

func parseAccount(out string) (string, error) {
	if m := signedIn.FindStringSubmatch(out); m != nil {
		return m[1], nil
	}
	return "", errors.New("agy login --status: 无法识别的输出")
}

// Usage reads the quota gauges of the signed-in account.
func (c CLI) Usage(ctx context.Context) ([]api.Reading, error) {
	out, errout, err := c.run(ctx, "usage", "--json")
	if err != nil {
		if strings.Contains(errout, "sign in") {
			return nil, SignedOut{}
		}
		return nil, c.failed(ctx, "usage", errout, err)
	}
	return ParseUsage([]byte(out), time.Now())
}

// ParseUsage decodes the output of `agy usage --json`.
func ParseUsage(b []byte, now time.Time) ([]api.Reading, error) {
	var v struct {
		Status  string `json:"status"`
		Error   string `json:"error"`
		Command struct {
			Data struct {
				Groups []struct {
					Name        string `json:"name"`
					Description string `json:"description"`
					Buckets     []struct {
						ID        string    `json:"id"`
						Window    string    `json:"window"`
						Remaining *float64  `json:"remaining_fraction"`
						Reset     time.Time `json:"reset_time"`
						Disabled  bool      `json:"disabled"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("agy usage: %w", err)
	}
	if v.Status != "SUCCESS" {
		return nil, fmt.Errorf("agy usage: %s %s", v.Status, v.Error)
	}
	var out []api.Reading
	for _, g := range v.Command.Data.Groups {
		_, models, _ := strings.Cut(g.Description, ": ")
		for _, b := range g.Buckets {
			if b.ID == "" || b.Remaining == nil || b.Disabled {
				continue
			}
			out = append(out, reading(b.ID, *b.Remaining, b.Reset, now, g.Name, b.Window, models))
		}
	}
	if len(out) == 0 {
		return nil, errors.New("agy usage: 没有额度数据")
	}
	return out, nil
}

func reading(id string, remaining float64, reset, now time.Time, group, window, models string) api.Reading {
	r := api.Reading{Bucket: id, Group: group, Window: window, Models: models, Remaining: min(max(remaining, 0), 1), At: now.Unix()}
	// A full gauge has not started its window: agy then reports now plus the
	// window length, a value that moves with every call.
	if r.Remaining < 0.999999 && !reset.IsZero() {
		r.ResetAt = reset.Unix()
	}
	return r
}

// Status is the part of the status line payload that is used.
type Status struct {
	Email, Plan, Version string
	Quota                []api.Reading
}

func ParseStatus(b []byte, now time.Time) (Status, error) {
	var v struct {
		Email   string `json:"email"`
		Plan    string `json:"plan_tier"`
		Version string `json:"version"`
		Quota   map[string]struct {
			Remaining *float64  `json:"remaining_fraction"`
			Reset     time.Time `json:"reset_time"`
			Disabled  bool      `json:"disabled"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return Status{}, err
	}
	s := Status{Email: v.Email, Plan: v.Plan, Version: v.Version}
	for id, q := range v.Quota {
		if q.Remaining != nil && !q.Disabled {
			s.Quota = append(s.Quota, reading(id, *q.Remaining, q.Reset, now, "", "", ""))
		}
	}
	return s, nil
}
