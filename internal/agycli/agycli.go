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
	"slices"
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

// ErrAPIKey means that agy uses a personal Gemini API key instead of an account.
var ErrAPIKey = SignedOut{"（使用 Gemini API key）"}

// ErrNoAddress means that somebody is signed in, but agy does not know the address. It only
// looks into what was stored at the sign-in, and there the address may be missing. It is added
// when agy renews the sign-in, which it does in use, about once an hour.
var ErrNoAddress = errors.New("已登录，但 agy 还不知道邮箱，通常在使用后一小时内恢复")

// SignedOut means that no account is signed in, with the reason if agy gives one.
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
	return SignedOut{"（" + presentable(reason) + "）"}
}

// failed turns the failure of a command into something that helps.
func (c CLI) failed(ctx context.Context, command, errout string, err error) error {
	if strings.Contains(errout, `unexpected argument "`+command+`"`) {
		return TooOld{Version: c.Version(ctx)}
	}
	if strings.Contains(errout, `modelProvider is set to "gemini"`) { // but the key is only set in the terminal
		return ErrAPIKey
	}
	at := complaint.FindStringIndex(errout)
	first, _, _ := strings.Cut(strings.TrimSpace(errout), "\n")
	switch {
	case errors.Is(err, errSlow) || at == nil && first == "":
		return fmt.Errorf("agy %s：%w", command, err)
	case at == nil: // perhaps agy is a script here, and something else in it has failed
		return fmt.Errorf("agy %s：%w（%s）", command, err, presentable(first))
	}
	why := presentable(errout[at[0]:])
	why = strings.TrimPrefix(strings.TrimPrefix(why, "Error: "), "error: ")
	if rest, ok := strings.CutPrefix(why, "could not verify saved credentials: "); ok {
		return errors.New("没能向 Google 验证登录：" + rest)
	}
	return fmt.Errorf("agy %s：%s", command, why)
}

var (
	complaint = regexp.MustCompile(`(?m)^([Ee]rror: |flag )`)
	errSlow   = errors.New("等了太久，没有回答")
)

// presentable prepares what agy has written for people to read. Addresses are left out, because
// the text may end up on the server.
func presentable(s string) string {
	s = strings.Join(strings.Fields(address.ReplaceAllString(s, "***")), " ")
	if r := []rune(s); len(r) > 1000 {
		s = string(r[:1000]) + "…"
	}
	return s
}

var address = regexp.MustCompile(`[^\s<>"'(]+@[^\s<>"')]+`)

func program() string {
	if runtime.GOOS == "windows" {
		return "agy.exe"
	}
	return "agy"
}

// places are the directories that installers use. Services often run with a minimal PATH.
func places() []string {
	home, _ := os.UserHomeDir()
	return []string{filepath.Join(home, ".local", "bin"), filepath.Join(os.Getenv("LOCALAPPDATA"), "agy", "bin"),
		"/usr/local/bin", "/opt/homebrew/bin", "/usr/bin"}
}

// All returns every agy executable on this machine, in the order in which a terminal finds
// them. An old one may well come before the one that was just installed.
func All(explicit string) (out []string) {
	var known []os.FileInfo
	add := func(p string) {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() || runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
			return
		}
		if !slices.ContainsFunc(known, func(k os.FileInfo) bool { return os.SameFile(k, st) }) {
			known, out = append(known, st), append(out, p)
		}
	}
	add(explicit)
	for _, dir := range append(filepath.SplitList(os.Getenv("PATH")), places()...) {
		if filepath.IsAbs(dir) && !strings.HasPrefix(dir, `\\`) { // a share that is away would hold up everything
			add(filepath.Join(dir, program()))
		}
	}
	return out
}

// Installed returns the first of them that really is the command line version, or "".
func Installed(ctx context.Context, explicit string) string {
	for _, p := range All(explicit) {
		if _, foreign := (CLI{Path: p}).Identify(ctx); !foreign {
			return p
		}
	}
	return ""
}

// OnlyOnPath returns the agy that a terminal finds although it is in none of the usual places,
// or "". Except on Windows, a service would not find that one.
func OnlyOnPath(ctx context.Context) string {
	p := Installed(ctx, "")
	if p == "" || runtime.GOOS == "windows" || slices.Contains(places(), filepath.Dir(p)) {
		return ""
	}
	return p
}

// Bundled returns the agy that the IDE and the editor extensions download for themselves
// and keep up to date, or "". Who uses only those has no other one.
func Bundled() string {
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".gemini", "bin", program())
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
	if err = cmd.Run(); err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = errSlow
	}
	return out.String(), errb.String(), err
}

func (c CLI) Version(ctx context.Context) string {
	v, _ := c.Identify(ctx)
	return v
}

var versionNumber = regexp.MustCompile(`^\d+(\.\d+)+\S*$`)

// Identify returns the version of the program, and whether it is another one with the same
// name. The command that starts an editor, for example, may open a window whatever it is asked.
func (c CLI) Identify(ctx context.Context) (version string, foreign bool) {
	out, _, err := CLI{Path: c.Path}.run(ctx, "--version")
	if out = strings.TrimSpace(out); err != nil || out == "" {
		return "", false
	}
	if !versionNumber.MatchString(out) {
		return "", true
	}
	return out, false
}

var (
	signedIn = regexp.MustCompile(`(?m)^Signed in as ([^\s@]+@[^\s@()]+?)(?:[.\s(]*$|\s+\()`)
	nameless = regexp.MustCompile(`(?m)^Signed in\b(?: via (.+?)(?: \(|\.?\s*$))?`)
)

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
	switch m := nameless.FindStringSubmatch(out); {
	case m == nil:
		return "", fmt.Errorf("agy login：无法识别的输出（%s）", presentable(out))
	case m[1] == "":
		return "", ErrNoAddress
	case strings.Contains(m[1], "API key"):
		return "", ErrAPIKey
	default:
		return "", SignedOut{"（使用 " + presentable(m[1]) + "）"}
	}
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
